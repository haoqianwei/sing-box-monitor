package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/wire"
)

// Caddy writes one access entry when the HTTP/2 CONNECT stream ends.
// HTTP/1 hijacks the socket, so its body counters cannot measure the tunnel.
func caddyConnection(line []byte, from int64) (wire.Connection, bool) {
	var e struct {
		TS       float64
		Duration float64
		Status   int
		Upload   *int64 `json:"bytes_read"`
		Size     *int64
		User     string `json:"user_id"`
		Request  struct {
			Method, Proto, Host string
			RemoteIP            string `json:"remote_ip"`
		}
	}
	if json.Unmarshal(line, &e) != nil || e.Request.Method != "CONNECT" || e.Request.Proto != "HTTP/2.0" || e.Status != 200 ||
		e.Upload == nil || e.Size == nil || e.Duration < 0 || e.TS <= e.Duration {
		return wire.Connection{}, false
	}
	host, port, err := net.SplitHostPort(e.Request.Host)
	if err != nil || host == "" || port == "" || isProbeTarget(host) {
		return wire.Connection{}, false
	}
	end := int64(e.TS * 1000)
	start := int64((e.TS - e.Duration) * 1000)
	if start < from {
		return wire.Connection{}, false
	}
	c := wire.Connection{ID: wire.Hash(string(line)), Inbound: "naive", SourceIP: e.Request.RemoteIP, Destination: e.Request.Host, User: e.User,
		StartedAt: start, ObservedAt: end, ClosedAt: end, Upload: *e.Upload, Download: *e.Size}
	ok := c.NormalizeAndValidate()
	return c, ok
}

type accessLog struct {
	file     *os.File
	reader   *bufio.Reader
	offset   int64
	partial  []byte
	skipping bool
	pending  *wire.Connection
}

func (l *accessLog) close() {
	if l.file != nil {
		_ = l.file.Close()
	}
	*l = accessLog{}
}

// Drain the old inode before switching to a rotated log. A restart replays
// the current file using stable IDs, so Hub retries don't inflate traffic.
func (l *accessLog) poll(ctx context.Context, path string, from int64, b *backlog) error {
	// Log replay can wait. Leave a batch free for live sing-box events.
	limit := wire.QueueSize
	if b.hasAPI {
		limit -= wire.BatchSize
	}
	for {
		if l.file == nil {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			l.file = f
			l.reader = bufio.NewReaderSize(f, 64<<10)
		}
		for ctx.Err() == nil {
			if l.pending != nil {
				if !b.tryPush(*l.pending, limit) {
					break
				}
				l.pending = nil
			}
			part, err := l.reader.ReadSlice('\n')
			l.offset += int64(len(part))
			if !l.skipping {
				if len(l.partial)+len(part) > 256<<10 {
					l.skipping = true
					l.partial = nil
					b.drop()
				} else {
					l.partial = append(l.partial, part...)
				}
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			if !l.skipping {
				if c, ok := caddyConnection(l.partial, from); ok {
					l.pending = &c
				}
			}
			l.partial = l.partial[:0]
			l.skipping = false
		}
		current, err := os.Stat(path)
		if err != nil {
			return err
		}
		opened, err := l.file.Stat()
		if err != nil {
			return err
		}
		if ctx.Err() != nil || l.pending != nil || (os.SameFile(current, opened) && current.Size() >= l.offset) {
			return nil
		}
		l.close()
	}
}

func watchCaddy(ctx context.Context, cfg wire.AgentConfig, b *backlog, ready chan<- struct{}) {
	var log accessLog
	defer log.close()
	var failed bool
	for {
		err := log.poll(ctx, wire.CaddyLogPath, cfg.MonitorFrom, b)
		if err != nil {
			if !failed {
				slog.Warn("Caddy access log unavailable", "error", err)
			}
			if !errors.Is(err, os.ErrNotExist) {
				log.close()
			}
			b.setCaddyStatus(time.Time{})
		} else {
			b.setCaddyStatus(time.Now())
		}
		failed = err != nil
		if ready != nil {
			close(ready)
			ready = nil
		}
		wait(ctx, time.Second, nil)
		if ctx.Err() != nil {
			return
		}
	}
}
