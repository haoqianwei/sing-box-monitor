package agent

import (
	"sync"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/wire"
)

type connectionKey struct {
	id        string
	startedAt int64
}

func key(c wire.Connection) connectionKey {
	return connectionKey{c.ID, c.StartedAt}
}

type backlog struct {
	mu          sync.Mutex
	pending     []connectionKey
	latest      map[connectionKey]wire.Connection
	seen        map[connectionKey]wire.Connection
	recent      []connectionKey
	recentIndex int
	dropped     uint64
	hasAPI      bool
	hasCaddy    bool
	caddyAt     time.Time
	connected   bool
	active      *int
	statusAt    time.Time
	ready       chan struct{}
}

func newBacklog(hasAPI, hasCaddy bool) *backlog {
	return &backlog{
		hasAPI:   hasAPI,
		hasCaddy: hasCaddy,
		latest:   make(map[connectionKey]wire.Connection),
		pending:  make([]connectionKey, 0, wire.QueueSize),
		seen:     make(map[connectionKey]wire.Connection),
		recent:   make([]connectionKey, 0, wire.QueueSize),
		ready:    make(chan struct{}, 1),
	}
}

func (b *backlog) drop() {
	b.mu.Lock()
	b.dropped++
	b.mu.Unlock()
}

func (b *backlog) push(c wire.Connection) {
	if !b.tryPush(c, wire.QueueSize) {
		b.drop()
	}
}

// tryPush returns false only when the caller must retry or drop the sample.
func (b *backlog) tryPush(c wire.Connection, limit int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := key(c)
	if _, pending := b.latest[k]; pending {
		b.latest[k] = c
		return true
	}
	if prev, found := b.seen[k]; found && prev.Upload == c.Upload && prev.Download == c.Download && prev.ClosedAt == c.ClosedAt {
		return true
	}
	if len(b.pending) >= limit {
		return false
	}
	b.pending = append(b.pending, k)
	b.latest[k] = c
	if len(b.pending) == 1 || len(b.pending) == wire.BatchSize {
		select {
		case b.ready <- struct{}{}:
		default:
		}
	}
	return true
}

func (b *backlog) size() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

func (b *backlog) setConnected(connected bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.connected = connected
}

func (b *backlog) setStatus(active int, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.active, b.statusAt = &active, at
}

func (b *backlog) setCaddyStatus(at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.caddyAt = at
}

func (b *backlog) snapshot(now time.Time) wire.Report {
	b.mu.Lock()
	defer b.mu.Unlock()
	report := wire.Report{Dropped: b.dropped}
	for _, k := range b.pending[:min(wire.BatchSize, len(b.pending))] {
		report.Connections = append(report.Connections, b.latest[k])
	}
	if b.hasAPI && !b.statusAt.IsZero() && now.Sub(b.statusAt) < heartbeatInterval {
		report.Active = b.active
	}
	apiOK := b.connected && report.Active != nil
	caddyOK := !b.caddyAt.IsZero() && now.Sub(b.caddyAt) < heartbeatInterval
	report.StreamOK = (!b.hasAPI || apiOK) && (!b.hasCaddy || caddyOK)
	return report
}

func (b *backlog) acknowledge(sent []wire.Connection) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range sent {
		k := key(c)
		// A newer sample may have arrived while the request was in flight.
		if b.latest[k] != c {
			b.pending = append(b.pending, k)
			continue
		}
		delete(b.latest, k)
		if _, found := b.seen[k]; !found {
			if len(b.recent) < wire.QueueSize {
				b.recent = append(b.recent, k)
			} else {
				delete(b.seen, b.recent[b.recentIndex])
				b.recent[b.recentIndex] = k
				b.recentIndex = (b.recentIndex + 1) % wire.QueueSize
			}
		}
		b.seen[k] = c
	}
	b.pending = b.pending[len(sent):]
}
