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

func TestConnectionFiltersProbeTargets(t *testing.T) {
	for _, tt := range []struct {
		domain, destination string
		keep                bool
	}{
		{"captive.apple.com", "192.0.2.2:443", false},
		{"", "Captive.Apple.Com.:80", false},
		{"", "captive.apple.com.example.org:443", true},
		{"cp.cloudflare.com", "192.0.2.2:443", false},
		{"", "CP.Cloudflare.Com.:80", false},
		{"", "https://cp.cloudflare.com/", false},
		{"", "cp.cloudflare.com.example.org:443", true},
		{"", "www.cloudflare.com:443", true},
		{"connectivitycheck.gstatic.com", "192.0.2.2:443", false},
		{"", "ConnectivityCheck.Google.Com.:80", false},
		{"generate204.example.com", "", false},
		{"", "www.gstatic.com:443", false},
		{"WWW.GSTATIC.COM.", "192.0.2.2:443", false},
		{"www.gstatic.com", "192.0.2.2:80", false},
		{"", "fonts.gstatic.com:443", true},
		{"", "www.gstatic.com.example.org:443", true},
		{"", "https://www.gstatic.com/generate_204?test=1", false},
		{"example.com/generate204", "", false},
		{"example.com", "192.0.2.2:443", true},
		{"mygenerate204.example.com", "example.com/generate_204.html", true},
		{"", "example.com/?next=/generate204", true},
	} {
		for _, kind := range []pb.ConnectionEventType{
			pb.ConnectionEventType_CONNECTION_EVENT_NEW, pb.ConnectionEventType_CONNECTION_EVENT_CLOSED,
		} {
			event := &pb.ConnectionEvent{Type: kind, Connection: &pb.Connection{
				Id: "test", CreatedAt: 1, Source: "192.0.2.1", Domain: tt.domain, Destination: tt.destination,
			}}
			if _, ok := connection(event, 1); ok != tt.keep {
				t.Errorf("%v domain=%q destination=%q: keep=%v, want %v", kind, tt.domain, tt.destination, ok, tt.keep)
			}
		}
	}
}

func TestBacklogDoesNotDoubleCountReplayAndBoundsMemory(t *testing.T) {
	b := newBacklog(true, false)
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
	b.acknowledge(got.Connections)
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
		// Complete the update before the batch fills and wakes the reporter.
		if i == 0 {
			add("connection-0", startedAt, pb.ConnectionEventType_CONNECTION_EVENT_CLOSED)
		}
	}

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

func TestCollectDeltasDuringReportAndReset(t *testing.T) {
	b := newBacklog(true, false)
	active := make(map[string]wire.Connection)
	start := &pb.ConnectionEvent{Id: "a", Connection: &pb.Connection{Id: "a", CreatedAt: 1, User: "alice", Source: "192.0.2.1", UplinkTotal: 4, DownlinkTotal: 7}}
	update := &pb.ConnectionEvent{Id: "a", Type: pb.ConnectionEventType_CONNECTION_EVENT_UPDATE, UplinkDelta: 3, DownlinkDelta: 10}
	collect(&pb.ConnectionEvents{Events: []*pb.ConnectionEvent{start}}, active, b, 1, 2)
	sent := b.snapshot(time.Now())
	collect(&pb.ConnectionEvents{Events: []*pb.ConnectionEvent{update, update}}, active, b, 1, 3)
	b.acknowledge(sent.Connections)
	next := b.snapshot(time.Now())
	if len(next.Connections) != 1 {
		t.Fatalf("lost newer sample: %+v", next)
	}
	c := next.Connections[0]
	if c.Upload != 10 || c.Download != 27 || c.ObservedAt != 3 || c.User != "alice" {
		t.Fatalf("wrong counters: %+v", c)
	}
	b.acknowledge(next.Connections)
	start.Connection.UplinkTotal = 10
	start.Connection.DownlinkTotal = 27
	collect(&pb.ConnectionEvents{Reset_: true, Events: []*pb.ConnectionEvent{start}}, active, b, 1, 4)
	if b.size() != 0 {
		t.Fatal("replayed snapshot queued")
	}
	closeEvent := &pb.ConnectionEvent{Id: "a", Type: pb.ConnectionEventType_CONNECTION_EVENT_CLOSED, ClosedAt: 5}
	collect(&pb.ConnectionEvents{Events: []*pb.ConnectionEvent{closeEvent, update}}, active, b, 1, 6)
	final := b.snapshot(time.Now()).Connections[0]
	if final.ClosedAt != 5 || final.Download != 27 || len(active) != 0 {
		t.Fatalf("wrong final sample: %+v", final)
	}
	start.Connection.Destination = "www.gstatic.com:443"
	b.acknowledge([]wire.Connection{final})
	collect(&pb.ConnectionEvents{Reset_: true, Events: []*pb.ConnectionEvent{start, update, closeEvent}}, active, b, 1, 7)
	if b.size() != 0 {
		t.Fatal("filtered traffic leaked into report")
	}
}

func TestNoCollector(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := Run(ctx, wire.AgentConfig{NodeID: "test", AgentToken: "test", HubURL: "http://localhost", MonitorFrom: 1})
	if err == nil {
		t.Fatal("Agent started without a collector")
	}
}

func TestCollectorHealth(t *testing.T) {
	now := time.Now()
	later := now.Add(heartbeatInterval)
	caddy := newBacklog(false, true)
	caddy.setCaddyStatus(now)
	if r := caddy.snapshot(now); !r.StreamOK || r.Active != nil {
		t.Fatalf("Caddy-only status: %+v", r)
	}

	b := newBacklog(true, true)
	b.setCaddyStatus(now)
	c, ok := caddyConnection([]byte(accessEntry), 1)
	if !ok {
		t.Fatal("invalid Caddy fixture")
	}
	b.push(c)
	if r := b.snapshot(now); r.StreamOK || len(r.Connections) != 1 {
		t.Fatalf("waiting for sing-box: %+v", r)
	}
	b.setConnected(true)
	b.setStatus(7, now)
	b.push(wire.Connection{ID: "native", StartedAt: 1})
	if r := b.snapshot(now); !r.StreamOK || r.Active == nil || *r.Active != 7 || len(r.Connections) != 2 {
		t.Fatalf("both collectors healthy: %+v", r)
	}
	b.setCaddyStatus(time.Time{})
	if r := b.snapshot(now); r.StreamOK || r.Active == nil || *r.Active != 7 || len(r.Connections) != 2 {
		t.Fatalf("Caddy unavailable: %+v", r)
	}
	b.setCaddyStatus(later)
	if r := b.snapshot(later); r.StreamOK || r.Active != nil {
		t.Fatalf("Caddy refreshed expired sing-box status: %+v", r)
	}
	b.setStatus(0, later)
	b.setConnected(false)
	if r := b.snapshot(later); r.StreamOK {
		t.Fatal("Caddy masked a disconnected sing-box stream")
	}
	b.setConnected(true)
	if r := b.snapshot(later); !r.StreamOK || r.Active == nil || *r.Active != 0 {
		t.Fatalf("collectors failed to recover: %+v", r)
	}
}
