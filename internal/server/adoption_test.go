package server

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/dockerutil"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
)

// TestServer_DetachAdoptions verifies that the detach list passed to the old
// server's ShutdownWithDetach covers exactly the adopted models whose
// process is still alive (ready or starting) under the old server.
func TestServer_DetachAdoptions(t *testing.T) {
	old := &stubRouter{running: map[string]process.ProcessState{
		"m1": process.StateReady,    // adopted -> detach
		"m2": process.StateReady,    // adopted -> detach
		"m3": process.StateStopped,  // adopted but not running -> skip
		"m4": process.StateStarting, // adopted and still starting -> detach
		"m5": process.StateStopping, // adopted but mid-stop -> skip
	}}
	oldSrv := &Server{local: old}
	newSrv := &Server{adoption: &adoptionPlan{Adopted: map[string]*adoptedModel{
		"m1": {Spec: &dockerutil.RunSpec{Name: "m1"}},
		"m2": {Spec: &dockerutil.RunSpec{Name: "m2"}},
		"m3": {Spec: &dockerutil.RunSpec{Name: "m3"}},
		"m4": {Spec: &dockerutil.RunSpec{Name: "m4"}},
	}}}

	got := DetachAdoptions(oldSrv, newSrv)
	want := []string{"m1", "m2", "m4"}
	if len(got) != len(want) {
		t.Fatalf("DetachAdoptions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("DetachAdoptions = %v, want %v", got, want)
		}
	}

	// No adoption plan -> nothing to detach.
	if got := DetachAdoptions(oldSrv, &Server{}); got != nil {
		t.Errorf("DetachAdoptions with no plan = %v, want nil", got)
	}

	// Old server with no local router -> nothing to detach.
	if got := DetachAdoptions(&Server{}, newSrv); got != nil {
		t.Errorf("DetachAdoptions with no old local = %v, want nil", got)
	}
}

// TestServer_ShutdownWithDetach_DetachesNamedModels verifies that
// Server.ShutdownWithDetach forwards the detach list to the local router,
// while a plain Shutdown never reports a detach call.
func TestServer_ShutdownWithDetach_DetachesNamedModels(t *testing.T) {
	local := newStubRouter([]string{"m1", "m2"}, "ok")
	s := newTestServer(local, nil)

	if err := s.ShutdownWithDetach(time.Second, []string{"m1"}); err != nil {
		t.Fatalf("ShutdownWithDetach: %v", err)
	}
	if got := local.detachCalls.Load(); got != 1 {
		t.Errorf("local.detachCalls=%d, want 1 (ShutdownWithDetach forwards the detach list)", got)
	}
	if got := local.lastDetachList; len(got) != 1 || got[0] != "m1" {
		t.Errorf("local.lastDetachList=%v, want [m1]", got)
	}

	local2 := newStubRouter([]string{"m1"}, "ok")
	s2 := newTestServer(local2, nil)
	if err := s2.Shutdown(time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := local2.detachCalls.Load(); got != 0 {
		t.Errorf("local2.detachCalls=%d, want 0 (plain Shutdown must not detach)", got)
	}
}

// fakeDockerScript writes a `docker` script into dir that records every
// invocation (one argv line) to dir/docker.argv, answers `inspect <ref>` with
// the canned JSON for refs present in containers (failing with docker's "No
// such container" message otherwise), answers `start <ref>` with success (like
// docker's no-op-on-running semantics), and emulates `docker wait <ref>` by
// staying alive until SIGTERM. The ref is $2 because dockerutil.Inspect passes
// no --format; the status probe in container_name.go uses a template and takes
// it as $4.
func fakeDockerScript(t *testing.T, dir string, containers map[string]string) {
	t.Helper()
	var cases strings.Builder
	for ref, json := range containers {
		fmt.Fprintf(&cases, "if [ \"$1\" = \"inspect\" ] && [ \"$2\" = %q ]; then printf %%s %q; exit 0; fi\n", ref, json)
	}
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
if [ "$1" = "start" ]; then
	exit 0
fi
if [ "$1" = "wait" ]; then
	trap 'exit 0' TERM
	while :; do sleep 0.2; done
fi
%secho "Error: No such container: $2" >&2
exit 1
`, filepath.Join(dir, "docker.argv"), cases.String())
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
}

func TestServer_PlanAdoption(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	specJSON := `"Config":{"Image":"img:latest","Env":[],"Entrypoint":null,"Cmd":[]}`
	running := `[{"Id":"abc","Name":"/good",` + specJSON + `,"State":{"Status":"running","Pid":1},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"5800"}]},"Binds":[]}}]`
	// Same spec as the running container but not running: after a host
	// reboot a previously-running container is "exited" (the daemon sets
	// exit code 255), and a never-started one is "created".
	exited := `[{"Id":"def","Name":"/exitd",` + specJSON + `,"State":{"Status":"exited","Pid":0},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"5800"}]},"Binds":[]}}]`
	created := `[{"Id":"cde","Name":"/createdc",` + specJSON + `,"State":{"Status":"created","Pid":0},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"5800"}]},"Binds":[]}}]`
	paused := `[{"Id":"pau","Name":"/pausedc",` + specJSON + `,"State":{"Status":"paused","Pid":1},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"5800"}]},"Binds":[]}}]`
	fakeDockerScript(t, dir, map[string]string{
		"good":     running,
		"exitd":    exited,
		"createdc": created,
		"pausedc":  paused,
		"changed":  running, // running, but the spec will not match it
	})
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// The config loader assigns the ${PORT} macro; planAdoption sees the
	// expanded command, so substitute a concrete port here.
	port := "5800"
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"good": {
			Cmd:   fmt.Sprintf("docker run --name good -p %s:8080 img:latest", port),
			Adopt: true,
		},
		"exitd": {
			Cmd:   fmt.Sprintf("docker run --name exitd -p %s:8080 img:latest", port),
			Adopt: true,
		},
		"createdc": {
			Cmd:   fmt.Sprintf("docker run --name createdc -p %s:8080 img:latest", port),
			Adopt: true,
		},
		"pausedc": {
			Cmd:   fmt.Sprintf("docker run --name pausedc -p %s:8080 img:latest", port),
			Adopt: true,
		},
		"changed": {
			// The container has no env vars, so this spec declines.
			Cmd:   fmt.Sprintf("docker run --name changed --env NEW=1 -p %s:8080 img:latest", port),
			Adopt: true,
		},
		"missing": {
			// No container at all -> declined with docker's message.
			Cmd:   fmt.Sprintf("docker run --name missing -p %s:8080 img:latest", port),
			Adopt: true,
		},
	}}

	plan := planAdoption(context.Background(), cfg, logmon.NewWriter(io.Discard))

	if _, ok := plan.Adopted["good"]; !ok {
		t.Errorf("good not adopted; declined = %v", plan.Declined)
	}
	if _, ok := plan.Adopted["exitd"]; !ok {
		t.Errorf("exitd not adopted (an exited container with a matching spec must be adopted so the attach can start it); declined = %v", plan.Declined)
	}
	if _, ok := plan.Adopted["createdc"]; !ok {
		t.Errorf("createdc not adopted (a created container with a matching spec must be adopted so the attach can start it); declined = %v", plan.Declined)
	}
	if reason, ok := plan.Declined["pausedc"]; !ok || !strings.Contains(reason, "not running") {
		t.Errorf("pausedc declined with %q, want mention of 'not running' (docker cannot start a paused container)", reason)
	}
	if reason, ok := plan.Declined["changed"]; !ok || !strings.Contains(reason, "env") {
		t.Errorf("changed declined with %q, want mention of 'env'", reason)
	}
	if reason, ok := plan.Declined["missing"]; !ok || !strings.Contains(reason, "No such container") {
		t.Errorf("missing declined with %q, want docker's 'No such container' message", reason)
	}
}

// waitForDockerLog polls the fake docker's argv log until want appears or
// timeout elapses, returning whatever was read (nil when the file never
// appeared). The child writes its argv asynchronously after cmd.Start()
// returns, so a single read right after the process reports ready can miss
// the first line.
func waitForDockerLog(t *testing.T, logFile, want string, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var got []byte
	for {
		if b, err := os.ReadFile(logFile); err == nil {
			got = b
			if strings.Contains(string(b), want) {
				return got
			}
		}
		if time.Now().After(deadline) {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestServer_NewAppliesAdoption is the end-to-end adoption check: with a
// model configured adopt: true and a matching container "running" (a fake
// docker says so), server.New marks the model's process and the eager attach
// tracks the container via `docker wait` instead of executing the model's
// docker run command, bringing the model to StateReady.
func TestServer_NewAppliesAdoption(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	running := `[{"Id":"abc123","Name":"/m1","Config":{"Image":"img:latest","Env":[],"Entrypoint":null,"Cmd":[]},"State":{"Status":"running","Pid":1},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"5800"}]},"Binds":[]}}]`
	fakeDockerScript(t, dir, map[string]string{"m1": running})
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := config.Config{HealthCheckTimeout: 15}
	// The group router only builds processes for models in a group.
	cfg.Routing.Router.Use = "group"
	cfg.Routing.Router.Settings.Groups = map[string]config.GroupConfig{
		"g1": {Members: []string{"m1"}},
	}
	cfg.Models = map[string]config.ModelConfig{
		"m1": {
			Cmd:           "docker run --name m1 -p 5800:8080 img:latest",
			Adopt:         true,
			Proxy:         "http://127.0.0.1:5800",
			CheckEndpoint: "none",
		},
	}

	discard := logmon.NewGroup(io.Discard, true, true, true)
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	defer st.Close()

	s, err := New(cfg, discard, nil, nil, st, BuildInfo{}, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Shutdown(time.Second) })

	plan := s.adoption
	if _, ok := plan.Adopted["m1"]; !ok {
		t.Fatalf("m1 not in the adoption plan: declined = %v", plan.Declined)
	}

	// The eager attach must bring the model to StateReady.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if s.local.GetProcess("m1").State() == process.StateReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("model never became ready: %s", s.local.GetProcess("m1").State())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The fake docker's argv log shows `wait <container-id>` and never the
	// model cmd. Poll with a deadline: StateReady is set as soon as
	// cmd.Start() returns, so the child's first echo may not have executed
	// yet (a single read here flakes on a loaded CI runner).
	got := waitForDockerLog(t, filepath.Join(dir, "docker.argv"), "wait abc123", 5*time.Second)
	if got == nil {
		t.Fatalf("fake docker never ran")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(got)), "\n") {
		if strings.Contains(line, "run") {
			t.Errorf("model cmd ran during adoption: %q", line)
		}
	}
	if !strings.Contains(string(got), "wait abc123") {
		t.Errorf("docker wait on the container ID never ran: %q", string(got))
	}
}

// TestServer_NewAppliesAdoptionStartsExitedContainer verifies the
// restart-after-host-reboot flow: the container exists with the right spec
// but is "exited", so the plan adopts it and the attach
// runs `docker start <id>` before `docker wait <id>`.
func TestServer_NewAppliesAdoptionStartsExitedContainer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	exited := `[{"Id":"abc123","Name":"/m1","Config":{"Image":"img:latest","Env":[],"Entrypoint":null,"Cmd":[]},"State":{"Status":"exited","Pid":0},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"5800"}]},"Binds":[]}}]`
	fakeDockerScript(t, dir, map[string]string{"m1": exited})
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := config.Config{HealthCheckTimeout: 15}
	cfg.Routing.Router.Use = "group"
	cfg.Routing.Router.Settings.Groups = map[string]config.GroupConfig{
		"g1": {Members: []string{"m1"}},
	}
	cfg.Models = map[string]config.ModelConfig{
		"m1": {
			Cmd:           "docker run --name m1 -p 5800:8080 img:latest",
			Adopt:         true,
			Proxy:         "http://127.0.0.1:5800",
			CheckEndpoint: "none",
		},
	}

	discard := logmon.NewGroup(io.Discard, true, true, true)
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	defer st.Close()

	s, err := New(cfg, discard, nil, nil, st, BuildInfo{}, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Shutdown(time.Second) })

	plan := s.adoption
	if _, ok := plan.Adopted["m1"]; !ok {
		t.Fatalf("m1 not in the adoption plan: declined = %v", plan.Declined)
	}

	// The eager attach (start + wait) must bring the model to StateReady.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if s.local.GetProcess("m1").State() == process.StateReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("model never became ready: %s", s.local.GetProcess("m1").State())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Poll for the LAST invocation (wait): by the time it is in the log,
	// the earlier start invocation is guaranteed to be there too.
	got := waitForDockerLog(t, filepath.Join(dir, "docker.argv"), "wait abc123", 5*time.Second)
	if got == nil {
		t.Fatalf("fake docker never ran")
	}
	log := string(got)
	startIdx := strings.Index(log, "start abc123")
	waitIdx := strings.Index(log, "wait abc123")
	if startIdx < 0 {
		t.Errorf("docker start on the container ID never ran: %q", log)
	}
	if waitIdx < 0 {
		t.Errorf("docker wait on the container ID never ran: %q", log)
	}
	if startIdx > waitIdx {
		t.Errorf("docker start ran after docker wait: %q", log)
	}
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		if strings.Contains(line, "run") {
			t.Errorf("model cmd ran during adoption: %q", line)
		}
	}
}

// TestServer_AdoptModelIDs verifies that the shutdown detach set is exactly
// the models configured with adopt: true, sorted for stable output.
func TestServer_AdoptModelIDs(t *testing.T) {
	s := &Server{cfg: config.Config{Models: map[string]config.ModelConfig{
		"a": {Adopt: true},
		"b": {Adopt: false},
		"c": {Adopt: true},
		"d": {},
	}}}
	if got, want := s.AdoptModelIDs(), []string{"a", "c"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("AdoptModelIDs = %v, want %v", got, want)
	}
	if got := (&Server{}).AdoptModelIDs(); len(got) != 0 {
		t.Errorf("AdoptModelIDs with no models = %v, want empty", got)
	}
}

// TestServer_ShutdownDetachesAdoptModels verifies the restart-adoption flow:
// shutting the server down with the adopt-enabled models in the detach list
// kills the tracked docker client without running cmdStop, so the container
// keeps running for the next startup to adopt.
func TestServer_ShutdownDetachesAdoptModels(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	running := `[{"Id":"abc123","Name":"/m1","Config":{"Image":"img:latest","Env":[],"Entrypoint":null,"Cmd":[]},"State":{"Status":"running","Pid":1},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"5800"}]},"Binds":[]}}]`
	fakeDockerScript(t, dir, map[string]string{"m1": running})
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := config.Config{HealthCheckTimeout: 15}
	cfg.Routing.Router.Use = "group"
	cfg.Routing.Router.Settings.Groups = map[string]config.GroupConfig{
		"g1": {Members: []string{"m1"}},
	}
	cfg.Models = map[string]config.ModelConfig{
		"m1": {
			Cmd:           "docker run --name m1 -p 5800:8080 img:latest",
			Adopt:         true,
			CmdStop:       "docker stop m1",
			Proxy:         "http://127.0.0.1:5800",
			CheckEndpoint: "none",
		},
	}

	discard := logmon.NewGroup(io.Discard, true, true, true)
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	defer st.Close()

	s, err := New(cfg, discard, nil, nil, st, BuildInfo{}, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Wait for the eager attach to bring the model to StateReady.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if s.local.GetProcess("m1").State() == process.StateReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("model never became ready: %s", s.local.GetProcess("m1").State())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The llama-swap shutdown path: detach exactly the adopt-enabled models.
	if ids := s.AdoptModelIDs(); len(ids) != 1 || ids[0] != "m1" {
		t.Fatalf("AdoptModelIDs = %v, want [m1]", ids)
	}
	if err := s.ShutdownWithDetach(time.Second, s.AdoptModelIDs()); err != nil {
		t.Fatalf("ShutdownWithDetach: %v", err)
	}
	// The process is torn down: Stopped if the run loop handled the detach
	// before procCtx cancellation, Shutdown once the (post-detach)
	// procCtx cancel is observed — same sequence the reload path uses.
	if got := s.local.GetProcess("m1").State(); got != process.StateStopped && got != process.StateShutdown {
		t.Errorf("model state after shutdown = %s, want Stopped or Shutdown (process torn down)", got)
	}

	// The fake docker's argv log shows the wait attach and never cmdStop:
	// the client was detached, the container is expected to keep running.
	got := waitForDockerLog(t, filepath.Join(dir, "docker.argv"), "wait abc123", 5*time.Second)
	if got == nil {
		t.Fatalf("fake docker never ran")
	}
	if strings.Contains(string(got), "stop m1") {
		t.Errorf("cmdStop ran during detach shutdown: %q", string(got))
	}
	if !strings.Contains(string(got), "wait abc123") {
		t.Errorf("docker wait attach never ran: %q", string(got))
	}
}

// TestServer_NewAppliesAdoptionSkipsEagerAttachWhenPaused verifies the pause
// gate: starting up while inference is paused must not start adopted models
// eagerly (a reload while paused must not start models either — same code
// path). The one-shot attach flags stay armed, so the model's first start
// after resume still attaches to the container instead of re-running cmd.
func TestServer_NewAppliesAdoptionSkipsEagerAttachWhenPaused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	running := `[{"Id":"abc123","Name":"/m1","Config":{"Image":"img:latest","Env":[],"Entrypoint":null,"Cmd":[]},"State":{"Status":"running","Pid":1},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"5800"}]},"Binds":[]}}]`
	fakeDockerScript(t, dir, map[string]string{"m1": running})
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := config.Config{HealthCheckTimeout: 15}
	cfg.Routing.Router.Use = "group"
	cfg.Routing.Router.Settings.Groups = map[string]config.GroupConfig{
		"g1": {Members: []string{"m1"}},
	}
	cfg.Models = map[string]config.ModelConfig{
		"m1": {
			Cmd:           "docker run --name m1 -p 5800:8080 img:latest",
			Adopt:         true,
			Proxy:         "http://127.0.0.1:5800",
			CheckEndpoint: "none",
		},
	}

	discard := logmon.NewGroup(io.Discard, true, true, true)
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	defer st.Close()

	// Start up while inference is paused.
	ps := NewPauseState()
	ps.set(true)
	s, err := New(cfg, discard, nil, nil, st, BuildInfo{}, nil, nil, nil, ps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Shutdown(time.Second) })

	if _, ok := s.adoption.Adopted["m1"]; !ok {
		t.Fatalf("m1 not in the adoption plan: declined = %v", s.adoption.Declined)
	}

	// Give the eager attach a chance to fire; it must not have.
	time.Sleep(1 * time.Second)
	if got := s.local.GetProcess("m1").State(); got != process.StateStopped {
		t.Fatalf("model state after paused startup = %s, want Stopped (eager attach must be skipped while paused)", got)
	}

	// Resume and start the model: the armed one-shot flag must still attach
	// to the container instead of running the docker run cmd.
	ps.set(false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.local.GetProcess("m1").EnsureReady(ctx, 15*time.Second); err != nil {
		t.Fatalf("EnsureReady after resume: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if s.local.GetProcess("m1").State() == process.StateReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("model never became ready after resume: %s", s.local.GetProcess("m1").State())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The fake docker's argv log shows `wait <container-id>` and never the
	// model cmd. Poll with a deadline: the child writes its argv after
	// EnsureReady may have returned.
	got := waitForDockerLog(t, filepath.Join(dir, "docker.argv"), "wait abc123", 5*time.Second)
	if got == nil {
		t.Fatalf("fake docker never ran")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(got)), "\n") {
		if strings.Contains(line, "run") {
			t.Errorf("model cmd ran during adoption: %q", line)
		}
	}
	if !strings.Contains(string(got), "wait abc123") {
		t.Errorf("docker wait on the container ID never ran: %q", string(got))
	}
}

// TestAPI_ModelStatusReportsAdopt covers the UI indicator: the dashboard
// renders the modelStatus payload pushed over /api/events, so the configured
// adopt flag has to ride on it. Peers have no cmd to adopt with and must never
// be reported as adopting.
func TestAPI_ModelStatusReportsAdopt(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.cfg = config.Config{Models: map[string]config.ModelConfig{
		"adopted": {
			Cmd:   "docker run --rm --name adopted -p 5800:8080 img",
			Proxy: "http://localhost:9001",
			Adopt: true,
		},
		"plain": {Cmd: "docker run --rm --name plain img", Proxy: "http://localhost:9002"},
	}}

	status := s.modelStatus()
	if len(status) != 2 {
		t.Fatalf("modelStatus returned %d models, want 2", len(status))
	}

	byID := map[string]apiModel{}
	for _, m := range status {
		byID[m.Id] = m
	}
	if !byID["adopted"].Adopt {
		t.Errorf("adopted model reported Adopt = false")
	}
	if byID["plain"].Adopt {
		t.Errorf("plain model reported Adopt = true")
	}
}
