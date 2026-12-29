package hub

import (
	"testing"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/wire"
)

func TestHourlyTrafficAndRankings(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	now := time.Date(2026, 12, 17, 1, 10, 0, 0, zone)
	n, ticket, err := s.addNode(ctx, "HK", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.enroll(ctx, wire.Enrollment{NodeID: n.ID, Ticket: ticket, AgentToken: "test", MonitorFrom: 1}, now); err != nil {
		t.Fatal(err)
	}
	start := now.Add(-2 * time.Hour).UnixMilli()
	c := wire.Connection{ID: "one", StartedAt: start, ObservedAt: start, User: "alice", SourceIP: "192.0.2.1", Destination: "Example.Org:443", Upload: 20, Download: 60}
	send := func(c wire.Connection) {
		t.Helper()
		if err := s.report(ctx, "test", wire.Report{Connections: []wire.Connection{c}}, now); err != nil {
			t.Fatal(err)
		}
	}
	send(c)
	old := c
	c.ObservedAt = now.Add(-time.Hour).UnixMilli()
	c.Upload = 25
	c.Download = 100
	send(c)
	send(c)
	send(old)
	c.Upload = 30
	c.Download = 120
	send(c)
	c.ObservedAt = now.UnixMilli()
	c.ClosedAt = c.ObservedAt
	c.Download = 135
	send(c)
	send(c)
	f := filters{Since: midnight(now), Page: 1}
	o, err := s.overview(ctx, f, now, "today", "sources")
	if err != nil || o.Upload != 10 || o.Download != 75 || o.Today != 85 || o.Sources != 1 || len(o.Trend) != 2 || o.Trend[0].Download != 60 || o.Trend[1].Download != 15 {
		t.Fatalf("overview %+v: %v", o, err)
	}
	for view, want := range map[string]string{"sources": c.SourceIP, "nodes": "HK", "users": "alice", "targets": "example.org"} {
		rows, err := s.ranking(ctx, f, view)
		if err != nil || len(rows) != 1 || rows[0].Label != want || rows[0].Count != 1 || rows[0].Download != 75 || rows[0].Upload != 10 {
			t.Fatalf("%s: %+v %v", view, rows, err)
		}
	}
	details, err := s.connections(ctx, f)
	if err != nil || len(details) != 1 || details[0].Duration() != "2h0m0s" || details[0].Download != 135 {
		t.Fatalf("details: %+v %v", details, err)
	}
	f.Since -= 6 * 24 * hourMS
	f.IP = c.SourceIP
	f.Target = "EXAMPLE"
	f.Node = n.ID
	o, err = s.overview(ctx, f, now, "7d", "sources")
	if err != nil || len(o.Trend) != 7 || o.Total() != 165 || o.Today != 85 {
		t.Fatalf("week: %+v %v", o, err)
	}
	f.IP = "192.0.2.2"
	o, err = s.overview(ctx, f, now, "7d", "sources")
	if err != nil || o.Total() != 0 {
		t.Fatalf("filter: %+v %v", o, err)
	}
	c.ID = "two"
	c.Destination = "notexample.org:443"
	send(c)
	f.IP = ""
	f.Target = "=example.org"
	details, err = s.connections(ctx, f)
	if err != nil || len(details) != 1 || details[0].Destination != "Example.Org:443" {
		t.Fatalf("host drill-down: %+v %v", details, err)
	}
	if err := s.prune(ctx, now.Add(historyWindow+time.Hour)); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM traffic").Scan(&count); err != nil || count != 0 {
		t.Fatalf("expired traffic: %d %v", count, err)
	}
}

func TestPruneKeepsLongConnectionCounters(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	now := time.Date(2026, 12, 22, 13, 30, 0, 0, zone)
	start := now.Add(-historyWindow - 2*time.Hour)
	n, ticket, err := s.addNode(ctx, "long", false, start)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.enroll(ctx, wire.Enrollment{NodeID: n.ID, Ticket: ticket, AgentToken: "test", MonitorFrom: start.UnixMilli()}, start); err != nil {
		t.Fatal(err)
	}
	c := wire.Connection{ID: "long", StartedAt: start.UnixMilli(), SourceIP: "192.0.2.4"}
	send := func(at time.Time, upload int64) {
		t.Helper()
		c.Upload, c.ObservedAt = upload, at.UnixMilli()
		if err := s.report(ctx, "test", wire.Report{Connections: []wire.Connection{c}}, at); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int64) {
		t.Helper()
		var total int64
		if err := s.db.QueryRow("SELECT coalesce(sum(upload),0) FROM traffic").Scan(&total); err != nil || total != want {
			t.Fatalf("retained upload = %d, want %d: %v", total, want, err)
		}
	}
	send(start, 1000)
	send(now.Add(-time.Minute), 1100)
	if err := s.prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	check(100)
	send(now, 1110)
	send(now, 1110)
	check(110)
	if err := s.prune(ctx, now.Add(historyWindow+time.Hour)); err != nil {
		t.Fatal(err)
	}
	check(0)
}
