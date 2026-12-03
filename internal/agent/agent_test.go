package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/singbox"
	pb "github.com/haoqianwei/sing-box-monitor/internal/singbox/pb"
	"github.com/haoqianwei/sing-box-monitor/internal/wire"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestBacklogDoesNotDoubleCountReplayAndBoundsMemory(t *testing.T) {
	b := newBacklog()
	for i := 0; i <= wire.QueueSize; i++ {
		b.push(wire.Connection{ID: fmt.Sprint(i), StartedAt: 1})
	}
	if got := b.size(); got != wire.QueueSize {
		t.Fatalf("backlog size = %d, want %d", got, wire.QueueSize)
	}
	now := time.Now()
	b.setConnected(true)
	b.setStatus(3, now)
	got := b.snapshot(now)
	if got.Dropped != 1 || len(got.Connections) != wire.BatchSize || !got.StreamOK || got.Active == nil || *got.Active != 3 {
		t.Fatalf("unexpected initial report: dropped=%d, batch size=%d, stream healthy=%v, active=%v",
			got.Dropped, len(got.Connections), got.StreamOK, got.Active)
	}
	b.acknowledge(len(got.Connections))
	b.push(got.Connections[0])
	if got := b.size(); got != wire.QueueSize-wire.BatchSize {
		t.Fatalf("replay changed backlog size to %d", got)
	}
	if stale := b.snapshot(now.Add(16 * time.Second)); stale.Active != nil || stale.StreamOK {
		t.Fatal("expired status was reported as live")
	}
}

type testDaemon struct {
	pb.UnimplementedStartedServiceServer
	secret string
	frame  *pb.ConnectionEvents
}

func (d *testDaemon) authorize(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	if !slices.Equal(md.Get("authorization"), []string{"Bearer " + d.secret}) {
		return status.Error(codes.Unauthenticated, "invalid credentials")
	}
	return nil
}

func (d *testDaemon) GetVersion(ctx context.Context, _ *emptypb.Empty) (*pb.Version, error) {
	return &pb.Version{}, d.authorize(ctx)
}

func (d *testDaemon) SubscribeConnections(_ *pb.SubscribeConnectionsRequest, stream grpc.ServerStreamingServer[pb.ConnectionEvents]) error {
	if err := d.authorize(stream.Context()); err != nil {
		return err
	}
	if err := stream.Send(d.frame); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func (d *testDaemon) SubscribeStatus(_ *pb.SubscribeStatusRequest, stream grpc.ServerStreamingServer[pb.Status]) error {
	if err := d.authorize(stream.Context()); err != nil {
		return err
	}
	if err := stream.Send(&pb.Status{TrafficAvailable: true, ConnectionsIn: 7}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func TestRunRetriesUnacknowledgedConnectionBatch(t *testing.T) {
	const secret = "local-api-secret"
	startedAt := time.Now().UnixMilli()
	frame := &pb.ConnectionEvents{Reset_: true}
	add := func(id string, started int64, eventType pb.ConnectionEventType) {
		frame.Events = append(frame.Events, &pb.ConnectionEvent{
			Type: eventType,
			Id:   id,
			Connection: &pb.Connection{CreatedAt: started, Source: "[::ffff:192.0.2.1]:4567",
				InboundType: "vless", Destination: "203.0.113.4:443", Domain: "example.test"},
		})
	}
	add("before-enrollment", startedAt-1, pb.ConnectionEventType_CONNECTION_EVENT_NEW)
	add("traffic-update", startedAt, pb.ConnectionEventType_CONNECTION_EVENT_UPDATE)
	for i := 0; i < wire.BatchSize; i++ {
		eventType := pb.ConnectionEventType_CONNECTION_EVENT_NEW
		if i == wire.BatchSize-1 {
			eventType = pb.ConnectionEventType_CONNECTION_EVENT_CLOSED
		}
		add(fmt.Sprintf("connection-%d", i), startedAt, eventType)
	}
	add("connection-0", startedAt, pb.ConnectionEventType_CONNECTION_EVENT_CLOSED)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	daemon := grpc.NewServer()
	pb.RegisterStartedServiceServer(daemon, &testDaemon{secret: secret, frame: frame})
	go daemon.Serve(listener)
	t.Cleanup(daemon.Stop)
	if err := singbox.Probe(t.Context(), listener.Addr().String(), secret); err != nil {
		t.Fatal(err)
	}

	token := wire.Token(32)
	batches := make(chan wire.Report, 3)
	var failed atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/report" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "invalid report endpoint or token", http.StatusUnauthorized)
			return
		}
		var report wire.Report
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			http.Error(w, "invalid report body", http.StatusBadRequest)
			return
		}
		if len(report.Connections) > 0 {
			select {
			case batches <- report:
			default:
			}
			if !failed.Swap(true) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hub.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- Run(ctx, wire.AgentConfig{NodeID: "test-node", HubURL: hub.URL, AgentToken: token,
			APIAddress: listener.Addr().String(), APISecret: secret, MonitorFrom: startedAt})
	}()
	report := func() wire.Report {
		t.Helper()
		select {
		case got := <-batches:
			return got
		case err := <-result:
			t.Fatalf("Agent stopped before reporting: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for a report")
		}
		return wire.Report{}
	}
	first, retry := report(), report()
	if len(first.Connections) != wire.BatchSize || !slices.Equal(first.Connections, retry.Connections) {
		t.Fatalf("expected the complete batch to be retried, got %d and %d connections",
			len(first.Connections), len(retry.Connections))
	}
	c := retry.Connections[0]
	if c.ID != "connection-0" || c.SourceIP != "192.0.2.1" || c.Inbound != "vless" ||
		c.Destination != "203.0.113.4:443" || c.Domain != "example.test" {
		t.Fatalf("unexpected connection mapping: %+v", c)
	}
	last := retry.Connections[wire.BatchSize-1]
	if last.ID != fmt.Sprintf("connection-%d", wire.BatchSize-1) {
		t.Fatalf("closed connection with metadata was lost or replayed: %+v", last)
	}
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Agent did not stop")
	}
}
