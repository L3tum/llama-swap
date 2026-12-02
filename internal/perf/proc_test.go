package perf

import (
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseNvidiaSmiComputeApps_AggregatesByPID(t *testing.T) {
	output := "123, 1024, /usr/bin/llama-server\n123, 512, /usr/bin/llama-server\n456, 256, python\n"

	result := parseNvidiaSmiComputeApps(output)

	require.Len(t, result, 2)
	byPID := map[int]GpuProcStat{}
	for _, p := range result {
		byPID[p.PID] = p
	}
	assert.Equal(t, 1536, byPID[123].MemUsedMB)
	assert.Equal(t, "/usr/bin/llama-server", byPID[123].ProcessName)
	assert.Equal(t, 256, byPID[456].MemUsedMB)
	assert.Equal(t, "python", byPID[456].ProcessName)
}

func TestParseNvidiaSmiComputeApps_ProcessNameWithComma(t *testing.T) {
	output := "123, 1024, \"/path/with,comma/llama-server\"\n"

	result := parseNvidiaSmiComputeApps(output)

	require.Len(t, result, 1)
	assert.Equal(t, 123, result[0].PID)
	assert.Equal(t, 1024, result[0].MemUsedMB)
	assert.Equal(t, "/path/with,comma/llama-server", result[0].ProcessName)
}

func TestParseNvidiaSmiComputeApps_SkipsInvalidRows(t *testing.T) {
	output := "bad, 1024, proc\n123, bad, proc\n0, 1, proc\n456, 256, ok\n"

	result := parseNvidiaSmiComputeApps(output)

	require.Len(t, result, 1)
	assert.Equal(t, 456, result[0].PID)
	assert.Equal(t, 256, result[0].MemUsedMB)
}

// newTestProcessStats returns a stopped ProcessStats that collects
// nothing, so the tests never spawn real nvidia-smi readers.
func newTestProcessStats(every time.Duration) *ProcessStats {
	p := NewProcessStats(config.PerformanceConfig{Every: every})
	p.collect = func() []GpuProcStat { return nil }
	return p
}

func TestProcessStats_UpdateConfigStartsWhenEnabledAndStopsWhenDisabled(t *testing.T) {
	p := newTestProcessStats(config.MinPerformanceEvery)
	defer p.Stop()

	// Not running -> enabled starts the poller.
	p.UpdateConfig(config.PerformanceConfig{Every: config.MinPerformanceEvery})
	p.mu.Lock()
	running := p.stopCancel != nil
	p.mu.Unlock()
	assert.True(t, running, "enabled UpdateConfig must start the poller")

	// Running -> disabled stops it again.
	p.UpdateConfig(config.PerformanceConfig{Every: config.MinPerformanceEvery, Disabled: true})
	p.mu.Lock()
	running = p.stopCancel != nil
	p.mu.Unlock()
	assert.False(t, running, "disabled UpdateConfig must stop the poller")
}

// TestProcessStats_UpdateConfigUnchangedIntervalKeepsRunningPoller pins the
// no-restart side of the interval logic: a running poller whose clamped
// interval did not change keeps its ticker. A restart would Stop the
// poller first, which drops the stored snapshots, so a surviving snapshot
// proves no restart happened. The test is structural: with a 5s minimum
// interval no tick can fire while it runs.
func TestProcessStats_UpdateConfigUnchangedIntervalKeepsRunningPoller(t *testing.T) {
	p := newTestProcessStats(config.MinPerformanceEvery)
	p.UpdateConfig(config.PerformanceConfig{Every: config.MinPerformanceEvery})
	defer p.Stop()

	p.Record([]GpuProcStat{{PID: 1}})

	p.UpdateConfig(config.PerformanceConfig{Every: config.MinPerformanceEvery})

	require.NotNil(t, p.Latest(), "unchanged interval must not restart the running poller (a restart drops the snapshots)")
}

// TestProcessStats_UpdateConfigChangedIntervalRestartsRunningPoller pins
// the hot-reload fix: while the poller is running, a clamped interval
// change must restart it so the live ticker picks up the new interval.
// The restart's Stop() drops the stored snapshots, so their absence
// proves the restart. Structural for the same reason as the unchanged
// interval test above.
func TestProcessStats_UpdateConfigChangedIntervalRestartsRunningPoller(t *testing.T) {
	newEvery := 10 * time.Second
	p := newTestProcessStats(config.MinPerformanceEvery)
	p.UpdateConfig(config.PerformanceConfig{Every: config.MinPerformanceEvery})
	defer p.Stop()

	p.Record([]GpuProcStat{{PID: 1}})

	p.UpdateConfig(config.PerformanceConfig{Every: newEvery})

	assert.Nil(t, p.Latest(), "interval change while running must restart the poller (the restart drops the snapshots)")

	p.mu.Lock()
	every := p.every
	capacity := p.ring.Cap()
	p.mu.Unlock()
	assert.Equal(t, newEvery, every)
	assert.Equal(t, procRingCapacity(newEvery), capacity, "ring capacity must follow the new interval")
}

// TestProcessStats_StartUsesLockedInterval captures the Start-side half of
// the fix: the ticker's interval is read under the lock, so a config
// change applied between Start's checks and the goroutine's ticker cannot
// be observed out of lock. The captured value is asserted through the
// ring capacity, which is derived from the same interval.
func TestProcessStats_StartUsesLockedInterval(t *testing.T) {
	p := newTestProcessStats(10 * time.Second)
	defer p.Stop()
	p.Start()

	p.mu.Lock()
	running := p.stopCancel != nil
	capacity := p.ring.Cap()
	p.mu.Unlock()
	require.True(t, running)
	assert.Equal(t, procRingCapacity(10*time.Second), capacity)

	// A second Start while polling is a no-op, not a restart.
	p.Start()
	p.mu.Lock()
	capacity = p.ring.Cap()
	p.mu.Unlock()
	assert.Equal(t, procRingCapacity(10*time.Second), capacity)
}
