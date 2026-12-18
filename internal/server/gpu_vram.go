package server

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/dockerutil"
	"github.com/mostlygeek/llama-swap/internal/perf"
	psprocess "github.com/shirou/gopsutil/v4/process"
)

var (
	processParentPID          = defaultProcessParentPID
	dockerInspectContainerPID = defaultDockerInspectContainerPID
)

// dockerPIDNegativeTTL is how long an empty or failed docker inspect is
// remembered before re-querying. Without it, a container that has not
// started yet (or a wedged docker daemon) costs a CLI spawn per
// performance tick per model.
const dockerPIDNegativeTTL = 2 * time.Second

type dockerPIDCache struct {
	mu      sync.Mutex
	entries map[string]dockerPIDEntry // keyed by modelID; at most one live entry per model
}

type dockerPIDEntry struct {
	procPID    int
	pids       []int
	negative   bool // last inspect found no PIDs (or failed) and is still within dockerPIDNegativeTTL
	resolvedAt time.Time
	refreshing bool // an inspect is in flight for this model
}

// rootPIDs returns the root PIDs of the container(s) the model runs in, for
// attributing GPU processes to it. A resolved PID list is served as long as
// the model's process PID is unchanged; an empty or failed inspect is
// served for dockerPIDNegativeTTL so a not-yet-started container or a
// wedged docker daemon costs at most one CLI spawn per negative window.
// The inspect runs outside the lock, so a concurrent caller is served the
// current entry instead of starting a second CLI call.
func (c *dockerPIDCache) rootPIDs(modelID string, procPID int, mc config.ModelConfig) []int {
	ref, binary := containerRefAndBinary(mc)
	if ref == "" || procPID <= 0 {
		return nil
	}

	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]dockerPIDEntry)
	}
	entry, ok := c.entries[modelID]
	if ok && entry.procPID != procPID {
		// The model's process restarted, so the cached PIDs describe the
		// old process: drop the entry and re-resolve below.
		delete(c.entries, modelID)
		ok = false
	}
	if ok {
		switch {
		case !entry.negative:
			// A resolved entry with PIDs stays fresh until the process
			// PID changes.
			c.mu.Unlock()
			return entry.pids
		case time.Since(entry.resolvedAt) <= dockerPIDNegativeTTL:
			// An empty result (or failure) that is still within the
			// negative window.
			c.mu.Unlock()
			return entry.pids
		case entry.refreshing:
			// An inspect is in flight for this model: serve what we have
			// instead of spawning a second CLI call.
			c.mu.Unlock()
			return entry.pids
		}
		entry.refreshing = true
		c.entries[modelID] = entry
	} else {
		// No usable entry: record the in-flight inspect so concurrent
		// callers do not spawn a second CLI call.
		c.entries[modelID] = dockerPIDEntry{
			procPID:    procPID,
			negative:   true,
			resolvedAt: time.Now(),
			refreshing: true,
		}
	}
	c.mu.Unlock()

	pid, err := dockerInspectContainerPID(binary, ref)
	var pids []int
	if err == nil && pid > 0 {
		pids = []int{pid}
	}

	c.mu.Lock()
	if entry, ok := c.entries[modelID]; ok && entry.procPID == procPID {
		// Write back only for the same process we inspected for: a
		// restart in flight deletes the entry, and the result would
		// belong to the old process.
		if err == nil {
			entry.pids = pids
			entry.negative = len(pids) == 0
			entry.resolvedAt = time.Now()
		} else if len(entry.pids) == 0 {
			// The CLI failed and there are no PIDs to fall back to:
			// treat it as negative so we do not re-spawn the CLI on
			// every tick.
			entry.negative = true
			entry.resolvedAt = time.Now()
		}
		entry.refreshing = false
		c.entries[modelID] = entry
	}
	c.mu.Unlock()

	return pids
}

// modelProcessVramMB totals the VRAM used by the model's process and its
// descendants, including the processes of the containers it runs in.
func (s *Server) modelProcessVramMB(modelID string, mc config.ModelConfig, procPID int, procStats []perf.GpuProcStat) int {
	if procPID <= 0 || len(procStats) == 0 {
		return 0
	}

	roots := []int{procPID}
	roots = append(roots, s.vramCache.rootPIDs(modelID, procPID, mc)...)
	return gpuProcessVramMB(roots, procStats)
}

// gpuProcessVramMB totals the VRAM of every process that is one of
// rootPIDs or descends from one.
func gpuProcessVramMB(rootPIDs []int, procStats []perf.GpuProcStat) int {
	if len(rootPIDs) == 0 || len(procStats) == 0 {
		return 0
	}

	roots := make(map[int]struct{}, len(rootPIDs))
	for _, pid := range rootPIDs {
		if pid > 0 {
			roots[pid] = struct{}{}
		}
	}
	if len(roots) == 0 {
		return 0
	}

	parentCache := make(map[int]int)
	var total int
	for _, p := range procStats {
		if pidInTree(p.PID, roots, parentCache) {
			total += p.MemUsedMB
		}
	}
	return total
}

// pidInTree reports whether pid is one of roots or a descendant of one,
// walking host parent PIDs with a shared per-request cache.
func pidInTree(pid int, roots map[int]struct{}, parentCache map[int]int) bool {
	seen := make(map[int]struct{})
	for pid > 0 {
		if _, ok := roots[pid]; ok {
			return true
		}
		if _, ok := seen[pid]; ok {
			return false
		}
		seen[pid] = struct{}{}

		ppid, ok := parentCache[pid]
		if !ok {
			var err error
			ppid, err = processParentPID(pid)
			if err != nil {
				return false
			}
			parentCache[pid] = ppid
		}
		if ppid <= 0 || ppid == pid {
			return false
		}
		pid = ppid
	}
	return false
}

// defaultProcessParentPID returns the parent PID of pid, or 0 with an
// error when the process does not exist.
func defaultProcessParentPID(pid int) (int, error) {
	p, err := psprocess.NewProcess(int32(pid))
	if err != nil {
		return 0, err
	}
	ppid, err := p.Ppid()
	return int(ppid), err
}

// containerRefAndBinary reports the container name or ID a docker/podman
// run command starts, plus the runtime binary that created it (needed to
// attribute GPU processes to the model that owns the container and to
// inspect it with the same runtime). --name wins over --cidfile when
// both are present. Returns "" for both when the cmd is not a
// docker/podman run command or names no container.
func containerRefAndBinary(mc config.ModelConfig) (ref, binary string) {
	spec, err := dockerutil.ParseRun(mc.Cmd)
	if err != nil {
		return "", ""
	}
	ref, err = spec.ContainerRef()
	if err != nil {
		return "", ""
	}
	return ref, spec.Binary
}

// defaultDockerInspectContainerPID runs
// `<binary> inspect --format {{.State.Pid}} <ref>` with a 2s timeout and
// parses the reported PID.
//
// NOTE: dockerutil.Inspect (adoption planning) uses a 10s timeout; these
// hot-path calls use short timeouts on purpose — do not "unify" them
// without re-reading this note.
func defaultDockerInspectContainerPID(binary, ref string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, binary, "inspect", "--format", "{{.State.Pid}}", ref).Output()
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, err
	}
	return pid, nil
}
