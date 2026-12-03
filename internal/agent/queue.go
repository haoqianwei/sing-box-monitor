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
	pending     []wire.Connection
	seen        map[connectionKey]struct{}
	recent      []connectionKey
	recentIndex int
	dropped     uint64
	connected   bool
	active      int
	statusAt    time.Time
	ready       chan struct{}
}

func newBacklog() *backlog {
	return &backlog{
		pending: make([]wire.Connection, 0, wire.QueueSize),
		seen:    make(map[connectionKey]struct{}, 2*wire.QueueSize),
		recent:  make([]connectionKey, 0, wire.QueueSize),
		ready:   make(chan struct{}, 1),
	}
}

func (b *backlog) push(c wire.Connection) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := key(c)
	if _, found := b.seen[k]; found {
		return
	}
	if len(b.pending) >= wire.QueueSize {
		b.dropped++
		return
	}
	b.pending = append(b.pending, c)
	b.seen[k] = struct{}{}
	if len(b.pending) == 1 || len(b.pending) == wire.BatchSize {
		select {
		case b.ready <- struct{}{}:
		default:
		}
	}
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
	b.active, b.statusAt = active, at
}

func (b *backlog) snapshot(now time.Time) wire.Report {
	b.mu.Lock()
	defer b.mu.Unlock()
	report := wire.Report{Dropped: b.dropped,
		Connections: append([]wire.Connection(nil), b.pending[:min(wire.BatchSize, len(b.pending))]...)}
	if !b.statusAt.IsZero() && now.Sub(b.statusAt) < 15*time.Second {
		active := b.active
		report.Active = &active
		report.StreamOK = b.connected
	}
	return report
}

func (b *backlog) acknowledge(count int) {
	if count == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.pending[:count] {
		k := key(c)
		if len(b.recent) < wire.QueueSize {
			b.recent = append(b.recent, k)
			continue
		}
		delete(b.seen, b.recent[b.recentIndex])
		b.recent[b.recentIndex] = k
		b.recentIndex = (b.recentIndex + 1) % wire.QueueSize
	}
	copy(b.pending, b.pending[count:])
	clear(b.pending[len(b.pending)-count:])
	b.pending = b.pending[:len(b.pending)-count]
}
