package server

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/dockerutil"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
)

// adoptedModel is the plan for one adopted model: the run spec the
// container was verified against at plan time, plus the container's
// verified identity.
type adoptedModel struct {
	Spec *dockerutil.RunSpec
	// ContainerID is the container's inspect "Id" captured at plan time.
	// The attach binds to this ID rather than the --name/--cidfile
	// reference, so it cannot drift onto a different container that later
	// reuses the name (container IDs are never reused).
	ContainerID string
}

// adoptionPlan is the result of comparing the adopt-enabled models against
// running containers at server construction time.
type adoptionPlan struct {
	// Adopted maps model ID to the container to attach to. The first start
	// of these models runs `<spec.Binary> wait <ContainerID>` instead of
	// the model's cmd.
	Adopted map[string]*adoptedModel
	// Declined maps model ID to the reason an adopt-enabled model could not
	// be adopted. Declined models start normally. The reasons are logged at
	// plan time; the map is retained for tests and diagnostics.
	Declined map[string]string
}

// planAdoption checks, for every model configured with adopt: true, whether
// a container matching the model's cmd is running, and reports which models
// should attach to their existing container. It returns nil when no model
// has adopt: true, so callers can treat a nil plan as "nothing to adopt".
// Inspection failures (docker missing, container absent, daemon down) and
// spec mismatches decline the model with a logged reason; they never fail
// the server.
//
// The per-model inspections run concurrently: each can take up to
// dockerutil's 10s timeout against a wedged daemon, and startup/reload
// latency should be the slowest single inspect, not the sum of them.
func planAdoption(ctx context.Context, cfg config.Config, proxyLog *logmon.Monitor) *adoptionPlan {
	adoptIDs := make([]string, 0, len(cfg.Models))
	for id := range cfg.Models {
		if cfg.Models[id].Adopt {
			adoptIDs = append(adoptIDs, id)
		}
	}
	if len(adoptIDs) == 0 {
		return nil
	}
	slices.Sort(adoptIDs)

	type result struct {
		spec        *dockerutil.RunSpec
		containerID string
		declined    string
	}
	results := make([]result, len(adoptIDs))
	var wg sync.WaitGroup
	for i, id := range adoptIDs {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			spec, containerID, declined := evaluateAdoption(ctx, cfg.Models[id])
			results[i] = result{spec: spec, containerID: containerID, declined: declined}
		}(i, id)
	}
	wg.Wait()

	plan := &adoptionPlan{
		Adopted:  map[string]*adoptedModel{},
		Declined: map[string]string{},
	}
	for i, id := range adoptIDs {
		r := results[i]
		if r.spec != nil {
			plan.Adopted[id] = &adoptedModel{Spec: r.spec, ContainerID: r.containerID}
			if ref, err := r.spec.ContainerRef(); err == nil {
				proxyLog.Infof("model %s: adopting existing container %q", id, ref)
			}
			continue
		}
		if r.declined != "" {
			plan.Declined[id] = r.declined
			proxyLog.Warnf("model %s: adoption declined: %s", id, r.declined)
		}
	}
	return plan
}

// evaluateAdoption checks one adopt-enabled model against the container its
// cmd would create and reports either the spec and container ID to attach
// to or a decline reason. It never returns a spec with a decline reason
// set.
func evaluateAdoption(ctx context.Context, mc config.ModelConfig) (spec *dockerutil.RunSpec, containerID, declined string) {
	specParsed, err := dockerutil.ParseRun(mc.Cmd)
	if err != nil {
		// Unreachable in practice: config loading rejects adopt: true
		// with a non-docker cmd. Kept so a future loader change cannot
		// silently adopt against a garbage spec.
		return nil, "", fmt.Sprintf("cmd is not a docker or podman run command: %v", err)
	}
	ref, err := specParsed.ContainerRef()
	if err != nil {
		return nil, "", fmt.Sprintf("container cannot be identified: %v", err)
	}
	container, err := dockerutil.Inspect(ctx, specParsed.Binary, ref)
	if err != nil {
		return nil, "", fmt.Sprintf("container %q could not be inspected: %v", ref, err)
	}
	if container.State.Status != "running" {
		return nil, "", fmt.Sprintf("container %q is %s, not running", ref, container.State.Status)
	}
	if ok, reason := specParsed.Matches(container); !ok {
		return nil, "", reason
	}
	return specParsed, container.ID, ""
}

// applyAdoption marks the adopted models' processes for a one-shot attach
// start and fires the eager attach so the models report ready without
// waiting for a request. The container is already serving, so the attach
// health check resolves in about a second. While inference is paused the
// eager attach is skipped — a reload must not start models (see
// PauseState); the one-shot flags stay armed, so each model's first start
// after resume still attaches instead of re-running cmd.
func (s *Server) applyAdoption(plan *adoptionPlan) {
	for id, model := range plan.Adopted {
		a, ok := s.local.GetProcess(id).(process.Adopter)
		if !ok {
			continue
		}
		ref, err := model.Spec.ContainerRef()
		if err != nil {
			// The model is marked adopted in the plan but the attach cannot
			// happen: warn instead of dropping it silently, because the model
			// would then run its docker run cmd and hit "container name
			// already in use".
			s.logs.ProxyLogs.Warnf("model %s: adoption skipped, container reference unavailable: %v", id, err)
			continue
		}
		a.AdoptContainer(process.Adoption{Binary: model.Spec.Binary, Ref: ref, ContainerID: model.ContainerID})
	}

	if s.pause.Paused() {
		s.logs.ProxyLogs.Info("inference paused: skipping eager attach of adopted models")
		return
	}

	healthCheckTimeout := time.Duration(s.cfg.HealthCheckTimeout) * time.Second
	for id := range plan.Adopted {
		p := s.local.GetProcess(id)
		if p == nil {
			continue
		}
		go func(id string) {
			if err := p.EnsureReady(s.shutdownCtx, healthCheckTimeout); err != nil && s.shutdownCtx.Err() == nil {
				s.logs.ProxyLogs.Warnf("model %s: container attach failed: %v", id, err)
			}
		}(id)
	}
}

// DetachAdoptions returns the subset of newSrv's adopted model IDs whose
// process is still running under oldSrv (ready or starting) — the models
// whose old docker/podman client should be detached, i.e. killed without
// running its stop command, when oldSrv shuts down.
//
// Note the set is computed from the NEW server's adoption plan: if a config
// edit switches a model from a native cmd to docker run + adopt while the
// old generation's native process is still running, that model is detached
// too, which kills its process without running its old cmdStop.
func DetachAdoptions(oldSrv, newSrv *Server) []string {
	if newSrv == nil || newSrv.adoption == nil || len(newSrv.adoption.Adopted) == 0 {
		return nil
	}
	if oldSrv == nil || oldSrv.local == nil {
		return nil
	}
	running := oldSrv.local.RunningModels()
	var detach []string
	for id := range newSrv.adoption.Adopted {
		switch running[id] {
		case process.StateReady, process.StateStarting:
			detach = append(detach, id)
		}
	}
	slices.Sort(detach)
	return detach
}
