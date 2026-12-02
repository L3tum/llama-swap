package perf

import (
	"context"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/ring"
)

// ProcessStats polls per-process GPU memory usage (nvidia-smi
// --query-compute-apps) and keeps a ring of recent snapshots, so the server
// can attribute VRAM to model processes and list GPU processes on the
// Performance page. Per-process data does not fit the Controller's
// Metric/Device model, so it is collected here rather than by a monitor.
type ProcessStats struct {
	mu   sync.Mutex
	ring ring.Buffer[[]GpuProcStat]

	listeners map[chan []GpuProcStat]struct{}

	// collect takes one reading; tests replace it.
	collect func() []GpuProcStat

	// Guarded by p.mu.
	every      time.Duration
	stopCancel context.CancelFunc // nil while not polling
}

// NewProcessStats returns a stopped ProcessStats using the performance
// config's interval, clamped to config.MinPerformanceEvery.
func NewProcessStats(conf config.PerformanceConfig) *ProcessStats {
	every := conf.Every
	if every < config.MinPerformanceEvery {
		every = config.MinPerformanceEvery
	}
	return &ProcessStats{
		ring:      ring.NewBuffer[[]GpuProcStat](procRingCapacity(every)),
		listeners: make(map[chan []GpuProcStat]struct{}),
		collect:   CollectGpuProcs,
		every:     every,
	}
}

// procRingCapacity keeps one hour of snapshots, the same window the
// Controller keeps for metrics.
func procRingCapacity(every time.Duration) int {
	n := int(time.Hour / every)
	if n < 1 {
		n = 1
	}
	return n
}

// Start begins polling every p.every. It does nothing while already
// polling.
func (p *ProcessStats) Start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopCancel != nil {
		return
	}
	// Capture the interval under the lock: the goroutine reads it after
	// Start's lock is released, so the value must be stable.
	every := p.every
	ctx, cancel := context.WithCancel(context.Background())
	p.stopCancel = cancel
	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.Record(p.collect())
			}
		}
	}()
}

// Stop ends polling and drops the stored snapshots, so a disabled monitor
// does not serve stale data.
func (p *ProcessStats) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopCancel != nil {
		p.stopCancel()
		p.stopCancel = nil
	}
	p.ring = ring.NewBuffer[[]GpuProcStat](p.ring.Cap())
}

// UpdateConfig applies a new performance config in place, e.g. after a hot
// reload: it starts polling when enabled and stops it when disabled. While
// enabled and running, a changed interval restarts the poller, because its
// ticker keeps the interval captured at Start.
func (p *ProcessStats) UpdateConfig(conf config.PerformanceConfig) {
	every := conf.Every
	if every < config.MinPerformanceEvery {
		every = config.MinPerformanceEvery
	}

	p.mu.Lock()
	intervalChanged := every != p.every
	if intervalChanged {
		p.every = every
		p.ring = ring.NewBuffer[[]GpuProcStat](procRingCapacity(every))
	}
	running := p.stopCancel != nil
	p.mu.Unlock()

	if !conf.Disabled && !running {
		p.Start()
	} else if conf.Disabled && running {
		p.Stop()
	} else if running && intervalChanged {
		// Still enabled and running: restart so the live ticker picks up
		// the new interval. Stop() drops the snapshots; the ring was
		// already replaced above when the interval changed.
		p.Stop()
		p.Start()
	}
}

// Record stores and publishes one per-process GPU snapshot.
func (p *ProcessStats) Record(procs []GpuProcStat) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ring.Push(procs)
	for l := range p.listeners {
		select {
		case l <- procs:
		default:
		}
	}
}

// Latest returns the most recent per-process GPU stats snapshot, or nil if
// no data has been collected yet.
func (p *ProcessStats) Latest() []GpuProcStat {
	p.mu.Lock()
	defer p.mu.Unlock()
	latest, ok := p.ring.Latest()
	if !ok {
		return nil
	}
	return latest
}

// Subscribe returns a channel that receives each new per-process GPU stats
// snapshot, and an unsubscribe function.
func (p *ProcessStats) Subscribe() (chan []GpuProcStat, func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	procChan := make(chan []GpuProcStat, 1)
	p.listeners[procChan] = struct{}{}
	unsub := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.listeners, procChan)
	}
	return procChan, unsub
}
