package apply

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/crushthenet/aura-deploy/internal/discover"
	"github.com/crushthenet/aura-deploy/internal/dokku"
	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
	"github.com/crushthenet/aura-deploy/internal/plan"
	"github.com/crushthenet/aura-deploy/internal/profile"
	"github.com/crushthenet/aura-deploy/internal/redact"
)

const DefaultLockPath = "/var/lib/aura-deploy/aura-deploy.lock"

// Options controls scoped apply execution.
type Options struct {
	LockPath     string
	AllowRestart bool
}

// Engine executes planned changes under an exclusive host lock and verifies each step.
type Engine struct {
	Runner execx.Runner
	FS     fsx.WriteFS
	Locker fsx.Locker
}

// Result captures the apply outcome and exit code.
type Result struct {
	Report    output.Report
	ExitCode  int
	Restarted bool
}

// Run recomputes the plan under an exclusive host lock, applies changes in order,
// verifies each mutation, stops on first failure, and restarts at most once if allowed.
func (e *Engine) Run(ctx context.Context, prof profile.Profile, opts Options) Result {
	lockPath := opts.LockPath
	if lockPath == "" {
		lockPath = DefaultLockPath
	}

	unlock, err := e.Locker.Lock(lockPath)
	if err != nil {
		rep := output.NewReport("apply", prof.App)
		rep.Status = "error"
		rep.Error = redact.Error(err)
		return Result{Report: rep, ExitCode: output.ExitError}
	}
	defer func() { _ = unlock() }()

	// Recompute plan under the exclusive host lock.
	ins := &discover.Inspector{Runner: e.Runner, FS: e.FS}
	obs := ins.InspectProfile(ctx, prof)
	planned := plan.Build(prof, obs, "apply")

	if len(planned.Report.Blockers) > 0 {
		return Result{Report: planned.Report, ExitCode: output.ExitDrift}
	}
	if len(planned.Report.Changes) == 0 {
		planned.Report.Status = "ok"
		return Result{Report: planned.Report, ExitCode: output.ExitOK}
	}

	rep := output.NewReport("apply", prof.App)
	rep.Observed = planned.Report.Observed
	rep.Checks = append(rep.Checks, planned.Report.Checks...)

	storageByHost := make(map[string]profile.StorageSpec, len(prof.Storage))
	storageByContainer := make(map[string]profile.StorageSpec, len(prof.Storage))
	for _, st := range prof.Storage {
		storageByHost[prof.HostPath(st.Name)] = st
		storageByContainer[st.ContainerPath] = st
	}

	restartNeeded := false
	for _, ch := range planned.Report.Changes {
		if err := e.executeAndVerify(ctx, prof, ch, storageByHost, storageByContainer); err != nil {
			rep.Status = "error"
			rep.Error = fmt.Sprintf("step %d (%s %s) failed: %s", ch.Order, ch.Action, ch.Resource, redact.Error(err))
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "apply." + ch.Action,
				Status:  "fail",
				Message: rep.Error,
				Remedy:  "Fix the underlying error and re-run `aura-deploy plan` then `apply`; completed steps are idempotent",
			})
			return Result{Report: rep, ExitCode: output.ExitError}
		}

		rep.Changes = append(rep.Changes, ch)
		rep.Checks = append(rep.Checks, output.Check{
			ID:      fmt.Sprintf("apply.step.%d", ch.Order),
			Status:  "pass",
			Message: fmt.Sprintf("Applied and verified %s on %s", ch.Action, ch.Resource),
		})
		if ch.RestartRequired {
			restartNeeded = true
		}
	}

	restarted := false
	if restartNeeded {
		if opts.AllowRestart {
			res := e.Runner.Run(ctx, "dokku", "ps:restart", prof.App)
			if res.Err != nil {
				rep.Status = "error"
				rep.Error = fmt.Sprintf("restart %s failed: %s", prof.App, redact.Text(firstNonEmpty(res.Stderr, res.Err.Error())))
				return Result{Report: rep, ExitCode: output.ExitError}
			}
			restarted = true
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "apply.restart",
				Status:  "pass",
				Message: fmt.Sprintf("Restarted Dokku app %s once after applying changes", prof.App),
			})
		} else {
			rep.NextSteps = append(rep.NextSteps, fmt.Sprintf("Changes require an app restart: run `dokku ps:restart %s` (or re-run with --allow-restart)", prof.App))
		}
	}

	// Preserve any non-blocking next steps from the plan (e.g., missing secret config keys).
	for _, step := range planned.Report.NextSteps {
		if !strings.Contains(step, "Review planned changes") {
			rep.NextSteps = append(rep.NextSteps, step)
		}
	}
	rep.NextSteps = append(rep.NextSteps, fmt.Sprintf("Verify host and app state with: aura-deploy doctor --file <profile.yaml>"))
	rep.Status = "ok"

	return Result{
		Report:    rep,
		ExitCode:  output.ExitOK,
		Restarted: restarted,
	}
}

func (e *Engine) executeAndVerify(
	ctx context.Context,
	prof profile.Profile,
	ch output.Change,
	storageByHost map[string]profile.StorageSpec,
	storageByContainer map[string]profile.StorageSpec,
) error {
	switch ch.Action {
	case "create_app":
		res := e.Runner.Run(ctx, "dokku", "apps:create", prof.App)
		if res.Err != nil {
			return fmt.Errorf("dokku apps:create %s: %s", prof.App, firstNonEmpty(res.Stderr, res.Err.Error()))
		}
		verify := e.Runner.Run(ctx, "dokku", "apps:list")
		if verify.Err != nil || !slices.Contains(dokku.ParseAppsList(verify.Stdout), prof.App) {
			return fmt.Errorf("verification failed: app %s not present in dokku apps:list", prof.App)
		}
		return nil

	case "create_dir":
		hostPath := strings.TrimPrefix(ch.Resource, "dir:")
		st, ok := storageByHost[hostPath]
		if !ok {
			return fmt.Errorf("unknown managed directory %s", hostPath)
		}
		mode, err := profile.ParseMode(st.Mode)
		if err != nil {
			return err
		}
		uid := *prof.Runtime.UID
		gid := *prof.Runtime.GID
		if st.Access == "ro" {
			uid = 0
		}
		// Ensure traversable parent directory outside leaf storage dir.
		if err := e.FS.MkdirAll(path.Dir(hostPath), 0o755); err != nil {
			return fmt.Errorf("create parent dir %s: %w", path.Dir(hostPath), err)
		}
		if err := e.FS.MkdirAll(hostPath, mode); err != nil {
			return fmt.Errorf("create dir %s: %w", hostPath, err)
		}
		if err := e.FS.Chown(hostPath, uid, gid); err != nil {
			return fmt.Errorf("chown %s to %d:%d: %w", hostPath, uid, gid, err)
		}
		if err := e.FS.Chmod(hostPath, mode); err != nil {
			return fmt.Errorf("chmod %s to %s: %w", hostPath, st.Mode, err)
		}
		stat := e.FS.Lstat(hostPath)
		if stat.Presence != fsx.PresencePresent || !stat.IsDir || stat.IsSymlink {
			return fmt.Errorf("verification failed: %s is not a real directory", hostPath)
		}
		if stat.UID != uint32(uid) || stat.GID != uint32(gid) || stat.Mode != mode {
			return fmt.Errorf("verification failed: %s has owner=%d:%d mode=%04o, expected %d:%d %s",
				hostPath, stat.UID, stat.GID, stat.Mode, uid, gid, st.Mode)
		}
		return nil

	case "chmod_dir":
		hostPath := strings.TrimPrefix(ch.Resource, "dir:")
		st, ok := storageByHost[hostPath]
		if !ok {
			return fmt.Errorf("unknown managed directory %s", hostPath)
		}
		mode, err := profile.ParseMode(st.Mode)
		if err != nil {
			return err
		}
		if err := e.FS.Chmod(hostPath, mode); err != nil {
			return fmt.Errorf("chmod %s to %s: %w", hostPath, st.Mode, err)
		}
		stat := e.FS.Lstat(hostPath)
		if stat.Presence != fsx.PresencePresent || stat.Mode != mode {
			return fmt.Errorf("verification failed: %s has mode %04o, expected %s", hostPath, stat.Mode, st.Mode)
		}
		return nil

	case "mount_storage":
		containerPath := strings.TrimPrefix(ch.Resource, "mount:")
		st, ok := storageByContainer[containerPath]
		if !ok {
			return fmt.Errorf("unknown storage mount target %s", containerPath)
		}
		hostPath := prof.HostPath(st.Name)
		spec := hostPath + ":" + st.ContainerPath
		if st.Access == "ro" {
			spec += ":ro"
		}
		res := e.Runner.Run(ctx, "dokku", "storage:mount", prof.App, spec)
		if res.Err != nil {
			return fmt.Errorf("dokku storage:mount %s %s: %s", prof.App, spec, firstNonEmpty(res.Stderr, res.Err.Error()))
		}
		verify := e.Runner.Run(ctx, "dokku", "storage:report", prof.App)
		if verify.Err != nil {
			return fmt.Errorf("verify storage mount: %s", firstNonEmpty(verify.Stderr, verify.Err.Error()))
		}
		for _, m := range dokku.ParseStorageReport(verify.Stdout) {
			if m.HostPath == hostPath && m.ContainerPath == st.ContainerPath {
				if m.Access != st.Access {
					return fmt.Errorf("verification failed: mount %s -> %s has access %q instead of %q (refusing silent downgrade)",
						hostPath, st.ContainerPath, m.Access, st.Access)
				}
				return nil
			}
		}
		return fmt.Errorf("verification failed: mount %s not found in dokku storage:report %s", spec, prof.App)

	case "create_postgres":
		svc := strings.TrimPrefix(ch.Resource, "postgres:")
		res := e.Runner.Run(ctx, "dokku", "postgres:create", svc)
		if res.Err != nil {
			return fmt.Errorf("dokku postgres:create %s: %s", svc, firstNonEmpty(res.Stderr, res.Err.Error()))
		}
		verify := e.Runner.Run(ctx, "dokku", "postgres:list")
		if verify.Err != nil || !slices.Contains(dokku.ParseServiceList(verify.Stdout), svc) {
			return fmt.Errorf("verification failed: postgres service %s not listed", svc)
		}
		return nil

	case "link_postgres":
		svc := strings.TrimPrefix(ch.Resource, "postgres-link:")
		res := e.Runner.Run(ctx, "dokku", "postgres:link", svc, prof.App, "--no-restart")
		if res.Err != nil {
			return fmt.Errorf("dokku postgres:link %s %s --no-restart: %s", svc, prof.App, firstNonEmpty(res.Stderr, res.Err.Error()))
		}
		verify := e.Runner.Run(ctx, "dokku", "postgres:app-links", prof.App)
		if verify.Err != nil || !slices.Contains(dokku.ParseServiceList(verify.Stdout), svc) {
			return fmt.Errorf("verification failed: postgres service %s not linked to %s", svc, prof.App)
		}
		return nil

	default:
		return fmt.Errorf("unsupported action %q", ch.Action)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
