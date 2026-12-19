// Package dockerutil parses `docker run` / `podman run` command lines and
// compares them against running containers, so llama-swap can decide whether
// to attach to an existing container instead of starting a new one.
package dockerutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/cmdutil"
)

// RunSpec is the container-relevant part of a `docker run` (or `podman run`)
// command line. Fields that were never present in the command stay at their
// zero values; HasEntrypoint distinguishes "explicitly set" from "absent"
// for the entrypoint.
type RunSpec struct {
	Binary        string // "docker" or "podman"
	Name          string // --name
	CIDFile       string // --cidfile
	Image         string // image argument
	Entrypoint    []string
	HasEntrypoint bool     // --entrypoint was explicitly present
	Cmd           []string // trailing command arguments after the image
	Env           []string // "K=V" pairs from -e/--env
	Ports         []string // raw -p/--publish values
	Volumes       []string // raw -v/--volume values
}

// PortBinding is one host-side endpoint of a container port mapping, as
// reported by docker inspect (HostConfig.PortBindings).
type PortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// Container is the subset of `docker inspect` output that adoption compares
// against a RunSpec. Field names follow the inspect JSON (dotted tags).
type Container struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"` // with leading "/"
	Config struct {
		Image      string   `json:"Image"`
		Env        []string `json:"Env"`
		Entrypoint []string `json:"Entrypoint"`
		Cmd        []string `json:"Cmd"`
	} `json:"Config"`
	State struct {
		Status string `json:"Status"`
		Pid    int    `json:"Pid"`
	} `json:"State"`
	HostConfig struct {
		PortBindings map[string][]PortBinding `json:"PortBindings"`
		Binds        []string                 `json:"Binds"`
	} `json:"HostConfig"`
}

// ParseRun parses cmd as a `docker run ...` or `podman run ...` command line
// and returns the container-relevant parts of it. It returns an error when
// cmd is not such a command (wrong binary, wrong subcommand, or no image).
func ParseRun(cmd string) (*RunSpec, error) {
	args, err := cmdutil.SplitCommand(cmd)
	if err != nil {
		return nil, err
	}
	if len(args) < 2 {
		return nil, fmt.Errorf("not a docker or podman run command: %q", cmd)
	}
	// Keep the binary as written (it may be path-qualified, e.g.
	// /usr/local/bin/docker) so the attach can exec exactly what the
	// model cmd would have used; validate on the base name.
	binary := args[0]
	if filepath.Base(binary) != "docker" && filepath.Base(binary) != "podman" {
		return nil, fmt.Errorf("%q is not a docker or podman command", binary)
	}
	if args[1] != "run" {
		return nil, fmt.Errorf("%q is not a docker or podman run command", args[1])
	}

	spec := &RunSpec{Binary: binary}
	cmdStarted := false
	for i := 2; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			// Everything after -- is the command, even when the image was
			// already captured; discard anything collected as command args.
			spec.Cmd = nil
			cmdStarted = true
			continue
		}
		if cmdStarted {
			spec.Cmd = append(spec.Cmd, arg)
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			// First non-option argument is the image; the rest is the
			// command the container runs.
			spec.Image = arg
			cmdStarted = true
			continue
		}

		opt, value, hasValue := strings.Cut(arg, "=")

		// Docker also accepts value-taking short flags in concatenated
		// form (-eFOO=bar, -p8080:80, -v/src:/dst) in addition to the
		// spaced and --opt=value forms. Map the flags that feed the spec
		// onto the two-character form the switch below handles; the
		// value stays inline, so no following argument is consumed.
		if len(opt) > 2 && opt[0] == '-' && opt[1] != '-' {
			var short string
			switch opt[1] {
			case 'e':
				short = "-e"
			case 'p':
				short = "-p"
			case 'v':
				short = "-v"
			}
			if short != "" {
				if hasValue {
					value = opt[2:] + "=" + value
				} else {
					value = opt[2:]
				}
				hasValue = true
				opt = short
			}
		}

		next := func(option string) (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("option %s requires a value", option)
			}
			i++
			return args[i], nil
		}
		switch opt {
		case "--name":
			if hasValue {
				spec.Name = value
			} else if v, err := next("--name"); err == nil {
				spec.Name = v
			} else {
				return nil, err
			}
		case "--cidfile":
			if hasValue {
				spec.CIDFile = value
			} else if v, err := next("--cidfile"); err == nil {
				spec.CIDFile = v
			} else {
				return nil, err
			}
		case "--entrypoint":
			spec.HasEntrypoint = true
			if hasValue {
				spec.Entrypoint = []string{value}
			} else if v, err := next("--entrypoint"); err == nil {
				spec.Entrypoint = []string{v}
			} else {
				return nil, err
			}
		case "-e", "--env":
			if hasValue {
				spec.Env = append(spec.Env, value)
			} else if v, err := next(opt); err == nil {
				spec.Env = append(spec.Env, v)
			} else {
				return nil, err
			}
		case "-p", "--publish":
			if hasValue {
				spec.Ports = append(spec.Ports, value)
			} else if v, err := next(opt); err == nil {
				spec.Ports = append(spec.Ports, v)
			} else {
				return nil, err
			}
		case "-v", "--volume":
			if hasValue {
				spec.Volumes = append(spec.Volumes, value)
			} else if v, err := next(opt); err == nil {
				spec.Volumes = append(spec.Volumes, v)
			} else {
				return nil, err
			}
		default:
			// An option this parser does not know. Only the CLI's own flag table
			// knows whether it takes a value, and we cannot see it, so anything
			// in neither table is assumed to. The asymmetry is deliberate: a
			// value that is not consumed gets read as the image, which silently
			// drops --name and every option after it, while a token consumed for
			// a boolean costs the image and fails the parse loudly.
			switch {
			case hasValue:
			case runOptionTakesValue(opt):
				if i+1 < len(args) {
					i++
				}
			case !runOptionIsBoolean(opt) && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-"):
				i++
			}
		}
	}

	if spec.Image == "" {
		return nil, fmt.Errorf("docker or podman run command has no image: %q", cmd)
	}
	return spec, nil
}

// ContainerRef returns the name or ID used to locate the container this spec
// starts: the --name value when set, otherwise the contents of --cidfile
// (docker writes the container ID there at creation).
func (s *RunSpec) ContainerRef() (string, error) {
	if s.Name != "" {
		return s.Name, nil
	}
	if s.CIDFile != "" {
		b, err := os.ReadFile(s.CIDFile)
		if err != nil {
			return "", fmt.Errorf("reading cidfile %q: %w", s.CIDFile, err)
		}
		if ref := strings.TrimSpace(string(b)); ref != "" {
			return ref, nil
		}
		return "", fmt.Errorf("cidfile %q is empty", s.CIDFile)
	}
	return "", fmt.Errorf("command has no --name or --cidfile")
}

// Inspect fetches the state of the named container by running
// `<binary> inspect <ref>`. It fails when the container does not exist, the
// binary is missing, or the daemon is unreachable.
//
// No --format is passed on purpose: the default output is a JSON array in
// docker and podman alike, whereas `--format json` is a template alias docker
// only added in CLI 23.0. Older docker renders that option as the literal
// word "json", which would fail to parse and read as "container not found".
func Inspect(ctx context.Context, binary, ref string) (*Container, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binary, "inspect", ref)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("%s inspect %q: %s", binary, ref, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("%s inspect %q: %w", binary, ref, err)
	}

	var containers []Container
	if err := json.Unmarshal(out, &containers); err != nil {
		return nil, fmt.Errorf("parsing %s inspect output: %w", binary, err)
	}
	if len(containers) == 0 {
		return nil, fmt.Errorf("%s inspect %q returned no containers", binary, ref)
	}
	return &containers[0], nil
}

// Matches reports whether every item the spec explicitly sets is reflected in
// container: image, -e env, -p port bindings, -v volumes, and (only when
// present in the spec) entrypoint and command arguments. It returns false
// together with the first failing check when they disagree. It does not
// check container.State.Status; callers decide eligibility separately.
func (s *RunSpec) Matches(c *Container) (bool, string) {
	if c.Config.Image != s.Image {
		return false, fmt.Sprintf("image %q does not match container image %q", s.Image, c.Config.Image)
	}
	// Compare by key only: the spec's env values may be secrets (e.g.
	// API tokens), and the decline reason goes into logs (and the plan's
	// Declined map, which tests assert on).
	// Matching on the key is also what docker guarantees when a value
	// was rewritten at run time.
	for _, e := range s.Env {
		key := e
		if k, _, ok := strings.Cut(e, "="); ok {
			key = k
		}
		found := false
		for _, ce := range c.Config.Env {
			if ck, _, ok := strings.Cut(ce, "="); ok && ck == key {
				found = true
				break
			}
			if ce == key {
				found = true
				break
			}
		}
		if !found {
			return false, fmt.Sprintf("env %q not set in container", key)
		}
	}
	for _, p := range s.Ports {
		if !portBindingMatches(p, c.HostConfig.PortBindings) {
			return false, fmt.Sprintf("port binding %q not present in container", p)
		}
	}
	for _, v := range s.Volumes {
		if !slices.Contains(c.HostConfig.Binds, v) {
			return false, fmt.Sprintf("volume %q not present in container", v)
		}
	}
	if s.HasEntrypoint && !slices.Equal(s.Entrypoint, c.Config.Entrypoint) {
		return false, fmt.Sprintf("entrypoint %v does not match container entrypoint %v", s.Entrypoint, c.Config.Entrypoint)
	}
	if len(s.Cmd) > 0 && !slices.Equal(s.Cmd, c.Config.Cmd) {
		return false, fmt.Sprintf("command args %v do not match container command %v", s.Cmd, c.Config.Cmd)
	}
	return true, ""
}

// portBindingMatches reports whether the raw -p value spec (forms:
// [ip:]hostPort:containerPort[/proto], containerPort[/proto], or
// ip::containerPort) is satisfied by one of the container's port bindings.
// When the spec names a host port it must equal the bound host port; the
// host IP is never compared (docker assigns it). A spec without a proto
// defaults to tcp, which is also how docker records the binding.
func portBindingMatches(spec string, bindings map[string][]PortBinding) bool {
	containerPort, hostPort, proto := parsePublish(spec)
	if proto == "" {
		proto = "tcp"
	}
	for _, binding := range bindings[containerPort+"/"+proto] {
		if hostPort == "" || binding.HostPort == hostPort {
			return true
		}
	}
	return false
}

// parsePublish splits a raw -p/--publish value into container port, host
// port (empty when unspecified) and protocol (empty when unspecified).
func parsePublish(spec string) (containerPort, hostPort, proto string) {
	body := spec
	if i := strings.LastIndex(body, "/"); i > 0 {
		proto = body[i+1:]
		body = body[:i]
	}
	parts := strings.Split(body, ":")
	switch len(parts) {
	case 1:
		containerPort = parts[0]
	case 2:
		hostPort, containerPort = parts[0], parts[1]
	case 3:
		// ip:hostPort:containerPort
		hostPort, containerPort = parts[1], parts[2]
	}
	return containerPort, hostPort, proto
}

// runOptionIsBoolean reports whether a `docker run` option is documented as
// taking no value. Options in neither table are assumed to take one, so this
// list only needs the booleans whose spelling both CLIs already settled.
func runOptionIsBoolean(opt string) bool {
	switch opt {
	case "-d", "--detach",
		"--disable-content-trust",
		"-i", "--interactive",
		"--init", "--no-cgroups", "--no-healthcheck", "--no-hostname",
		"--oom-kill-disable", "--privileged",
		"-P", "--publish-all",
		"-q", "--quiet",
		"--read-only", "--rm", "--replace", "--rootfs",
		"--sig-proxy", "--tls-verify",
		"-t", "--tty", "--use-api-socket":
		return true
	}
	// Combined short booleans (-it, -dt) are as valid as their singles.
	if len(opt) > 2 && opt[0] == '-' && opt[1] != '-' {
		for _, c := range opt[1:] {
			if !strings.ContainsRune("ditPq", c) {
				return false
			}
		}
		return true
	}
	return false
}

// runOptionTakesValue reports whether a `docker run` option consumes the
// following argument as its value (in the two-argument form).
func runOptionTakesValue(opt string) bool {
	switch opt {
	case "-a", "--attach",
		"--add-host",
		"--annotation",
		"--blkio-weight",
		"--blkio-weight-device",
		"--cap-add", "--cap-drop",
		"--cgroup-parent", "--cgroupns", "--cidfile",
		"--conmon-pidfile",
		"--cpu-period", "--cpu-quota", "--cpu-rt-period", "--cpu-rt-runtime", "--cpu-shares", "-c", "--cpus", "--cpuset-cpus", "--cpuset-mems",
		"--detach-keys",
		"--device", "--device-cgroup-rule", "--device-read-bps", "--device-read-iops", "--device-write-bps", "--device-write-iops",
		"--dns", "--dns-option", "--dns-search",
		"--domainname",
		"--entrypoint",
		"-e", "--env", "--env-file",
		"--expose",
		"--gpus",
		"--group-add",
		"--hosts-dir",
		"-h", "--hostname",
		"--health-cmd", "--health-interval", "--health-retries", "--health-start-interval", "--health-start-period", "--health-timeout",
		"--ip", "--ip6", "--ipc",
		"--isolation",
		"--kernel-memory",
		"-l", "--label", "--label-file",
		"--link", "--link-local-ip", "--log-driver", "--log-opt",
		"--mac-address",
		"-m", "--memory", "--memory-reservation", "--memory-swap", "--memory-swappiness",
		"--mount",
		"--name",
		"--net", "--network", "--network-alias",
		"--oom-score-adj",
		"--pid",
		"--pids-limit",
		"--platform",
		"--pod", "--pod-id-file",
		"-p", "--publish",
		"--pull",
		"--requires",
		"--restart",
		"--runtime",
		"--security-opt", "--shm-size", "--stop-signal", "--stop-timeout", "--storage-opt", "--sysctl",
		"--tmpfs", "--umask",
		"--ulimit", "-u", "--user", "--userns", "--userns-qa-map", "--uts",
		"-v", "--volume", "--volume-driver", "--volumes-from",
		"-w", "--workdir":
		return true
	default:
		return false
	}
}
