package doctor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/crushthenet/aura-deploy/internal/backup"
	"github.com/crushthenet/aura-deploy/internal/discover"
	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
	"github.com/crushthenet/aura-deploy/internal/plan"
	"github.com/crushthenet/aura-deploy/internal/profile"
	"github.com/crushthenet/aura-deploy/internal/redact"
	"github.com/crushthenet/aura-deploy/internal/s3store"
)

// Options configures doctor verification.
type Options struct {
	ProbeWrite        bool
	S3EnvFile         string
	S3EnvFileExplicit bool
	// ProbeNameFunc optionally overrides random probe filename generation in tests.
	ProbeNameFunc func() string
}

// Engine runs read-only health/drift verification and optional runtime-user write probes.
type Engine struct {
	Runner   execx.Runner
	FS       fsx.FS
	EnvFS    fsx.FS
	GetEUID  func() int
	StateDir string
	S3Store  s3store.ObjectStore
}

// Result holds the doctor report and exit code.
type Result struct {
	Report   output.Report
	ExitCode int
}

// Run verifies host preparation, config keys, running processes, live container mounts,
// and (when opts.ProbeWrite is true) runtime-user write/read-only enforcement.
func (e *Engine) Run(ctx context.Context, prof profile.Profile, opts Options) Result {
	ins := &discover.Inspector{Runner: e.Runner, FS: e.FS}
	obs := ins.InspectProfile(ctx, prof)
	planned := plan.Build(prof, obs, "doctor")

	rep := output.NewReport("doctor", prof.App)
	rep.Observed = &obs
	rep.Blockers = append(rep.Blockers, planned.Report.Blockers...)

	// Carry over planner checks, promoting missing required config keys to fail on doctor.
	for _, chk := range planned.Report.Checks {
		if chk.ID == "config.keys" && chk.Status == "warn" {
			chk.Status = "fail"
		}
		rep.Checks = append(rep.Checks, chk)
	}

	// Surface any remaining unapplied drift as failed doctor checks.
	if len(planned.Report.Changes) > 0 {
		rep.Changes = append(rep.Changes, planned.Report.Changes...)
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "host.drift",
			Status:  "fail",
			Message: fmt.Sprintf("%d unapplied host/Dokku change(s) detected", len(planned.Report.Changes)),
			Remedy:  "Run `aura-deploy plan --file <profile.yaml>` and `sudo aura-deploy apply --file <profile.yaml>`",
		})
	} else if len(planned.Report.Blockers) == 0 {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "host.drift",
			Status:  "pass",
			Message: "Host directories, mounts, and service wiring match profile",
		})
	}

	// Verify running processes and actual container mounts.
	e.checkProcessesAndMounts(prof, obs, &rep)

	// Optional write probes executed strictly as the declared runtime UID:GID inside the container.
	if opts.ProbeWrite {
		e.runWriteProbes(ctx, prof, obs, opts, &rep)
	}

	// Report last successful backup and last tested restore separately (PRD Section 8).
	if prof.Backup != nil {
		e.checkBackupState(prof, &rep)
		if prof.Backup.S3 != nil {
			e.checkS3Backup(ctx, prof, opts, &rep)
		}
	}

	hasFailure := len(rep.Blockers) > 0
	for _, chk := range rep.Checks {
		if chk.Status == "fail" || chk.Status == "unknown" {
			hasFailure = true
			break
		}
	}

	if hasFailure {
		rep.Status = "fail"
		rep.NextSteps = append(rep.NextSteps, "Resolve failed checks above and re-run `aura-deploy doctor`")
		return Result{Report: rep, ExitCode: output.ExitDrift}
	}
	rep.Status = "ok"
	return Result{Report: rep, ExitCode: output.ExitOK}
}

func (e *Engine) checkProcessesAndMounts(prof profile.Profile, obs discover.ObservedState, rep *output.Report) {
	if obs.AppPresence != fsx.PresencePresent {
		return
	}
	if obs.PSPresence != fsx.PresencePresent || obs.PS == nil {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "app.processes",
			Status:  "unknown",
			Message: fmt.Sprintf("Could not determine process state for %s (%s)", prof.App, obs.PSPresence),
			Remedy:  fmt.Sprintf("Run `dokku ps:report %s` on the host", prof.App),
		})
		return
	}
	if !obs.PS.Running {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "app.processes",
			Status:  "fail",
			Message: fmt.Sprintf("App %s is not running (processes=%d)", prof.App, obs.PS.Processes),
			Remedy:  fmt.Sprintf("Deploy via Git push or start the app: dokku ps:start %s", prof.App),
		})
		return
	}

	byType := make(map[string]discover.ProcessRuntime, len(obs.RunningProcesses))
	for _, pr := range obs.RunningProcesses {
		if _, exists := byType[pr.ProcessType]; !exists {
			byType[pr.ProcessType] = pr
		}
	}

	if obs.ProcessesPresence == fsx.PresencePermissionDenied {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "app.containers",
			Status:  "warn",
			Message: "Permission denied inspecting running Docker containers; live mount verification skipped",
			Remedy:  "Run doctor as a user in the docker group or with sudo to verify live container mounts",
		})
		return
	}

	var missingProcs []string
	for _, proc := range prof.Processes {
		if _, ok := byType[proc]; !ok {
			missingProcs = append(missingProcs, proc)
		}
	}
	if len(missingProcs) > 0 {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "app.processes",
			Status:  "fail",
			Message: fmt.Sprintf("Expected running process type(s) missing: %s", strings.Join(missingProcs, ", ")),
			Remedy:  fmt.Sprintf("Scale or restart missing process types: dokku ps:scale %s", prof.App),
		})
	} else {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "app.processes",
			Status:  "pass",
			Message: fmt.Sprintf("Declared process type(s) running: %s", strings.Join(prof.Processes, ", ")),
		})
	}

	// Verify actual container mounts for every running process container.
	for _, pr := range obs.RunningProcesses {
		if !slices.Contains(prof.Processes, pr.ProcessType) {
			continue
		}
		for _, st := range prof.Storage {
			wantSource := prof.HostPath(st.Name)
			wantRW := st.Access == "rw"
			checkID := fmt.Sprintf("container.mount.%s.%s", pr.ProcessType, st.Name)

			var found *discover.ContainerMount
			for i := range pr.Mounts {
				if pr.Mounts[i].Destination == st.ContainerPath {
					found = &pr.Mounts[i]
					break
				}
			}
			switch {
			case found == nil:
				rep.Checks = append(rep.Checks, output.Check{
					ID:      checkID,
					Status:  "fail",
					Message: fmt.Sprintf("Container %s (%s) is missing mount at %s", shortID(pr.ContainerID), pr.ProcessType, st.ContainerPath),
					Remedy:  fmt.Sprintf("Apply storage mounts and restart/redeploy %s", prof.App),
				})
			case found.Source != wantSource:
				rep.Checks = append(rep.Checks, output.Check{
					ID:      checkID,
					Status:  "fail",
					Message: fmt.Sprintf("Container %s (%s) mounts %s at %s, expected %s", shortID(pr.ContainerID), pr.ProcessType, found.Source, st.ContainerPath, wantSource),
					Remedy:  fmt.Sprintf("Migrate mount from %s to %s and redeploy %s", found.Source, wantSource, prof.App),
				})
			case found.RW != wantRW:
				rep.Checks = append(rep.Checks, output.Check{
					ID:      checkID,
					Status:  "fail",
					Message: fmt.Sprintf("Container %s (%s) mount %s has rw=%v, expected rw=%v", shortID(pr.ContainerID), pr.ProcessType, st.ContainerPath, found.RW, wantRW),
					Remedy:  fmt.Sprintf("Fix mount access mode for %s (%s) and restart %s", st.ContainerPath, st.Access, prof.App),
				})
			default:
				rep.Checks = append(rep.Checks, output.Check{
					ID:      checkID,
					Status:  "pass",
					Message: fmt.Sprintf("Container %s (%s) mount %s -> %s (rw=%v) verified", shortID(pr.ContainerID), pr.ProcessType, found.Source, found.Destination, found.RW),
				})
			}
		}
	}
}

func (e *Engine) runWriteProbes(ctx context.Context, prof profile.Profile, obs discover.ObservedState, opts Options, rep *output.Report) {
	if len(prof.Storage) == 0 {
		return
	}
	if len(obs.RunningProcesses) == 0 {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "probe.write",
			Status:  "fail",
			Message: fmt.Sprintf("Cannot run --probe-write: no running container found for %s (never probing as host root)", prof.App),
			Remedy:  fmt.Sprintf("Deploy or start %s, then re-run `aura-deploy doctor --file <profile.yaml> --probe-write`", prof.App),
		})
		return
	}

	target := obs.RunningProcesses[0]
	for _, pr := range obs.RunningProcesses {
		if pr.ProcessType == "web" {
			target = pr
			break
		}
	}
	userSpec := fmt.Sprintf("%d:%d", *prof.Runtime.UID, *prof.Runtime.GID)
	probeName := randomProbeName()
	if opts.ProbeNameFunc != nil {
		probeName = opts.ProbeNameFunc()
	}

	for _, st := range prof.Storage {
		probePath := path.Join(st.ContainerPath, probeName)
		checkID := "probe.write." + st.Name

		if st.Access == "rw" {
			res := e.Runner.Run(ctx, "docker", "exec", "-u", userSpec, target.ContainerID, "touch", probePath)
			if res.Err != nil {
				rep.Checks = append(rep.Checks, output.Check{
					ID:      checkID,
					Status:  "fail",
					Message: fmt.Sprintf("Runtime user %s could not write to writable mount %s: %s", userSpec, st.ContainerPath, redact.Text(firstNonEmpty(res.Stderr, res.Err.Error()))),
					Remedy:  fmt.Sprintf("Verify host directory %s is owned by %s with mode %s", prof.HostPath(st.Name), userSpec, st.Mode),
				})
				continue
			}
			rmRes := e.Runner.Run(ctx, "docker", "exec", "-u", userSpec, target.ContainerID, "rm", "-f", probePath)
			if rmRes.Err != nil {
				rep.Checks = append(rep.Checks, output.Check{
					ID:      checkID,
					Status:  "fail",
					Message: fmt.Sprintf("Created probe file %s as %s but failed to remove it: %s", probePath, userSpec, redact.Text(firstNonEmpty(rmRes.Stderr, rmRes.Err.Error()))),
					Remedy:  fmt.Sprintf("Remove %s manually and check directory permissions on %s", probePath, prof.HostPath(st.Name)),
				})
				continue
			}
			rep.Checks = append(rep.Checks, output.Check{
				ID:      checkID,
				Status:  "pass",
				Message: fmt.Sprintf("Runtime user %s wrote and removed probe file in %s", userSpec, st.ContainerPath),
			})
		} else {
			// Read-only mount MUST reject writes in the app context.
			res := e.Runner.Run(ctx, "docker", "exec", "-u", userSpec, target.ContainerID, "touch", probePath)
			if res.Err == nil {
				// Clean up immediately, then report failure.
				_ = e.Runner.Run(ctx, "docker", "exec", "-u", userSpec, target.ContainerID, "rm", "-f", probePath)
				rep.Checks = append(rep.Checks, output.Check{
					ID:      checkID,
					Status:  "fail",
					Message: fmt.Sprintf("Read-only mount %s unexpectedly allowed write by runtime user %s", st.ContainerPath, userSpec),
					Remedy:  fmt.Sprintf("Ensure %s is mounted with :ro and host directory %s is owned by root:%d (mode %s)", st.ContainerPath, prof.HostPath(st.Name), *prof.Runtime.GID, st.Mode),
				})
				continue
			}
			rep.Checks = append(rep.Checks, output.Check{
				ID:      checkID,
				Status:  "pass",
				Message: fmt.Sprintf("Read-only mount %s rejected write by runtime user %s as expected", st.ContainerPath, userSpec),
			})
		}
	}
}

func (e *Engine) checkBackupState(prof profile.Profile, rep *output.Report) {
	state, ok := backup.LoadState(e.StateDir, prof.App)
	if !ok || state.LastSuccessfulBackup == nil {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.last_success",
			Status:  "warn",
			Message: "No successful backup recorded on this host yet",
			Remedy:  "Run `sudo aura-deploy backup --file <profile.yaml> --output <bundle.enc> --key-file <key>` and copy offsite",
		})
	} else {
		age := time.Since(*state.LastSuccessfulBackup)
		if prof.Backup.MaxAgeHours > 0 && age > time.Duration(prof.Backup.MaxAgeHours)*time.Hour {
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "backup.last_success",
				Status:  "warn",
				Message: fmt.Sprintf("Last successful backup was %s ago (%s), exceeding maxAgeHours=%d", age.Round(time.Minute), state.LastSuccessfulBackup.Format(time.RFC3339), prof.Backup.MaxAgeHours),
				Remedy:  "Run a fresh backup and verify backup scheduling",
			})
		} else {
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "backup.last_success",
				Status:  "pass",
				Message: fmt.Sprintf("Last successful backup: %s (%s ago)", state.LastSuccessfulBackup.Format(time.RFC3339), age.Round(time.Second)),
			})
		}
	}

	if !ok || state.LastTestedRestore == nil {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.last_tested_restore",
			Status:  "warn",
			Message: "No tested restore recorded yet (a checksum alone does not demonstrate recoverability)",
			Remedy:  "Run a restore drill on a disposable host and record it in docs/recovery.md",
		})
	} else {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.last_tested_restore",
			Status:  "pass",
			Message: fmt.Sprintf("Last tested restore: %s", state.LastTestedRestore.Format(time.RFC3339)),
		})
	}
}

func (e *Engine) checkS3Backup(ctx context.Context, prof profile.Profile, opts Options, rep *output.Report) {
	envFile := strings.TrimSpace(opts.S3EnvFile)
	if envFile == "" {
		envFile = s3store.DefaultEnvFile
	}
	envFS := e.EnvFS
	if envFS == nil {
		envFS = fsx.OSFS{}
	}
	euid := os.Geteuid()
	if e.GetEUID != nil {
		euid = e.GetEUID()
	}

	var store s3store.ObjectStore
	if e.S3Store != nil {
		store = e.S3Store
	}

	if err := s3store.ValidateEnvFile(envFS, envFile, euid); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "backup.s3.env",
				Status:  "fail",
				Message: fmt.Sprintf("S3 credentials env file %s does not exist", envFile),
				Remedy:  fmt.Sprintf("Create root-only 0600 %s with S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY", envFile),
			})
		} else {
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "backup.s3.env",
				Status:  "fail",
				Message: redact.Error(err),
				Remedy:  fmt.Sprintf("Fix ownership and permissions: sudo chown root:root %s && sudo chmod 0600 %s", envFile, envFile),
			})
		}
	} else {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.s3.env",
			Status:  "pass",
			Message: fmt.Sprintf("S3 credentials env file %s present with safe permissions", envFile),
		})
	}

	if store == nil {
		creds, err := s3store.LoadCredentials(envFile, opts.S3EnvFileExplicit, envFS, euid)
		if err != nil {
			// If env file failed above (e.g. non-root doctor cannot read 0600 root file), warn rather than double-fail.
			if strings.Contains(strings.ToLower(err.Error()), "permission denied") {
				rep.Checks = append(rep.Checks, output.Check{
					ID:      "backup.s3.latest",
					Status:  "warn",
					Message: fmt.Sprintf("Cannot read %s as current user; run doctor with sudo to verify remote S3 backup freshness", envFile),
				})
			}
			return
		}
		client, err := s3store.NewAWSClient(*prof.Backup.S3, creds)
		if err != nil {
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "backup.s3.latest",
				Status:  "fail",
				Message: redact.Error(err),
			})
			return
		}
		store = client
	}

	s3Spec := *prof.Backup.S3
	prefix := s3Spec.EffectivePrefix(prof.App) + "/"
	all, err := store.ListObjects(ctx, s3Spec.Bucket, prefix)
	if err != nil {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.s3.latest",
			Status:  "fail",
			Message: fmt.Sprintf("Could not list remote S3 backups under %s: %s", s3store.FormatS3URI(s3Spec.Bucket, prefix), redact.Error(err)),
			Remedy:  "Verify bucket-scoped ListObjectsV2 permissions, endpoint, and region",
		})
		return
	}
	var encObjs []s3store.ObjectInfo
	for _, o := range all {
		if strings.HasSuffix(o.Key, ".enc") {
			encObjs = append(encObjs, o)
		}
	}
	if len(encObjs) == 0 {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.s3.latest",
			Status:  "warn",
			Message: fmt.Sprintf("No remote .enc backups found under %s", s3store.FormatS3URI(s3Spec.Bucket, prefix)),
			Remedy:  "Run `sudo aura-deploy backup --file <profile.yaml> --key-file <key> --upload`",
		})
		return
	}
	s3store.SortNewestFirst(encObjs)
	newest := encObjs[0]
	age := time.Since(newest.LastModified)
	if prof.Backup.MaxAgeHours > 0 && age > time.Duration(prof.Backup.MaxAgeHours)*time.Hour {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.s3.latest",
			Status:  "fail",
			Message: fmt.Sprintf("Latest remote S3 backup %s is %s old (exceeds maxAgeHours=%d)", s3store.FormatS3URI(s3Spec.Bucket, newest.Key), age.Round(time.Minute), prof.Backup.MaxAgeHours),
			Remedy:  "Run `sudo aura-deploy backup --file <profile.yaml> --key-file <key> --upload` and check backup schedule",
		})
		return
	}
	rep.Checks = append(rep.Checks, output.Check{
		ID:      "backup.s3.latest",
		Status:  "pass",
		Message: fmt.Sprintf("Latest remote S3 backup %s (%d bytes, %s ago)", s3store.FormatS3URI(s3Spec.Bucket, newest.Key), newest.Size, age.Round(time.Second)),
	})
}

func randomProbeName() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return ".aura-deploy-probe-" + hex.EncodeToString(b)
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
