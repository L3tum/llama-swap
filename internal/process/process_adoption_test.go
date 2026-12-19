package process

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
)

// writeFakeDocker writes a shell script that records its arguments and
// then stays alive (like `docker wait` against a running container),
// killing itself on SIGTERM. The `start` subcommand exits 0 immediately,
// like `docker start` on an already-running container.
func writeFakeDocker(t *testing.T, argsFile string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	fake := filepath.Join(t.TempDir(), "docker")
	script := fmt.Sprintf(`#!/bin/sh
printf "%%s " "$@" > %q
if [ "$1" = "start" ]; then
    exit 0
fi
trap 'exit 0' TERM
while :; do sleep 0.2; done
`, argsFile)
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	return fake
}

// writeFakeDockerBehavior writes a `docker` script that appends one argv
// line per invocation to argsFile. The `start` subcommand exits 0
// immediately (emulating `docker start` succeeding). The `wait` subcommand
// either exits with waitExitCode after waitExitAfter (emulating the
// container dying) or stays alive until SIGTERM (emulating a running
// container). The `run` subcommand stays alive until SIGTERM.
func writeFakeDockerBehavior(t *testing.T, argsFile string, waitExitAfter time.Duration, waitExitCode int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	fake := filepath.Join(t.TempDir(), "docker")
	var waitBranch string
	if waitExitAfter > 0 {
		// Fractional seconds are fine with GNU sleep; the value comes from
		// a test constant, not user input.
		waitBranch = fmt.Sprintf("sleep %v; exit %d\n", waitExitAfter.Seconds(), waitExitCode)
	} else {
		waitBranch = "trap 'exit 0' TERM\nwhile :; do sleep 0.2; done\nexit 0\n"
	}
	script := fmt.Sprintf(`#!/bin/sh
# echo joins argv with single spaces, one line per invocation.
echo "$@" >> %q
if [ "$1" = "start" ]; then
    exit 0
fi
if [ "$1" = "inspect" ]; then
    # No such container: the faked containers never really existed, so
    # the name-collision probe after a wait exit finds a freed name.
    echo "Error: No such object: $4" >&2
    exit 1
fi
if [ "$1" = "wait" ]; then
%s
fi
trap 'exit 0' TERM
while :; do sleep 0.2; done
`, argsFile, waitBranch)
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	return fake
}

// TestProcessCommand_AdoptContainer verifies that an armed adoption start
// runs `<binary> wait <ref>` instead of the model cmd, and that the
// substitution is one-shot: the start after a stop uses the real cmd.
func TestProcessCommand_AdoptContainer(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	fakeDocker := writeFakeDocker(t, argsFile)

	secondCmdMarker := filepath.Join(dir, "real-cmd-ran")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           fmt.Sprintf("sh -c 'touch %s; sleep 30'", secondCmdMarker),
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	})

	p.AdoptContainer(Adoption{Binary: fakeDocker, Ref: "container-1"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) }) //nolint: errcheck

	// The fake docker is a shell script, so give it a moment to write its
	// arguments file after cmd.Start() returned. The attach pre-starts the
	// container first (`start` overwrites the log with its argv), so poll
	// until the `wait` invocation is the last one recorded.
	var got []byte
	var err error
	wantArgs := "wait container-1"
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got, err = os.ReadFile(argsFile); err == nil && strings.TrimSpace(string(got)) == wantArgs {
			break
		}
		if time.Now().After(deadline) {
			if err != nil {
				t.Fatalf("fake docker never ran: %v", err)
			}
			t.Fatalf("fake docker argv log never reached %q: %q", wantArgs, strings.TrimSpace(string(got)))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if strings.TrimSpace(string(got)) != wantArgs {
		t.Errorf("tracked command args = %q, want %q", strings.TrimSpace(string(got)), wantArgs)
	}
	if _, err := os.Stat(secondCmdMarker); !os.IsNotExist(err) {
		t.Errorf("original cmd ran during adoption start")
	}

	// Stop and start again: the one-shot flag is spent, so the real cmd
	// must run this time.
	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitForState(t, p, StateStopped)

	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := p.EnsureReady(ctx2, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady (second start): %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) }) //nolint: errcheck

	// Poll for the marker: the real cmd is a shell script that needs a
	// moment after cmd.Start() to get to its touch.
	deadline = time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(secondCmdMarker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("real cmd did not run on the second start (marker missing)")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestProcessCommand_Detach verifies that Detach kills the tracked child
// without running CmdStop and without a graceful wait.
func TestProcessCommand_Detach(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the POSIX sleep command")
	}
	dir := t.TempDir()
	cmdStopMarker := filepath.Join(dir, "cmdstop-ran")

	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "sleep 60",
		CmdStop:       fmt.Sprintf("touch %s", cmdStopMarker),
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	if err := p.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}

	waitForState(t, p, StateStopped)
	if _, err := os.Stat(cmdStopMarker); !os.IsNotExist(err) {
		t.Errorf("CmdStop ran; Detach must skip it")
	}

	// Detach on a stopped process is a no-op that returns nil, so callers
	// can detach unconditionally.
	if err := p.Detach(); err != nil {
		t.Fatalf("Detach on stopped process: %v", err)
	}
}

// TestProcessCommand_AdoptedStopRunsCmdStop verifies that regular unload
// semantics are unchanged for an adopted process: Stop() runs the configured
// CmdStop (which stops the container), and the tracked `docker wait` child
// exits with it.
func TestProcessCommand_AdoptedStopRunsCmdStop(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	fakeDocker := writeFakeDocker(t, argsFile)

	cmdStopMarker := filepath.Join(dir, "cmdstop-ran")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		CmdStop:       fmt.Sprintf("touch %s", cmdStopMarker),
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	})

	p.AdoptContainer(Adoption{Binary: fakeDocker, Ref: "m1"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitForState(t, p, StateStopped)

	if _, err := os.Stat(cmdStopMarker); err != nil {
		t.Errorf("CmdStop did not run on a regular Stop of an adopted process: %v", err)
	}
	// Poll for the argv file: the fake docker is a shell script.
	var got []byte
	var err error
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got, err = os.ReadFile(argsFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake docker never ran: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if strings.TrimSpace(string(got)) != "wait m1" {
		t.Errorf("tracked command args = %q, want %q", strings.TrimSpace(string(got)), "wait m1")
	}
}

// TestProcessCommand_DetachInterruptsInFlightStart is the regression test
// for the reload stall: Detaching a process whose start is still in
// flight (state Starting) must not wait for the start to settle. A model
// load that keeps reporting progress extends the health-check deadline
// indefinitely, so waiting would block the old-server shutdown — and with
// it the whole reload — for as long as the load lasts.
func TestProcessCommand_DetachInterruptsInFlightStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses the POSIX sleep command")
	}
	dir := t.TempDir()
	cmdStopMarker := filepath.Join(dir, "cmdstop-ran")
	port := getFreePort(t)

	p := newProcessCommand(t, config.ModelConfig{
		// Long-lived child; the health check against the dead port never
		// passes, so the start stays in flight until its deadline.
		Cmd:           "sleep 300",
		CmdStop:       fmt.Sprintf("touch %s", cmdStopMarker),
		Proxy:         fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint: "/",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = p.EnsureReady(ctx, 60*time.Second) }()

	waitForState(t, p, StateStarting)
	// Let doStart get past its initial 250ms delay into the health-check
	// loop, i.e. into the inner select that parks the run loop.
	time.Sleep(600 * time.Millisecond)

	start := time.Now()
	if err := p.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Errorf("Detach took %v; it must not wait for the in-flight start to settle", elapsed)
	}

	waitForState(t, p, StateStopped)
	if _, err := os.Stat(cmdStopMarker); !os.IsNotExist(err) {
		t.Error("CmdStop ran; Detach must skip it")
	}
}

// TestProcessCommand_AdoptedHealthTimeoutSkipsCmdStop pins the attach-failure
// guardrail: when the attach to an adopted container times out its health
// check, only the local `docker wait` client dies. The container belongs to
// the previous server generation (or the user), so running CmdStop would
// destroy an in-flight load that llama-swap does not own.
func TestProcessCommand_AdoptedHealthTimeoutSkipsCmdStop(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	fakeDocker := writeFakeDockerBehavior(t, argsFile, 0, 0) // wait stays alive

	cmdStopMarker := filepath.Join(dir, "cmdstop-ran")
	port := getFreePort(t)

	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		CmdStop:       fmt.Sprintf("touch %s", cmdStopMarker),
		Proxy:         fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint: "/",
	})

	p.AdoptContainer(Adoption{Binary: fakeDocker, Ref: "m1"})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// 2s deadline against a dead port: no progress, so it is never
	// extended. The start must fail with a health-check timeout in about
	// 2.5s.
	err := p.EnsureReady(ctx, 2*time.Second)
	if err == nil {
		t.Fatalf("EnsureReady succeeded; want health check timeout")
	}
	if !strings.Contains(err.Error(), "health check timed out") {
		t.Fatalf("EnsureReady error = %v, want health check timeout", err)
	}

	waitForState(t, p, StateStopped)
	if _, err := os.Stat(cmdStopMarker); !os.IsNotExist(err) {
		t.Error("CmdStop ran on an adopted start failure; the container is not this start's to stop")
	}
}

// TestProcessCommand_AdoptFallbackAfterWaitExit verifies that a failed
// attach (the `docker wait` client exits immediately) consumes the one-shot
// adoption flag exactly like any start: the next start runs the real cmd.
func TestProcessCommand_AdoptFallbackAfterWaitExit(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	// `wait` exits 1 immediately (the container "died" before attach);
	// `run` stays alive until SIGTERM.
	fakeDocker := writeFakeDockerBehavior(t, argsFile, 200*time.Millisecond, 1)
	// The second start runs the model cmd verbatim (`docker run ...`), so
	// the fake docker must resolve from PATH.
	t.Setenv("PATH", filepath.Dir(fakeDocker)+string(os.PathListSeparator)+os.Getenv("PATH"))

	port := getFreePort(t)
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		Proxy:         fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint: "none",
	})

	p.AdoptContainer(Adoption{Binary: fakeDocker, Ref: "m1"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The adoption start reports ready (no health check configured) and the
	// dying `docker wait` client then drops the process back to Stopped.
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady (adoption start): %v", err)
	}
	waitForState(t, p, StateStopped)

	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := p.EnsureReady(ctx2, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady (second start): %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) }) //nolint: errcheck
	waitForState(t, p, StateReady)

	deadline := time.Now().Add(5 * time.Second)
	var lines []string
	for {
		got, err := os.ReadFile(argsFile)
		if err == nil {
			lines = strings.Split(strings.TrimSpace(string(got)), "\n")
			if len(lines) >= 4 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected four fake docker invocations, got %q", lines)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if lines[0] != "start m1" {
		t.Errorf("first invocation = %q, want \"start m1\" (the attach pre-starts the container)", lines[0])
	}
	if lines[1] != "wait m1" {
		t.Errorf("second invocation = %q, want \"wait m1\"", lines[1])
	}
	// The wait client exited on its own, so the run loop probes the
	// container's status for the dead-container name collision before the
	// fallback start. Here the faked container is "gone", so the probe
	// finds a freed name and the next normal start is clean.
	if lines[2] != "inspect --format {{.State.Status}} m1" {
		t.Errorf("third invocation = %q, want the name-collision status probe", lines[2])
	}
	if lines[3] != "run --name m1 -p 5800:8080 image" {
		t.Errorf("fourth invocation = %q, want the real docker run cmd", lines[3])
	}
}

// TestProcessCommand_AdoptedContainerDeath verifies that a container dying
// while attached is detected through the `docker wait` client exiting, the
// same way an upstream process death is detected for non-container models.
func TestProcessCommand_AdoptedContainerDeath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	// `wait` stays alive for about half a second, then exits 0 — the
	// container "died".
	fakeDocker := writeFakeDockerBehavior(t, argsFile, 500*time.Millisecond, 0)

	port := getFreePort(t)
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		Proxy:         fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint: "none",
	})

	p.AdoptContainer(Adoption{Binary: fakeDocker, Ref: "m1"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	if p.State() != StateReady {
		t.Fatalf("state after attach = %s, want Ready", p.State())
	}

	// The container dies shortly after the attach; the process must end up
	// Stopped rather than Ready forever.
	waitForState(t, p, StateStopped)
}

// TestProcessCommand_AdoptContainer_BindsToContainerID verifies that when
// the plan supplies a container ID, the attach binds to that ID instead of
// the --name reference: container IDs are never reused, so a different
// container that later reuses the name cannot be attached by mistake.
func TestProcessCommand_AdoptContainer_BindsToContainerID(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	fakeDocker := writeFakeDocker(t, argsFile)

	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	})

	p.AdoptContainer(Adoption{Binary: fakeDocker, Ref: "m1", ContainerID: "abc123"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) }) //nolint: errcheck

	// The fake docker is a shell script, so give it a moment to write its
	// arguments file after cmd.Start() returned. The attach pre-starts the
	// container first (`start` overwrites the log with its argv), so poll
	// until the `wait` invocation is the last one recorded.
	var got []byte
	var err error
	wantArgs := "wait abc123"
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got, err = os.ReadFile(argsFile); err == nil && strings.TrimSpace(string(got)) == wantArgs {
			break
		}
		if time.Now().After(deadline) {
			if err != nil {
				t.Fatalf("fake docker never ran: %v", err)
			}
			t.Fatalf("fake docker argv log never reached %q: %q", wantArgs, strings.TrimSpace(string(got)))
		}
		time.Sleep(20 * time.Millisecond)
	}
	// $@ excludes the script's own path, so this is exactly argv[1:].
	if strings.TrimSpace(string(got)) != wantArgs {
		t.Errorf("tracked command args = %q, want %q (attach must bind to the ID, not the name)", strings.TrimSpace(string(got)), wantArgs)
	}
}

// TestProcessCommand_AdoptPreStartsContainer verifies that the attach
// pre-starts the container before waiting on it, unconditionally:
// `<binary> start <target>` then `<binary> wait <target>`, in that order,
// binding both to the container ID. `docker start` is a no-op success on
// an already-running container and restarts one that was not running at
// plan time (e.g. "exited" after a host reboot).
func TestProcessCommand_AdoptPreStartsContainer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	fakeDocker := writeFakeDockerBehavior(t, argsFile, 0, 0) // wait stays alive

	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	})

	p.AdoptContainer(Adoption{Binary: fakeDocker, Ref: "m1", ContainerID: "abc123"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) }) //nolint: errcheck

	deadline := time.Now().Add(5 * time.Second)
	var lines []string
	for {
		got, err := os.ReadFile(argsFile)
		if err == nil {
			lines = strings.Split(strings.TrimSpace(string(got)), "\n")
			if len(lines) >= 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected start+wait invocations, got %v", lines)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if lines[0] != "start abc123" {
		t.Errorf("first invocation = %q, want \"start abc123\" (must start before attaching)", lines[0])
	}
	if lines[1] != "wait abc123" {
		t.Errorf("second invocation = %q, want \"wait abc123\"", lines[1])
	}
}

// TestProcessCommand_AdoptPreStartFailureFailsStart verifies that a failed
// `docker start` (e.g. the container was removed between plan and attach)
// fails the model start with a clear error and never runs the wait attach.
func TestProcessCommand_AdoptPreStartFailureFailsStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	fake := filepath.Join(t.TempDir(), "docker")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
if [ "$1" = "start" ]; then
    echo "Error: No such object: abc123" >&2
    exit 1
fi
trap 'exit 0' TERM
while :; do sleep 0.2; done
`, argsFile)
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}

	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	})

	p.AdoptContainer(Adoption{Binary: fake, Ref: "m1", ContainerID: "abc123"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := p.EnsureReady(ctx, testStartTimeout)
	if err == nil {
		t.Fatalf("EnsureReady succeeded; want a failure from the failed docker start")
	}
	if !strings.Contains(err.Error(), "failed to start container") {
		t.Fatalf("EnsureReady error = %v, want \"failed to start container\"", err)
	}
	waitForState(t, p, StateStopped)

	got, readErr := os.ReadFile(argsFile)
	if readErr != nil {
		t.Fatalf("read argv log: %v", readErr)
	}
	if strings.TrimSpace(string(got)) != "start abc123" {
		t.Errorf("argv log = %q, want only \"start abc123\" (wait must not run after a failed start)", strings.TrimSpace(string(got)))
	}
}

// TestProcessCommand_AdoptContainerDiedBeforeAttach covers the
// plan→attach window: the container was running at plan time but exited
// before the attach and still exists. The
// attach pre-starts the container (re-running its entrypoint — the same
// fresh model load a cold start would do) and then waits on it, so the
// model loads instead of getting stuck behind the dead container's name
// until someone manually runs `docker start`.
func TestProcessCommand_AdoptContainerDiedBeforeAttach(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	// `start` succeeds (emulates `docker start` restarting an exited
	// container); `wait` stays alive (the container is serving again).
	fakeDocker := writeFakeDockerBehavior(t, argsFile, 0, 0)

	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	})

	// The container was running at plan time.
	p.AdoptContainer(Adoption{Binary: fakeDocker, Ref: "m1", ContainerID: "abc123"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) }) //nolint: errcheck

	deadline := time.Now().Add(5 * time.Second)
	var lines []string
	for {
		got, err := os.ReadFile(argsFile)
		if err == nil {
			lines = strings.Split(strings.TrimSpace(string(got)), "\n")
			if len(lines) >= 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected start+wait invocations, got %v", lines)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if lines[0] != "start abc123" {
		t.Errorf("first invocation = %q, want \"start abc123\" (the attach pre-starts the container even when it was running at plan time)", lines[0])
	}
	if lines[1] != "wait abc123" {
		t.Errorf("second invocation = %q, want \"wait abc123\"", lines[1])
	}
}

// TestProcessCommand_AdoptContainerGoneBeforeAttach covers the other side
// of the plan→attach window: the container was running at plan time but
// was removed before the attach. The pre-start fails and the adoption
// start fails with a clear error; the one-shot is consumed, so the next
// start runs the model's normal cmd and the model loads instead of
// staying stuck behind the dead container's name.
func TestProcessCommand_AdoptContainerGoneBeforeAttach(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	fake := filepath.Join(t.TempDir(), "docker")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
if [ "$1" = "start" ]; then
    echo "Error: No such container: abc123" >&2
    exit 1
fi
trap 'exit 0' TERM
while :; do sleep 0.2; done
`, argsFile)
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	// The second start runs the model cmd verbatim (`docker run ...`), so
	// the fake docker must resolve from PATH. A `run` invocation stays
	// alive until SIGTERM, like a serving model container.
	t.Setenv("PATH", filepath.Dir(fake)+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	})

	// The container was running at plan time.
	p.AdoptContainer(Adoption{Binary: fake, Ref: "m1", ContainerID: "abc123"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := p.EnsureReady(ctx, testStartTimeout)
	if err == nil {
		t.Fatalf("EnsureReady (adoption start) succeeded; want a failure from the failed pre-start")
	}
	if !strings.Contains(err.Error(), "failed to start container") {
		t.Fatalf("EnsureReady error = %v, want \"failed to start container\"", err)
	}
	waitForState(t, p, StateStopped)

	// Recovery: the one-shot attach is spent, so this start must run the
	// model's normal cmd instead of attaching to the dead container.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := p.EnsureReady(ctx2, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady (normal start): %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) }) //nolint: errcheck
	waitForState(t, p, StateReady)

	deadline := time.Now().Add(5 * time.Second)
	var lines []string
	for {
		got, rerr := os.ReadFile(argsFile)
		if rerr == nil {
			lines = strings.Split(strings.TrimSpace(string(got)), "\n")
			if len(lines) >= 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected the failed pre-start and the normal run, got %q", lines)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if lines[0] != "start abc123" {
		t.Errorf("first invocation = %q, want \"start abc123\"", lines[0])
	}
	if lines[1] != "run --name m1 -p 5800:8080 image" {
		t.Errorf("second invocation = %q, want the model's normal docker run cmd (the recovery)", lines[1])
	}
}

// captureWriter is an io.Writer that keeps everything written to it,
// guarded so the process's concurrent log writes cannot race. It lets a
// test build a ProcessCommand with a capturing logger instead of
// io.Discard.
type captureWriter struct {
	mu  sync.Mutex
	buf *bytes.Buffer
}

func (c *captureWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *captureWriter) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// TestProcessCommand_AttachExitLogsNameCollision covers the dead-container
// name collision: the adopted container dies after the attach is
// established, so the `docker wait` client exits on its own and the model
// goes to StateStopped. The dead container still owns its name, so the
// next normal start would fail with "container name already in use": the
// run loop must probe the container's status (`<binary> inspect --format
// {{.State.Status}} <ref>`) and log an actionable warning naming the
// exact `<binary> rm <ref>` recovery command.
//
// Both halves are asserted here: the fake docker's argv log shows the
// inspect call after the wait exit, and the captured proxy log shows the
// warn line itself.
func TestProcessCommand_AttachExitLogsNameCollision(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "docker.args")
	fake := filepath.Join(t.TempDir(), "docker")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
if [ "$1" = "start" ]; then
    exit 0
fi
if [ "$1" = "wait" ]; then
    # The container "dies" shortly after the attach is established: the
    # wait client exits on its own.
    sleep 0.4
    exit 0
fi
if [ "$1" = "inspect" ] && [ "$4" = "m1" ]; then
    # The container still exists but is no longer running.
    echo "exited"
    exit 0
fi
exit 1
`, argsFile)
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}

	// The collision warning goes to the proxy logger, so build the process
	// with a capturing logger instead of io.Discard to assert on it.
	capture := &captureWriter{buf: &bytes.Buffer{}}
	logger := logmon.NewWriter(capture)
	p, err := New(context.Background(), t.Name(), config.ModelConfig{
		Cmd:           "docker run --name m1 -p 5800:8080 image",
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	}, logger, logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })

	p.AdoptContainer(Adoption{Binary: fake, Ref: "m1"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	// The container dies shortly after the attach; the wait client exits
	// on its own and the process must end up Stopped.
	waitForState(t, p, StateStopped)

	// The collision probe must have run against the fake docker with the
	// status format, after the wait exit.
	deadline := time.Now().Add(5 * time.Second)
	var got string
	for {
		b, readErr := os.ReadFile(argsFile)
		if readErr == nil {
			got = string(b)
			if strings.Contains(got, "inspect --format {{.State.Status}} m1") {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake docker never received the status probe after the wait exit; argv log = %q", got)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// And the warning must fire (not just the probe): it names the
	// collision and the exact recovery command.
	deadline = time.Now().Add(5 * time.Second)
	for {
		out := capture.String()
		if strings.Contains(out, "container name already in use") && strings.Contains(out, ` rm "m1"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("name-collision warning never logged; log = %q", out)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(capture.String(), "[WARN]") {
		t.Errorf("collision message was not logged at warn level; log = %q", capture.String())
	}
}

// TestProcessCommand_DetachDoesNotSignalContainer pins the signal a detach
// uses. `docker run` defaults to --sig-proxy=true: it catches every signal it
// can and forwards it to the container's main process, so a graceful SIGTERM
// aimed at the client stops the container the detach exists to leave running.
// SIGKILL cannot be caught, so it cannot be proxied. A fake client that treats
// "I caught SIGTERM" as "the container stopped" is what real docker does.
func TestProcessCommand_DetachDoesNotSignalContainer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signal trapping through a shell script is POSIX-only")
	}
	dir := t.TempDir()
	stopped := filepath.Join(dir, "container-stopped")
	trapped := filepath.Join(dir, "trap-installed")

	// The client records a forwarded SIGTERM as the container stopping, then
	// exits, exactly like docker's signal proxy followed by the container's
	// default SIGTERM handler. It touches `trapped` only once the handler is
	// installed, so the detach cannot race ahead of it and kill the shell
	// with the default action.
	fake := filepath.Join(dir, "docker")
	script := fmt.Sprintf(`#!/bin/sh
trap 'touch %q; exit 0' TERM
touch %q
while :; do sleep 0.1; done
`, stopped, trapped)
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}

	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           fmt.Sprintf("%s run --name m1 img", fake),
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	})
	runAsync(t, p)
	waitForFile(t, trapped)

	if err := p.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	if state := p.State(); state != StateStopped {
		t.Errorf("state after detach = %v, want Stopped", state)
	}

	// Detach returns only once the client is reaped, so a forwarded signal
	// would already have landed; keep watching briefly for a late one.
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stopped); err == nil {
			t.Fatalf("detach signalled the client gracefully and docker would forward it to the container")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// waitForFile blocks until path exists, failing the test after 10s.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
