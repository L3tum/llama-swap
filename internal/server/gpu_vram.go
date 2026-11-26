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

type dockerPIDCacheKey struct {
	modelID string
	procPID int
}

type dockerPIDCache struct {
	mu      sync.Mutex
	entries map[dockerPIDCacheKey][]int
}

func (c *dockerPIDCache) rootPIDs(modelID string, procPID int, mc config.ModelConfig) []int {
	ref, binary := containerRefAndBinary(mc)
	if ref == "" {
		return nil
	}

	key := dockerPIDCacheKey{modelID: modelID, procPID: procPID}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[dockerPIDCacheKey][]int)
	}
	for existing := range c.entries {
		if existing.modelID == modelID && existing.procPID != procPID {
			delete(c.entries, existing)
		}
	}
	if pids, ok := c.entries[key]; ok {
		return pids
	}

	pids := inspectDockerRootPIDs(binary, []string{ref})
	if len(pids) > 0 {
		c.entries[key] = pids
	}
	return pids
}

func (s *Server) modelProcessVramMB(modelID string, mc config.ModelConfig, procPID int, procStats []perf.GpuProcStat) int {
	if procPID <= 0 || len(procStats) == 0 {
		return 0
	}

	roots := []int{procPID}
	roots = append(roots, s.vramCache.rootPIDs(modelID, procPID, mc)...)
	return gpuProcessVramMB(roots, procStats)
}

func modelProcessVramMB(mc config.ModelConfig, procPID int, procStats []perf.GpuProcStat) int {
	if procPID <= 0 || len(procStats) == 0 {
		return 0
	}

	ref, binary := containerRefAndBinary(mc)
	roots := []int{procPID}
	if ref != "" {
		roots = append(roots, inspectDockerRootPIDs(binary, []string{ref})...)
	}
	return gpuProcessVramMB(roots, procStats)
}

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

func defaultProcessParentPID(pid int) (int, error) {
	p, err := psprocess.NewProcess(int32(pid))
	if err != nil {
		return 0, err
	}
	ppid, err := p.Ppid()
	return int(ppid), err
}

func inspectDockerRootPIDs(binary string, refs []string) []int {
	if len(refs) == 0 {
		return nil
	}

	pids := make([]int, 0, len(refs))
	seen := make(map[int]struct{}, len(refs))
	for _, ref := range refs {
		pid, err := dockerInspectContainerPID(binary, ref)
		if err != nil || pid <= 0 {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		pids = append(pids, pid)
	}
	return pids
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
