package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/wire"
)

const accessEntry = `{"ts":1750000002.5,"request":{"remote_ip":"::ffff:192.0.2.1","method":"CONNECT","proto":"HTTP/2.0","host":"example.org:443","headers":{"X-Forwarded-For":["10.0.0.1"]}},"bytes_read":123,"user_id":"alice","duration":1.25,"size":456,"status":200}`

func TestCaddyConnection(t *testing.T) {
	const from = 1750000001250
	c, ok := caddyConnection([]byte(accessEntry), from)
	if !ok || c.StartedAt != from || c.ClosedAt != from+1250 || c.ObservedAt != c.ClosedAt || c.SourceIP != "192.0.2.1" || c.Destination != "example.org:443" || c.Upload != 123 || c.Download != 456 || c.User != "alice" || c.Inbound != "naive" {
		t.Fatalf("bad tunnel: %+v", c)
	}
	if _, ok := caddyConnection([]byte(accessEntry), from+1); ok {
		t.Fatal("pre-enrollment stream")
	}
	for old, replacement := range map[string]string{"CONNECT": "GET", "HTTP/2.0": "HTTP/1.1", "200}": "407}", "example.org": "www.gstatic.com", "bytes_read": "missing", "456": "-1", "::ffff:192.0.2.1": "invalid"} {
		if _, ok := caddyConnection([]byte(strings.ReplaceAll(accessEntry, old, replacement)), from); ok {
			t.Errorf("accepted %s", replacement)
		}
	}
}

func TestAccessLogRotationReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.json")
	var l accessLog
	defer l.close()
	b := newBacklog(false, true)
	poll := func(want int) {
		t.Helper()
		if err := l.poll(t.Context(), path, 1, b); err != nil {
			t.Fatal(err)
		}
		if b.size() != want {
			t.Fatalf("queue size %d, want %d", b.size(), want)
		}
	}
	appendLog := func(data string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(data); err != nil {
			t.Fatal(err)
		}
	}
	appendLog("bad json\n" + accessEntry[:50])
	poll(0)
	appendLog(accessEntry[50:] + "\n")
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	appendLog(strings.Repeat("x", 300000) + "\n" + strings.ReplaceAll(accessEntry, "example.org", "[2001:db8::1]") + "\n")
	poll(2)
	r := b.snapshot(time.Now())
	if r.Dropped != 1 || r.Connections[1].Destination != "[2001:db8::1]:443" {
		t.Fatalf("%+v", r)
	}
	b.acknowledge(r.Connections)
	l.close()
	poll(0)
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	poll(0)
	appendLog(strings.ReplaceAll(accessEntry, "example.org", "another.test") + "\n")
	poll(1)
}

func TestCaddyReplayAtCapacity(t *testing.T) {
	for _, live := range []int{0, wire.BatchSize} {
		t.Run(fmt.Sprintf("live=%d", live), func(t *testing.T) {
			b := newBacklog(live != 0, true)
			path := filepath.Join(t.TempDir(), "access.log")
			var l accessLog
			defer l.close()
			poll := func() {
				t.Helper()
				if err := l.poll(t.Context(), path, 1, b); err != nil {
					t.Fatal(err)
				}
			}

			// Only the first line fits. The second must survive a rotation.
			limit := wire.QueueSize - live
			for i := 0; i < limit-1; i++ {
				b.push(wire.Connection{ID: fmt.Sprint(i)})
			}
			write := func(data string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(data+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(accessEntry + "\n" + strings.Replace(accessEntry, "example.org", "old.test", 1))
			poll()
			if b.size() != limit {
				t.Fatalf("backlog size %d, want %d", b.size(), limit)
			}
			for i := range live {
				b.push(wire.Connection{ID: fmt.Sprintf("live-%d", i)})
			}
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			write(strings.Replace(accessEntry, "example.org", "new.test", 1))
			poll()
			if r := b.snapshot(time.Now()); b.size() != wire.QueueSize || r.Dropped != 0 {
				t.Fatalf("size=%d dropped=%d", b.size(), r.Dropped)
			}
			for b.size() > 0 {
				b.acknowledge(b.snapshot(time.Now()).Connections)
			}
			poll()
			r := b.snapshot(time.Now())
			if r.Dropped != 0 || len(r.Connections) != 2 || r.Connections[0].Destination != "old.test:443" || r.Connections[1].Destination != "new.test:443" {
				t.Fatalf("unexpected replay after rotation: %+v", r)
			}
		})
	}
}
