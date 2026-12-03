package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/singbox"
	pb "github.com/haoqianwei/sing-box-monitor/internal/singbox/pb"
	"github.com/haoqianwei/sing-box-monitor/internal/wire"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

const (
	reportInterval    = 5 * time.Second
	heartbeatInterval = 15 * time.Second
)

func Run(ctx context.Context, config wire.AgentConfig) error {
	hubURL, err := wire.HubURL(config.HubURL)
	if err != nil {
		return err
	}
	if config.NodeID == "" || config.AgentToken == "" || config.MonitorFrom <= 0 {
		return errors.New("Agent configuration is missing enrollment data")
	}
	native, err := singbox.Dial(config.APIAddress, config.APISecret)
	if err != nil {
		return err
	}
	defer native.Close()

	b := newBacklog()
	var watchers sync.WaitGroup
	watchers.Go(func() {
		watch(ctx, "connections", native.Connections, func(frame *pb.ConnectionEvents) {
			b.setConnected(true)
			for _, event := range frame.GetEvents() {
				if c, ok := connection(event, config.MonitorFrom); ok {
					b.push(c)
				}
			}
		}, func() { b.setConnected(false) })
	})
	resetStatus := func() { b.setStatus(0, time.Time{}) }
	watchers.Go(func() {
		watch(ctx, "status", native.Status, func(frame *pb.Status) {
			if frame.GetTrafficAvailable() && frame.GetConnectionsIn() >= 0 {
				b.setStatus(int(frame.GetConnectionsIn()), time.Now())
			} else {
				resetStatus()
			}
		}, resetStatus)
	})

	httpClient := &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer httpClient.CloseIdleConnections()
	slog.Info("Agent running")
	runReporter(ctx, b, func(ctx context.Context, report wire.Report) (int, error) {
		return wire.PostJSON(ctx, httpClient, hubURL+"/api/v1/report", config.AgentToken, report)
	})
	watchers.Wait()
	return nil
}

func connection(event *pb.ConnectionEvent, monitorFrom int64) (wire.Connection, bool) {
	switch event.GetType() {
	case pb.ConnectionEventType_CONNECTION_EVENT_NEW, pb.ConnectionEventType_CONNECTION_EVENT_CLOSED:
	default:
		return wire.Connection{}, false
	}
	c := event.GetConnection()
	if c == nil || c.GetCreatedAt() <= 0 || c.GetCreatedAt() < monitorFrom {
		return wire.Connection{}, false
	}
	id := c.GetId()
	if id == "" {
		id = event.GetId()
	}
	inbound := c.GetInboundType()
	if inbound == "" {
		inbound = c.GetInbound()
	}
	ip := wire.NormalizeIP(c.GetSource())
	if id == "" || len(id) > 100 || ip == "" || len(inbound) > 160 || len(c.GetDestination()) > 512 || len(c.GetDomain()) > 512 {
		return wire.Connection{}, false
	}
	return wire.Connection{ID: id, StartedAt: c.GetCreatedAt(), SourceIP: ip, Inbound: inbound,
		Destination: c.GetDestination(), Domain: c.GetDomain()}, true
}

func watch[T any](ctx context.Context, name string, subscribe func(context.Context) (grpc.ServerStreamingClient[T], error),
	receive func(*T), disconnect func()) {
	delay := time.Second
	for ctx.Err() == nil {
		stream, err := subscribe(ctx)
		if err == nil {
			for ctx.Err() == nil {
				msg, receiveErr := stream.Recv()
				if receiveErr != nil {
					err = receiveErr
					break
				}
				delay = time.Second
				receive(msg)
			}
		}
		disconnect()
		if ctx.Err() != nil {
			break
		}
		slog.Warn("sing-box stream reconnecting", "stream", name, "grpc_code", status.Code(err), "retry_in", delay)
		wait(ctx, delay, nil)
		delay = min(2*delay, 30*time.Second)
	}
}

func wait(ctx context.Context, duration time.Duration, ready <-chan struct{}) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	case <-ready:
	}
}

func runReporter(ctx context.Context, b *backlog, post func(context.Context, wire.Report) (int, error)) {
	var lastSuccess time.Time
	delay := reportInterval
	for ctx.Err() == nil {
		size := b.size()
		interval := reportInterval
		if size == 0 {
			interval = heartbeatInterval
		}
		if remaining := time.Until(lastSuccess.Add(interval)); size < wire.BatchSize && remaining > 0 {
			wait(ctx, remaining, b.ready)
			continue
		}

		report := b.snapshot(time.Now())
		code, err := post(ctx, report)
		if err == nil && code == http.StatusNoContent {
			b.acknowledge(len(report.Connections))
			lastSuccess = time.Now()
			delay = reportInterval
			continue
		}
		if ctx.Err() != nil {
			return
		}
		slog.Warn("Hub report failed", "http_status", code, "error_type", fmt.Sprintf("%T", err), "retry_in", delay)
		wait(ctx, delay, nil)
		delay = min(2*delay, time.Minute)
	}
}
