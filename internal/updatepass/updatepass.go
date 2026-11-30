package updatepass

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"watchlet/internal/composefile"
	"watchlet/internal/config"
	"watchlet/internal/dockercompose"
	"watchlet/internal/watchlog"
)

type Parser interface {
	Load(path string) (composefile.File, error)
}

type Commander interface {
	CurrentService(ctx context.Context) (dockercompose.SelfService, bool, error)
	ImageID(ctx context.Context, composePath string, service string) (string, error)
	Pull(ctx context.Context, composePath string, service string) error
	Recreate(ctx context.Context, composePath string, service string, force bool) error
	HandOffSelfRecreate(ctx context.Context, self dockercompose.SelfService, composePath string, service string, force bool, oldImageID string) (string, error)
	CollectSelfUpdate(ctx context.Context, self dockercompose.SelfService) (dockercompose.SelfUpdateOutcome, bool, error)
	RemoveImage(ctx context.Context, composePath string, imageID string) error
}

type FileParser struct{}

func (FileParser) Load(path string) (composefile.File, error) {
	return composefile.Load(path)
}

type Runner struct {
	Parser    Parser
	Commander Commander
	Logger    watchlog.Logger

	pullRetryDelays []time.Duration
	sleep           func(ctx context.Context, delay time.Duration) error
}

// defaultPullRetryDelays spaces out retries of a pull the registry refused
// with a rate-limit error, so a brief refusal does not cost a whole pass.
var defaultPullRetryDelays = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second}

type Result struct {
	ComposeFiles int
	Selected     int
	Updated      int
	Current      int
	Forced       int
	Skipped      int
	Failed       int
}

type composeRun struct {
	composePath     string
	result          Result
	deferredUpdates []serviceState
	cleanupTargets  []cleanupTarget
}

type serviceState struct {
	service    composefile.Service
	before     string
	selfUpdate bool
	failed     bool
}

type cleanupTarget struct {
	service    composefile.Service
	oldImageID string
}

type cleanupTracker struct {
	succeeded map[string]bool
}

func New(output io.Writer, commandRunner dockercompose.Runner) Runner {
	return Runner{
		Parser:    FileParser{},
		Commander: dockercompose.New(commandRunner),
		Logger:    watchlog.New(output),
	}
}

func (r Runner) Run(ctx context.Context, cfg config.Config) (Result, error) {
	if r.Parser == nil {
		r.Parser = FileParser{}
	}
	if r.Commander == nil {
		r.Commander = dockercompose.New(nil)
	}
	if r.pullRetryDelays == nil {
		r.pullRetryDelays = defaultPullRetryDelays
	}
	if r.sleep == nil {
		r.sleep = sleepContext
	}

	result := Result{ComposeFiles: len(cfg.ComposePaths)}
	deferredRuns := []composeRun{}
	cleanupTargets := []cleanupTarget{}
	cleanupTracker := cleanupTracker{succeeded: map[string]bool{}}
	r.Logger.PassStart(cfg.Interval.String(), cfg.Once, cfg.Force, len(cfg.ComposePaths))
	for _, composePath := range cfg.ComposePaths {
		r.Logger.ComposeConfigured(composePath)
	}

	selfService, hasSelfService, err := r.Commander.CurrentService(ctx)
	if err != nil {
		result.Failed++
		r.Logger.Failure("self-identify", "", "", err)
		r.Logger.PassSummary("failed", result.ComposeFiles, result.Selected, result.Updated, result.Current, result.Forced, result.Skipped, result.Failed)
		return result, fmt.Errorf("update pass failed: self-identify: %w", err)
	}
	if hasSelfService {
		previousSelfImages := []cleanupTarget{}
		result.Failed += r.collectSelfUpdate(ctx, selfService, &previousSelfImages)
		// The collected helper was the only record of the previous Watchlet image,
		// so remove it now rather than after this pass's Compose work.
		cleanupTargets = append(cleanupTargets, r.cleanupTargets(ctx, previousSelfImages, cleanupTracker)...)
	}

	for _, composePath := range cfg.ComposePaths {
		fileRun := r.runCompose(ctx, cfg, composePath, selfService, hasSelfService)
		result.add(fileRun.result)
		cleanupTargets = append(cleanupTargets, fileRun.cleanupTargets...)
		if len(fileRun.deferredUpdates) > 0 {
			deferredRuns = append(deferredRuns, fileRun)
		}
	}

	r.cleanupTargets(ctx, cleanupTargets, cleanupTracker)
	for _, deferredRun := range deferredRuns {
		selfResult := r.runDeferredSelfUpdates(ctx, cfg, selfService, deferredRun.deferredUpdates)
		result.add(selfResult)
		deferredRun.result.add(selfResult)
		r.logComposeResult(deferredRun.composePath, deferredRun.result)
	}

	status := "ok"
	if result.Failed > 0 {
		status = "failed"
		err = fmt.Errorf("update pass failed: failed=%d", result.Failed)
	}
	r.Logger.PassSummary(status, result.ComposeFiles, result.Selected, result.Updated, result.Current, result.Forced, result.Skipped, result.Failed)
	return result, err
}

func (r Runner) runCompose(ctx context.Context, cfg config.Config, composePath string, selfService dockercompose.SelfService, hasSelfService bool) composeRun {
	var result Result

	file, err := r.Parser.Load(composePath)
	if err != nil {
		result.Failed++
		r.Logger.Failure("compose-parse", composePath, "", err)
		r.Logger.ComposeResult(composePath, "failed", 0, 0, 0, 0, 0, 1)
		return composeRun{composePath: composePath, result: result}
	}

	for _, skipped := range file.Skipped {
		result.Skipped++
		r.Logger.ServiceSkipped(skipped.ComposePath, skipped.Name, string(skipped.Reason))
	}
	for _, invalid := range file.Invalid {
		result.Failed++
		r.Logger.ServiceSkipped(invalid.ComposePath, invalid.Name, string(composefile.SkipInvalidService))
		r.Logger.Failure("compose-parse", invalid.ComposePath, invalid.Name, errors.New(invalid.Reason))
	}

	states := make([]serviceState, 0, len(file.Services))
	for _, service := range file.Services {
		result.Selected++
		r.Logger.ServiceSelected(service.ComposePath, service.Name, service.Image)
		states = append(states, serviceState{
			service:    service,
			selfUpdate: hasSelfService && isCurrentWatchletService(service, selfService),
		})
	}

	r.recordBeforeIdentities(ctx, selfService, states, &result)

	activeStates, deferredUpdates := splitSelfUpdates(states)
	r.pullServices(ctx, activeStates, &result)
	cleanupTargets := r.inspectAndRecreate(ctx, cfg, dockercompose.SelfService{}, activeStates, &result)

	if len(deferredUpdates) > 0 {
		r.logComposeResultWithStatus(composePath, "self-update-deferred", result)
	} else {
		r.logComposeResult(composePath, result)
	}
	return composeRun{composePath: composePath, result: result, deferredUpdates: deferredUpdates, cleanupTargets: cleanupTargets}
}

func (r Runner) runDeferredSelfUpdates(ctx context.Context, cfg config.Config, self dockercompose.SelfService, states []serviceState) Result {
	for _, state := range states {
		r.Logger.ActionResult("self-update", state.service.ComposePath, state.service.Name, "deferred", "self-update-last", nil)
	}

	var result Result
	r.pullServices(ctx, states, &result)
	r.inspectAndRecreate(ctx, cfg, self, states, &result)
	return result
}

// collectSelfUpdate reports the self-update helper left by an earlier pass and
// queues the previous Watchlet image for cleanup when that helper succeeded.
// It returns the number of failures to count in this pass.
func (r Runner) collectSelfUpdate(ctx context.Context, self dockercompose.SelfService, cleanupTargets *[]cleanupTarget) int {
	outcome, found, err := r.Commander.CollectSelfUpdate(ctx, self)
	if err != nil {
		r.Logger.SelfUpdate(outcome.ComposePath, outcome.Service, outcome.Helper, "failed", "self-update-failed", err)
		return 1
	}
	if !found {
		return 0
	}
	if outcome.Pending {
		r.Logger.SelfUpdate(outcome.ComposePath, outcome.Service, outcome.Helper, "pending", "helper-running", nil)
		return 0
	}
	if outcome.Err != nil {
		r.Logger.SelfUpdate(outcome.ComposePath, outcome.Service, outcome.Helper, "failed", "self-update-failed", outcome.Err)
		return 1
	}
	r.Logger.SelfUpdate(outcome.ComposePath, outcome.Service, outcome.Helper, "ok", "", nil)
	if outcome.OldImageID != "" {
		*cleanupTargets = append(*cleanupTargets, cleanupTarget{
			service:    composefile.Service{ComposePath: outcome.ComposePath, Name: outcome.Service},
			oldImageID: outcome.OldImageID,
		})
	}
	return 0
}

func (r Runner) recordBeforeIdentities(ctx context.Context, self dockercompose.SelfService, states []serviceState, result *Result) {
	for i := range states {
		if states[i].failed {
			continue
		}
		if states[i].selfUpdate {
			// Watchlet compares against the image it is actually running, so a
			// self-update that failed after the pull is retried on later passes.
			states[i].before = self.ImageID
			continue
		}
		service := states[i].service
		before, err := r.Commander.ImageID(ctx, service.ComposePath, service.Name)
		if err != nil {
			states[i].failed = true
			result.Failed++
			r.Logger.ActionResult("image-inspect", service.ComposePath, service.Name, "failed", "image-inspect-failed", err)
			continue
		}
		states[i].before = before
	}
}

func (r Runner) pullServices(ctx context.Context, states []serviceState, result *Result) {
	for i := range states {
		if states[i].failed {
			continue
		}
		service := states[i].service
		if err := r.pull(ctx, service); err != nil {
			states[i].failed = true
			result.Failed++
			r.Logger.ActionResult("pull", service.ComposePath, service.Name, "failed", "pull-failed", err)
			continue
		}
		r.Logger.ActionResult("pull", service.ComposePath, service.Name, "ok", "", nil)
	}
}

// pull retries only registry rate-limit refusals; any other pull error, or a
// pass cancelled while waiting, returns the latest pull error at once.
func (r Runner) pull(ctx context.Context, service composefile.Service) error {
	err := r.Commander.Pull(ctx, service.ComposePath, service.Name)
	for i, delay := range r.pullRetryDelays {
		if !errors.Is(err, dockercompose.ErrRegistryRateLimited) {
			return err
		}
		r.Logger.PullRetry(service.ComposePath, service.Name, i+1, len(r.pullRetryDelays), delay.String(), err)
		if r.sleep(ctx, delay) != nil {
			return err
		}
		err = r.Commander.Pull(ctx, service.ComposePath, service.Name)
	}
	return err
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (r Runner) inspectAndRecreate(ctx context.Context, cfg config.Config, self dockercompose.SelfService, states []serviceState, result *Result) []cleanupTarget {
	cleanupTargets := []cleanupTarget{}
	for i := range states {
		if states[i].failed {
			continue
		}
		service := states[i].service
		after, err := r.Commander.ImageID(ctx, service.ComposePath, service.Name)
		if err != nil {
			states[i].failed = true
			result.Failed++
			r.Logger.ActionResult("image-inspect", service.ComposePath, service.Name, "failed", "image-inspect-failed", err)
			continue
		}
		if after == "" {
			states[i].failed = true
			result.Failed++
			r.Logger.ActionResult("image-inspect", service.ComposePath, service.Name, "failed", "image-inspect-failed", errors.New("image identity unavailable after pull"))
			continue
		}
		changed := states[i].before != after
		if !changed && !cfg.Force {
			result.Current++
			r.Logger.ActionResult("recreate", service.ComposePath, service.Name, "skipped", "current", nil)
			continue
		}
		if !changed && states[i].selfUpdate {
			// Forcing Watchlet's own recreate would start a new Watchlet that
			// runs the same forced pass again, endlessly.
			result.Current++
			r.Logger.ActionResult("recreate", service.ComposePath, service.Name, "skipped", "force-skips-self", nil)
			continue
		}

		if states[i].selfUpdate {
			r.Logger.ActionResult("self-update", service.ComposePath, service.Name, "starting", "self-update-recreate", nil)
			helper, err := r.Commander.HandOffSelfRecreate(ctx, self, service.ComposePath, service.Name, cfg.Force, states[i].before)
			if err != nil {
				states[i].failed = true
				result.Failed++
				r.Logger.ActionResult("recreate", service.ComposePath, service.Name, "failed", "recreate-failed", err)
				continue
			}
			r.Logger.SelfUpdate(service.ComposePath, service.Name, helper, "handed-off", "", nil)
			result.Updated++
			continue
		}
		if err := r.Commander.Recreate(ctx, service.ComposePath, service.Name, cfg.Force); err != nil {
			states[i].failed = true
			result.Failed++
			r.Logger.ActionResult("recreate", service.ComposePath, service.Name, "failed", "recreate-failed", err)
			continue
		}
		if cfg.Force && !changed {
			result.Forced++
			r.Logger.ActionResult("recreate", service.ComposePath, service.Name, "ok", "forced", nil)
			continue
		}

		result.Updated++
		r.Logger.ActionResult("recreate", service.ComposePath, service.Name, "ok", "changed", nil)
		if states[i].before != "" {
			cleanupTargets = append(cleanupTargets, cleanupTarget{service: service, oldImageID: states[i].before})
		}
	}
	return cleanupTargets
}

func (r Runner) cleanupTargets(ctx context.Context, targets []cleanupTarget, tracker cleanupTracker) []cleanupTarget {
	attempted := map[string]bool{}
	failed := []cleanupTarget{}
	for _, target := range targets {
		key := cleanupKey(target)
		if tracker.succeeded[key] || attempted[key] {
			continue
		}
		attempted[key] = true
		if r.cleanup(ctx, target.service, target.oldImageID) {
			tracker.succeeded[key] = true
			continue
		}
		failed = append(failed, target)
	}
	return failed
}

func cleanupKey(target cleanupTarget) string {
	return target.service.ComposePath + "\x00" + target.oldImageID
}

func (r Runner) cleanup(ctx context.Context, service composefile.Service, oldImageID string) bool {
	if oldImageID == "" {
		return false
	}
	if err := r.Commander.RemoveImage(ctx, service.ComposePath, oldImageID); err != nil {
		r.Logger.CleanupResult(service.ComposePath, service.Name, oldImageID, "skipped", "cleanup-failed", err)
		return false
	}
	r.Logger.CleanupResult(service.ComposePath, service.Name, oldImageID, "ok", "", nil)
	return true
}

func (r Runner) logComposeResult(composePath string, result Result) {
	status := "ok"
	if result.Failed > 0 {
		status = "failed"
	}
	r.logComposeResultWithStatus(composePath, status, result)
}

func (r Runner) logComposeResultWithStatus(composePath string, status string, result Result) {
	r.Logger.ComposeResult(composePath, status, result.Selected, result.Skipped, result.Updated, result.Current, result.Forced, result.Failed)
}

func splitSelfUpdates(states []serviceState) ([]serviceState, []serviceState) {
	active := make([]serviceState, 0, len(states))
	deferred := []serviceState{}
	for _, state := range states {
		if state.selfUpdate {
			deferred = append(deferred, state)
			continue
		}
		active = append(active, state)
	}
	return active, deferred
}

func isCurrentWatchletService(service composefile.Service, self dockercompose.SelfService) bool {
	if service.Name != self.Service {
		return false
	}
	servicePath := filepath.Clean(service.ComposePath)
	for _, selfPath := range self.ComposePaths {
		if servicePath == filepath.Clean(selfPath) {
			return true
		}
	}
	return false
}

func (r *Result) add(other Result) {
	r.Selected += other.Selected
	r.Updated += other.Updated
	r.Current += other.Current
	r.Forced += other.Forced
	r.Skipped += other.Skipped
	r.Failed += other.Failed
}
