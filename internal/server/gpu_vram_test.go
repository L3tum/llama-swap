package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

func TestServer_GPUProcessVramMatchesRootAndDescendants(t *testing.T) {
	oldParent := processParentPID
	defer func() { processParentPID = oldParent }()

	parents := map[int]int{
		200: 100,
		300: 200,
		400: 1,
	}
	processParentPID = func(pid int) (int, error) {
		return parents[pid], nil
	}

	got := gpuProcessVramMB([]int{100}, []perf.GpuProcStat{
		{PID: 100, MemUsedMB: 128},
		{PID: 200, MemUsedMB: 256},
		{PID: 300, MemUsedMB: 512},
		{PID: 400, MemUsedMB: 1024},
	})

	if got != 896 {
		t.Fatalf("gpuProcessVramMB() = %d, want 896", got)
	}
}

func TestServer_ContainerRefAndBinary(t *testing.T) {
	dir := t.TempDir()
	cidPath := filepath.Join(dir, "container.id")
	if err := os.WriteFile(cidPath, []byte("abc123\n"), 0o644); err != nil {
		t.Fatalf("write cidfile: %v", err)
	}

	// --name takes precedence over --cidfile: they point at the same
	// container, so the name is the more stable reference.
	ref, binary := containerRefAndBinary(config.ModelConfig{Cmd: "docker run --rm --env FOO=bar --gpus all --name llama-model --cidfile " + cidPath + " image"})
	if ref != "llama-model" || binary != "docker" {
		t.Fatalf("ref=%q binary=%q, want llama-model/docker", ref, binary)
	}

	// Without --name, the cidfile contents are used.
	ref, binary = containerRefAndBinary(config.ModelConfig{Cmd: "docker run --cidfile " + cidPath + " image"})
	if ref != "abc123" || binary != "docker" {
		t.Fatalf("ref=%q binary=%q, want abc123/docker", ref, binary)
	}

	// Podman is accepted the same way docker is, and the binary is
	// reported so inspect runs against the same runtime.
	ref, binary = containerRefAndBinary(config.ModelConfig{Cmd: "podman run --name podman-model image"})
	if ref != "podman-model" || binary != "podman" {
		t.Fatalf("ref=%q binary=%q, want podman-model/podman", ref, binary)
	}

	// A path-qualified binary keeps its path.
	ref, binary = containerRefAndBinary(config.ModelConfig{Cmd: "/usr/local/bin/docker run --name path-model image"})
	if ref != "path-model" || binary != "/usr/local/bin/docker" {
		t.Fatalf("ref=%q binary=%q, want path-model//usr/local/bin/docker", ref, binary)
	}
}

func TestServer_ContainerRefAndBinaryStopsAtImage(t *testing.T) {
	ref, binary := containerRefAndBinary(config.ModelConfig{Cmd: "docker run --rm image --name not-the-container"})
	if ref != "" || binary != "" {
		t.Fatalf("ref=%q binary=%q, want empty after image", ref, binary)
	}
}

func TestServer_ModelProcessVramCachesDockerInspectByProcessPID(t *testing.T) {
	oldParent := processParentPID
	oldInspect := dockerInspectContainerPID
	defer func() {
		processParentPID = oldParent
		dockerInspectContainerPID = oldInspect
	}()

	processParentPID = func(pid int) (int, error) {
		parents := map[int]int{
			900: 800,
		}
		return parents[pid], nil
	}

	inspectCalls := 0
	dockerInspectContainerPID = func(binary, ref string) (int, error) {
		inspectCalls++
		return 800, nil
	}

	s := &Server{}
	mc := config.ModelConfig{Cmd: "docker run --rm --name llama-model image"}
	procStats := []perf.GpuProcStat{{PID: 900, MemUsedMB: 4096}}

	for i := 0; i < 2; i++ {
		if got := s.modelProcessVramMB("m1", mc, 700, procStats); got != 4096 {
			t.Fatalf("modelProcessVramMB() = %d, want 4096", got)
		}
	}
	if inspectCalls != 1 {
		t.Fatalf("inspectCalls = %d, want 1", inspectCalls)
	}

	_ = s.modelProcessVramMB("m1", mc, 701, procStats)
	if inspectCalls != 2 {
		t.Fatalf("inspectCalls after pid change = %d, want 2", inspectCalls)
	}
}

func TestServer_ModelProcessVramIncludesNamedDockerContainer(t *testing.T) {
	oldParent := processParentPID
	oldInspect := dockerInspectContainerPID
	defer func() {
		processParentPID = oldParent
		dockerInspectContainerPID = oldInspect
	}()

	processParentPID = func(pid int) (int, error) {
		parents := map[int]int{
			900: 800,
		}
		return parents[pid], nil
	}
	dockerInspectContainerPID = func(binary, ref string) (int, error) {
		if binary != "docker" {
			t.Fatalf("inspect binary = %q, want docker", binary)
		}
		if ref != "llama-model" {
			t.Fatalf("inspect ref = %q, want llama-model", ref)
		}
		return 800, nil
	}

	// A fresh server has no cached entries, so the method behaves the
	// same as a direct inspect here.
	s := &Server{}
	got := s.modelProcessVramMB(
		"m1",
		config.ModelConfig{Cmd: "docker run --rm --name llama-model image"},
		700,
		[]perf.GpuProcStat{
			{PID: 900, MemUsedMB: 4096},
			{PID: 901, MemUsedMB: 512},
		},
	)

	if got != 4096 {
		t.Fatalf("modelProcessVramMB() = %d, want 4096", got)
	}
}
