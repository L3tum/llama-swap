package dockerutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestDockerUtil_ParseRun_DockerRun(t *testing.T) {
	spec, err := ParseRun(`docker run --name llama-model --rm -e CUDA_VISIBLE_DEVICES=0 -p 5800:8080 -v /models:/models --gpus all image --model /m.gguf --ctx-size 4096`)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if spec.Binary != "docker" {
		t.Errorf("Binary = %q, want docker", spec.Binary)
	}
	if spec.Name != "llama-model" {
		t.Errorf("Name = %q, want llama-model", spec.Name)
	}
	if spec.Image != "image" {
		t.Errorf("Image = %q, want image", spec.Image)
	}
	if len(spec.Env) != 1 || spec.Env[0] != "CUDA_VISIBLE_DEVICES=0" {
		t.Errorf("Env = %v", spec.Env)
	}
	if len(spec.Ports) != 1 || spec.Ports[0] != "5800:8080" {
		t.Errorf("Ports = %v", spec.Ports)
	}
	if len(spec.Volumes) != 1 || spec.Volumes[0] != "/models:/models" {
		t.Errorf("Volumes = %v", spec.Volumes)
	}
	if spec.Cmd != nil {
		// Cmd is compared with slices.Equal in Matches; nil vs empty matters
		// only for the "spec has command args" gate, so assert equality.
		want := []string{"--model", "/m.gguf", "--ctx-size", "4096"}
		if !slices.Equal(spec.Cmd, want) {
			t.Errorf("Cmd = %v, want %v", spec.Cmd, want)
		}
	}
	if spec.HasEntrypoint {
		t.Errorf("HasEntrypoint = true, want false")
	}
}

func TestDockerUtil_ParseRun_Podman(t *testing.T) {
	spec, err := ParseRun(`podman run --cidfile /tmp/model.cid --rm image`)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if spec.Binary != "podman" {
		t.Errorf("Binary = %q, want podman", spec.Binary)
	}
	if spec.CIDFile != "/tmp/model.cid" {
		t.Errorf("CIDFile = %q", spec.CIDFile)
	}
	if spec.Image != "image" {
		t.Errorf("Image = %q", spec.Image)
	}
}

func TestDockerUtil_ParseRun_EqualsForm(t *testing.T) {
	spec, err := ParseRun(`docker run --name=m1 --env=K=V --publish=9000:8080 img`)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if spec.Name != "m1" || spec.Env[0] != "K=V" || spec.Ports[0] != "9000:8080" || spec.Image != "img" {
		t.Errorf("got name=%q env=%v ports=%v image=%q", spec.Name, spec.Env, spec.Ports, spec.Image)
	}
}

func TestDockerUtil_ParseRun_ConcatenatedShortFlags(t *testing.T) {
	// Docker also accepts value-taking short flags glued to their value
	// (-eFOO=bar, -p8080:80, -v/src:/dst); the spec must record them, or
	// Matches would be looser than the command actually specifies.
	spec, err := ParseRun(`docker run --name m1 -eCUDA_VISIBLE_DEVICES=0 -eHOST -p5800:8080 -v/models:/models img`)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if spec.Name != "m1" || spec.Image != "img" {
		t.Errorf("got name=%q image=%q", spec.Name, spec.Image)
	}
	if len(spec.Env) != 2 || spec.Env[0] != "CUDA_VISIBLE_DEVICES=0" || spec.Env[1] != "HOST" {
		t.Errorf("Env = %v, want [CUDA_VISIBLE_DEVICES=0 HOST]", spec.Env)
	}
	if len(spec.Ports) != 1 || spec.Ports[0] != "5800:8080" {
		t.Errorf("Ports = %v, want [5800:8080]", spec.Ports)
	}
	if len(spec.Volumes) != 1 || spec.Volumes[0] != "/models:/models" {
		t.Errorf("Volumes = %v, want [/models:/models]", spec.Volumes)
	}
}

func TestDockerUtil_ParseRun_ConcatenatedPortConstrainsMatches(t *testing.T) {
	// Regression: before concatenated short flags were parsed, a cmd
	// written as -p5800:8080 produced a spec with no Ports at all, so a
	// container without the binding still "matched".
	spec, err := ParseRun(`docker run --name m1 -p5800:8080 img:latest`)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}

	withoutBinding := &Container{}
	withoutBinding.Config.Image = "img:latest"
	if ok, _ := spec.Matches(withoutBinding); ok {
		t.Errorf("Matches = true for container without the spec's port binding, want false")
	}

	withBinding := &Container{}
	withBinding.Config.Image = "img:latest"
	withBinding.HostConfig.PortBindings = map[string][]PortBinding{
		"8080/tcp": {{HostPort: "5800"}},
	}
	if ok, reason := spec.Matches(withBinding); !ok {
		t.Errorf("Matches = false: %s", reason)
	}
}

func TestDockerUtil_ParseRun_EntrypointAndCommand(t *testing.T) {
	spec, err := ParseRun(`docker run --entrypoint /bin/sh img -c echo`)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if !spec.HasEntrypoint || !slices.Equal(spec.Entrypoint, []string{"/bin/sh"}) {
		t.Errorf("entrypoint = %v (has=%v), want [/bin/sh] (has=true)", spec.Entrypoint, spec.HasEntrypoint)
	}
	if !slices.Equal(spec.Cmd, []string{"-c", "echo"}) {
		t.Errorf("Cmd = %v, want [-c echo]", spec.Cmd)
	}
}

func TestDockerUtil_ParseRun_DoubleDash(t *testing.T) {
	spec, err := ParseRun(`docker run --name m1 img -- --weird flag`)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if spec.Image != "img" {
		t.Errorf("Image = %q, want img", spec.Image)
	}
	if !slices.Equal(spec.Cmd, []string{"--weird", "flag"}) {
		t.Errorf("Cmd = %v, want [--weird flag]", spec.Cmd)
	}
}

func TestDockerUtil_ParseRun_MultilineWithComments(t *testing.T) {
	cmd := "docker run --name m1\n# start the model\n--rm image --model /m.gguf"
	spec, err := ParseRun(cmd)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if spec.Name != "m1" || spec.Image != "image" {
		t.Errorf("got name=%q image=%q", spec.Name, spec.Image)
	}
	if !slices.Equal(spec.Cmd, []string{"--model", "/m.gguf"}) {
		t.Errorf("Cmd = %v", spec.Cmd)
	}
}

// TestDockerUtil_ParseRun_ValueTakingAliases covers options that consume the
// following argument but are easy to miss: --net is a hidden docker alias of
// --network, and --cgroupns/--detach-keys/--pod are documented value flags.
// Reading their value as the image is not a cosmetic miss — everything after
// the mistaken image counts as the container's command, so --name disappears
// and adoption fails with "requires cmd to set --name or --cidfile".
func TestDockerUtil_ParseRun_ValueTakingAliases(t *testing.T) {
	cases := []struct {
		cmd     string
		wantCmd []string
	}{
		{`docker run --rm --net host --name m1 -p 5800:8080 img --model /m.gguf`, []string{"--model", "/m.gguf"}},
		{`docker run --rm --cgroupns host --name m1 img`, nil},
		{`docker run --detach-keys ctrl-z --name m1 img`, nil},
		{`docker run --pod mypod --name m1 img`, nil},
		{`docker run --oom-score-adj -500 --name m1 img`, nil},
		{`podman run --pod-id-file /tmp/pod.id --name m1 img`, nil},
		{`docker run --name m1 --network host img`, nil},
		{`docker run --rm -it --privileged --name m1 img`, nil},
		{`docker run --init --rm --sig-proxy=false --name=m1 img`, nil},
		{`docker run --env SOME=1 --label a=b --user 1000:1000 --name m1 img --model /m.gguf`, []string{"--model", "/m.gguf"}},
	}
	for _, tc := range cases {
		spec, err := ParseRun(tc.cmd)
		if err != nil {
			t.Errorf("ParseRun(%q): %v", tc.cmd, err)
			continue
		}
		if spec.Name != "m1" {
			t.Errorf("ParseRun(%q): Name = %q, want m1", tc.cmd, spec.Name)
		}
		if spec.Image != "img" {
			t.Errorf("ParseRun(%q): Image = %q, want img", tc.cmd, spec.Image)
		}
		if !slices.Equal(spec.Cmd, tc.wantCmd) {
			t.Errorf("ParseRun(%q): Cmd = %v, want %v", tc.cmd, spec.Cmd, tc.wantCmd)
		}
	}
}

// TestDockerUtil_ParseRun_NetHostKeepsPorts checks the common host-networking
// shape: the option value must not become the image, and the port mapping must
// still reach the spec.
func TestDockerUtil_ParseRun_NetHostKeepsPorts(t *testing.T) {
	spec, err := ParseRun(`docker run --rm --net host --name m1 -p 8080:8080 -e K=V img --host 0.0.0.0`)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if spec.Image != "img" {
		t.Errorf("Image = %q, want img", spec.Image)
	}
	if len(spec.Ports) != 1 || spec.Ports[0] != "8080:8080" {
		t.Errorf("Ports = %v", spec.Ports)
	}
	if len(spec.Env) != 1 || spec.Env[0] != "K=V" {
		t.Errorf("Env = %v", spec.Env)
	}
	if !slices.Equal(spec.Cmd, []string{"--host", "0.0.0.0"}) {
		t.Errorf("Cmd = %v", spec.Cmd)
	}
}

// TestDockerUtil_ParseRun_UnknownBooleanBeforeImage documents the trade-off
// the parser makes: an option in neither table is assumed to take a value, so
// an unknown *boolean* glued to the image loses the image. That fails the
// parse loudly, which is the cheaper failure mode compared with silently
// parsing an option value as the image.
func TestDockerUtil_ParseRun_UnknownBooleanBeforeImage(t *testing.T) {
	if _, err := ParseRun(`docker run --some-future-flag img`); err == nil {
		t.Fatalf("ParseRun succeeded, want the loud 'has no image' error")
	}
	// The same unknown option followed by another option still resolves.
	spec, err := ParseRun(`docker run --some-future-flag --name m1 img`)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if spec.Name != "m1" || spec.Image != "img" {
		t.Errorf("got name=%q image=%q", spec.Name, spec.Image)
	}
}

func TestDockerUtil_ParseRun_Rejects(t *testing.T) {
	for _, cmd := range []string{
		`llama-server --port 8080`, // not docker/podman
		`docker ps`,                // not run
		`docker container run img`, // not run directly
		`docker run`,               // no image
		`docker run --name`,        // option without value
		``,                         // empty
	} {
		if _, err := ParseRun(cmd); err == nil {
			t.Errorf("ParseRun(%q) succeeded, want error", cmd)
		}
	}
}

func TestDockerUtil_ContainerRef(t *testing.T) {
	dir := t.TempDir()
	cidPath := filepath.Join(dir, "container.id")
	if err := os.WriteFile(cidPath, []byte("abc123\n"), 0o644); err != nil {
		t.Fatalf("write cidfile: %v", err)
	}

	t.Run("name wins over cidfile", func(t *testing.T) {
		spec := &RunSpec{Name: "llama-model", CIDFile: cidPath}
		ref, err := spec.ContainerRef()
		if err != nil {
			t.Fatalf("ContainerRef: %v", err)
		}
		if ref != "llama-model" {
			t.Errorf("ref = %q, want llama-model", ref)
		}
	})

	t.Run("cidfile contents", func(t *testing.T) {
		spec := &RunSpec{CIDFile: cidPath}
		ref, err := spec.ContainerRef()
		if err != nil {
			t.Fatalf("ContainerRef: %v", err)
		}
		if ref != "abc123" {
			t.Errorf("ref = %q, want abc123", ref)
		}
	})

	t.Run("missing cidfile is an error", func(t *testing.T) {
		spec := &RunSpec{CIDFile: filepath.Join(dir, "nope.id")}
		if _, err := spec.ContainerRef(); err == nil {
			t.Errorf("ContainerRef succeeded, want error")
		}
	})

	t.Run("neither name nor cidfile", func(t *testing.T) {
		spec := &RunSpec{Image: "img"}
		if _, err := spec.ContainerRef(); err == nil {
			t.Errorf("ContainerRef succeeded, want error")
		}
	})
}

func TestDockerUtil_ParseRun_PathQualifiedBinary(t *testing.T) {
	// A path-qualified runtime keeps its path in RunSpec.Binary so the
	// attach execs exactly what the model cmd would have used.
	spec, err := ParseRun("/usr/local/bin/docker run --name m1 -p 5800:8080 img:latest")
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if spec.Binary != "/usr/local/bin/docker" {
		t.Errorf("spec.Binary = %q, want /usr/local/bin/docker", spec.Binary)
	}

	// A path-qualified non-docker binary is still rejected.
	if _, err := ParseRun("/usr/local/bin/nerdctl run --name m1 image"); err == nil {
		t.Error("ParseRun accepted a path-qualified non-docker binary, want error")
	}
}

func TestDockerUtil_Matches(t *testing.T) {
	container := &Container{}
	container.Config.Image = "img:latest"
	container.Config.Env = []string{"PATH=/usr/bin", "CUDA_VISIBLE_DEVICES=0"}
	container.Config.Entrypoint = []string{"/entry"}
	container.Config.Cmd = []string{"--model", "/m.gguf"}
	container.State.Status = "running"
	container.HostConfig.PortBindings = map[string][]PortBinding{
		"8080/tcp": {{HostIP: "", HostPort: "5800"}},
	}
	container.HostConfig.Binds = []string{"/models:/models"}

	t.Run("full match", func(t *testing.T) {
		spec := &RunSpec{
			Image:         "img:latest",
			Env:           []string{"CUDA_VISIBLE_DEVICES=0"},
			Ports:         []string{"5800:8080"},
			Volumes:       []string{"/models:/models"},
			HasEntrypoint: true,
			Entrypoint:    []string{"/entry"},
			Cmd:           []string{"--model", "/m.gguf"},
		}
		if ok, reason := spec.Matches(container); !ok {
			t.Errorf("Matches = false: %s", reason)
		}
	})

	t.Run("image mismatch", func(t *testing.T) {
		spec := &RunSpec{Image: "img:other"}
		if ok, reason := spec.Matches(container); ok {
			t.Errorf("Matches = true, want false")
		} else if !strings.Contains(reason, "image") {
			t.Errorf("reason %q does not mention image", reason)
		}
	})

	t.Run("env not in container", func(t *testing.T) {
		spec := &RunSpec{Image: "img:latest", Env: []string{"NEW_VAR=1"}}
		if ok, _ := spec.Matches(container); ok {
			t.Errorf("Matches = true, want false")
		}
	})

	t.Run("port host mismatch", func(t *testing.T) {
		spec := &RunSpec{Image: "img:latest", Ports: []string{"5801:8080"}}
		if ok, _ := spec.Matches(container); ok {
			t.Errorf("Matches = true, want false")
		}
	})

	t.Run("port container-only form matches any host port", func(t *testing.T) {
		spec := &RunSpec{Image: "img:latest", Ports: []string{"8080"}}
		if ok, reason := spec.Matches(container); !ok {
			t.Errorf("Matches = false: %s", reason)
		}
	})

	t.Run("port with host IP matches on port", func(t *testing.T) {
		spec := &RunSpec{Image: "img:latest", Ports: []string{"127.0.0.1:5800:8080"}}
		if ok, reason := spec.Matches(container); !ok {
			t.Errorf("Matches = false: %s", reason)
		}
	})

	t.Run("port protocol mismatch", func(t *testing.T) {
		spec := &RunSpec{Image: "img:latest", Ports: []string{"5800:8080/udp"}}
		if ok, _ := spec.Matches(container); ok {
			t.Errorf("Matches = true, want false")
		}
	})

	t.Run("volume not in container", func(t *testing.T) {
		spec := &RunSpec{Image: "img:latest", Volumes: []string{"/other:/models"}}
		if ok, _ := spec.Matches(container); ok {
			t.Errorf("Matches = true, want false")
		}
	})

	t.Run("entrypoint mismatch when spec sets it", func(t *testing.T) {
		spec := &RunSpec{
			Image:         "img:latest",
			HasEntrypoint: true,
			Entrypoint:    []string{"/other"},
		}
		if ok, _ := spec.Matches(container); ok {
			t.Errorf("Matches = true, want false")
		}
	})

	t.Run("entrypoint skipped when spec does not set it", func(t *testing.T) {
		spec := &RunSpec{Image: "img:latest"}
		if ok, reason := spec.Matches(container); !ok {
			t.Errorf("Matches = false: %s", reason)
		}
	})

	t.Run("command args mismatch when spec has them", func(t *testing.T) {
		spec := &RunSpec{Image: "img:latest", Cmd: []string{"--model", "/other.gguf"}}
		if ok, _ := spec.Matches(container); ok {
			t.Errorf("Matches = true, want false")
		}
	})

	t.Run("command args skipped when spec has none", func(t *testing.T) {
		spec := &RunSpec{Image: "img:latest"}
		if ok, reason := spec.Matches(container); !ok {
			t.Errorf("Matches = false: %s", reason)
		}
	})

	t.Run("env matches on key when container value differs", func(t *testing.T) {
		// The container was started with a different value for the same
		// key: adoption only requires that the spec's env is set, not
		// that the values agree (docker does not let you compare values
		// reliably when secrets are masked).
		spec := &RunSpec{Image: "img:latest", Env: []string{"CUDA_VISIBLE_DEVICES=1"}}
		if ok, reason := spec.Matches(container); !ok {
			t.Errorf("Matches = false: %s", reason)
		}
	})

	t.Run("env decline reason does not leak the spec value", func(t *testing.T) {
		// The spec's value may be a secret; the decline reason goes into
		// logs and the UI, so only the key may appear in it.
		spec := &RunSpec{Image: "img:latest", Env: []string{"API_TOKEN=hunter2-secret-value"}}
		ok, reason := spec.Matches(container)
		if ok {
			t.Fatalf("Matches = true, want false")
		}
		if strings.Contains(reason, "hunter2-secret-value") {
			t.Errorf("reason %q leaks the spec env value", reason)
		}
		if !strings.Contains(reason, "API_TOKEN") {
			t.Errorf("reason %q does not mention the env key", reason)
		}
	})
}

func TestDockerUtil_ParsePublish(t *testing.T) {
	cases := []struct {
		spec          string
		containerPort string
		hostPort      string
		proto         string
	}{
		{"8080", "8080", "", ""},
		{"5800:8080", "8080", "5800", ""},
		{"8080/tcp", "8080", "", "tcp"},
		{"5800:8080/udp", "8080", "5800", "udp"},
		{"127.0.0.1:5800:8080", "8080", "5800", ""},
		{"::8080", "8080", "", ""}, // ip without port: ip::containerPort
	}
	for _, c := range cases {
		containerPort, hostPort, proto := parsePublish(c.spec)
		if containerPort != c.containerPort || hostPort != c.hostPort || proto != c.proto {
			t.Errorf("parsePublish(%q) = (%q %q %q), want (%q %q %q)",
				c.spec, containerPort, hostPort, proto, c.containerPort, c.hostPort, c.proto)
		}
	}
}

func TestDockerUtil_Inspect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake docker script requires POSIX sh")
	}
	dir := t.TempDir()

	t.Run("parses inspect output", func(t *testing.T) {
		script := filepath.Join(dir, "docker")
		src := `#!/bin/sh
printf '[{"Id":"abc123","Name":"/llama","Config":{"Image":"img:latest","Env":["PATH=/usr/bin"],"Entrypoint":null,"Cmd":["--model","/m.gguf"]},"State":{"Status":"running","Pid":42},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"","HostPort":"5800"}]},"Binds":["/models:/models"]}}]'
`
		if err := os.WriteFile(script, []byte(src), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}
		c, err := Inspect(context.Background(), script, "llama")
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if c.ID != "abc123" || c.Name != "/llama" || c.Config.Image != "img:latest" {
			t.Errorf("got id=%q name=%q image=%q", c.ID, c.Name, c.Config.Image)
		}
		if c.State.Status != "running" || c.State.Pid != 42 {
			t.Errorf("got status=%q pid=%d", c.State.Status, c.State.Pid)
		}
		if len(c.Config.Cmd) != 2 || c.Config.Cmd[0] != "--model" {
			t.Errorf("Cmd = %v", c.Config.Cmd)
		}
		if c.Config.Entrypoint != nil {
			t.Errorf("Entrypoint = %v, want nil for null", c.Config.Entrypoint)
		}
		bindings := c.HostConfig.PortBindings["8080/tcp"]
		if len(bindings) != 1 || bindings[0].HostPort != "5800" {
			t.Errorf("PortBindings = %v", c.HostConfig.PortBindings)
		}
		if len(c.HostConfig.Binds) != 1 || c.HostConfig.Binds[0] != "/models:/models" {
			t.Errorf("Binds = %v", c.HostConfig.Binds)
		}
	})

	t.Run("no such container surfaces docker's message", func(t *testing.T) {
		script := filepath.Join(dir, "docker-missing")
		src := `#!/bin/sh
echo "Error: No such container: llama-gone" >&2
exit 1
`
		if err := os.WriteFile(script, []byte(src), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}
		_, err := Inspect(context.Background(), script, "llama-gone")
		if err == nil {
			t.Fatalf("Inspect succeeded, want error")
		}
		if !strings.Contains(err.Error(), "No such container") {
			t.Errorf("error %q does not carry docker's message", err)
		}
	})

	t.Run("missing binary fails", func(t *testing.T) {
		if _, err := Inspect(context.Background(), filepath.Join(dir, "nope"), "x"); err == nil {
			t.Errorf("Inspect succeeded, want error")
		}
	})

	t.Run("asks for the default format", func(t *testing.T) {
		// `--format json` is a template alias docker only added in CLI 23.0;
		// older docker renders it as the literal word "json", which fails to
		// parse and would read as "container not found". The default output is
		// a JSON array in docker and podman, so Inspect must pass no --format.
		if runtime.GOOS == "windows" {
			t.Skip("fake docker script requires POSIX sh")
		}
		argsFile := filepath.Join(dir, "inspect.args")
		script := filepath.Join(dir, "docker-argv")
		src := fmt.Sprintf(`#!/bin/sh
echo "$@" > %q
printf '[]'
`, argsFile)
		if err := os.WriteFile(script, []byte(src), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}
		// Empty result set is an error, but argv is what is under test.
		if _, err := Inspect(context.Background(), script, "llama"); err == nil {
			t.Errorf("Inspect with no containers succeeded, want error")
		}
		b, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("read argv: %v", err)
		}
		if got := strings.TrimSpace(string(b)); got != "inspect llama" {
			t.Errorf("inspect argv = %q, want %q", got, "inspect llama")
		}
	})
}
