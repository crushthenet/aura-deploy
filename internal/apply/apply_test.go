package apply

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
	"github.com/crushthenet/aura-deploy/internal/profile"
)

// statefulDokku simulates a real Dokku host in memory so we can test idempotency,
// halfway failure recovery, restart rules, and unrelated app isolation.
type statefulDokku struct {
	apps             []string
	mounts           map[string][]string
	postgresServices []string
	postgresLinks    map[string][]string
	running          map[string]bool
	failOnceKey      string
	failedOnce       bool
	dropRO           bool
	mutatingCalls    []string
}

func newStatefulDokku() *statefulDokku {
	return &statefulDokku{
		apps:          []string{"other-app"},
		mounts:        map[string][]string{"other-app": {"/srv/other:/data"}},
		postgresLinks: map[string][]string{},
		running:       map[string]bool{"other-app": true},
	}
}

func (s *statefulDokku) runner() *execx.FakeRunner {
	r := execx.NewFakeRunner()
	r.Handler = func(bin string, args ...string) (execx.Result, bool) {
		key := execx.Key(bin, args...)
		if s.failOnceKey != "" && key == s.failOnceKey && !s.failedOnce {
			s.failedOnce = true
			return execx.Result{ExitCode: 1, Stderr: "simulated transient failure", Err: errors.New("exit status 1")}, true
		}

		switch {
		case bin == "dokku" && len(args) == 1 && args[0] == "version":
			return execx.Result{Stdout: "dokku version 0.38.34\n"}, true
		case bin == "docker" && len(args) >= 1 && args[0] == "version":
			return execx.Result{Stdout: "27.5.1\n"}, true
		case bin == "docker" && len(args) >= 1 && args[0] == "info":
			return execx.Result{Stdout: `["name=apparmor"]` + "\n"}, true
		case bin == "docker" && len(args) >= 1 && args[0] == "ps":
			return execx.Result{Stdout: ""}, true
		case bin == "dokku" && len(args) == 1 && args[0] == "plugin:list":
			return execx.Result{Stdout: "  apps 0.38.34 enabled core\n  postgres 1.38.0 enabled pg\n"}, true
		case bin == "dokku" && len(args) == 1 && args[0] == "apps:list":
			return execx.Result{Stdout: "=====> My Apps\n" + strings.Join(s.apps, "\n") + "\n"}, true
		case bin == "dokku" && len(args) == 2 && args[0] == "apps:create":
			s.mutatingCalls = append(s.mutatingCalls, key)
			if !slices.Contains(s.apps, args[1]) {
				s.apps = append(s.apps, args[1])
			}
			return execx.Result{Stdout: "Creating " + args[1] + "...\n"}, true
		case bin == "dokku" && len(args) >= 2 && args[0] == "scheduler:report":
			return execx.Result{Stdout: "docker-local\n"}, true
		case bin == "dokku" && len(args) == 2 && args[0] == "storage:report":
			var parts []string
			for _, m := range s.mounts[args[1]] {
				parts = append(parts, "-v "+m)
			}
			return execx.Result{Stdout: "       Storage deploy mounts: " + strings.Join(parts, " ") + "\n"}, true
		case bin == "dokku" && len(args) == 3 && args[0] == "storage:mount":
			s.mutatingCalls = append(s.mutatingCalls, key)
			spec := args[2]
			if s.dropRO {
				spec = strings.TrimSuffix(spec, ":ro")
			}
			s.mounts[args[1]] = append(s.mounts[args[1]], spec)
			return execx.Result{Stdout: "Mounted\n"}, true
		case bin == "dokku" && len(args) == 2 && args[0] == "config:keys":
			return execx.Result{Stdout: "DATABASE_URL\n"}, true
		case bin == "dokku" && len(args) == 2 && args[0] == "ps:report":
			if s.running[args[1]] {
				return execx.Result{Stdout: "       Running: true\n       Processes: 1\n"}, true
			}
			return execx.Result{Stdout: "       Running: false\n       Processes: 0\n"}, true
		case bin == "dokku" && len(args) == 2 && args[0] == "ps:restart":
			s.mutatingCalls = append(s.mutatingCalls, key)
			return execx.Result{Stdout: "Restarted\n"}, true
		case bin == "dokku" && len(args) == 1 && args[0] == "postgres:list":
			return execx.Result{Stdout: "=====> Postgres services\n" + strings.Join(s.postgresServices, "\n") + "\n"}, true
		case bin == "dokku" && len(args) == 2 && args[0] == "postgres:create":
			s.mutatingCalls = append(s.mutatingCalls, key)
			s.postgresServices = append(s.postgresServices, args[1])
			return execx.Result{Stdout: "Created\n"}, true
		case bin == "dokku" && len(args) == 2 && args[0] == "postgres:app-links":
			return execx.Result{Stdout: strings.Join(s.postgresLinks[args[1]], "\n") + "\n"}, true
		case bin == "dokku" && len(args) >= 3 && args[0] == "postgres:link":
			s.mutatingCalls = append(s.mutatingCalls, key)
			s.postgresLinks[args[2]] = append(s.postgresLinks[args[2]], args[1])
			return execx.Result{Stdout: "Linked\n"}, true
		}
		return execx.Result{}, false
	}
	return r
}

func testProfile() profile.Profile {
	uid, gid := 10001, 10001
	return profile.Profile{
		APIVersion:         profile.APIVersionV1,
		App:                "aura-fixture",
		Scheduler:          "docker-local",
		CreateAppIfMissing: true,
		Runtime:            profile.RuntimeSpec{UID: &uid, GID: &gid},
		Storage: []profile.StorageSpec{
			{Name: "data", ContainerPath: "/app/data", Access: "rw", Mode: "0750"},
			{Name: "imports", ContainerPath: "/app/imports", Access: "ro", Mode: "0750"},
		},
		Postgres:           &profile.PostgresSpec{Service: "aura-fixture-db", Provision: true},
		RequiredConfigKeys: []string{"DATABASE_URL"},
		Processes:          []string{"web"},
		HealthPath:         "/healthz",
	}
}

func TestApplyIdempotentAndLeavesOtherAppUntouched(t *testing.T) {
	dk := newStatefulDokku()
	f := fsx.NewFakeFS()
	locker := &fsx.FakeLocker{}
	eng := &Engine{Runner: dk.runner(), FS: f, Locker: locker}
	prof := testProfile()

	// First apply provisions everything cleanly.
	res1 := eng.Run(context.Background(), prof, Options{})
	if res1.ExitCode != output.ExitOK || res1.Report.Status != "ok" {
		t.Fatalf("first apply failed: code=%d err=%s blockers=%+v", res1.ExitCode, res1.Report.Error, res1.Report.Blockers)
	}
	if len(res1.Report.Changes) != 7 {
		t.Fatalf("expected 7 applied changes, got %d", len(res1.Report.Changes))
	}
	if locker.Calls != 1 || locker.Locked {
		t.Fatalf("expected lock acquired and released once, got calls=%d locked=%v", locker.Calls, locker.Locked)
	}

	// Verify ownership/mode of managed dirs (rw -> 10001:10001, ro -> 0:10001).
	dataStat := f.Lstat("/var/lib/aura-deploy/apps/aura-fixture/data")
	if dataStat.UID != 10001 || dataStat.GID != 10001 || dataStat.Mode != 0o750 {
		t.Errorf("unexpected data dir stat: %+v", dataStat)
	}
	impStat := f.Lstat("/var/lib/aura-deploy/apps/aura-fixture/imports")
	if impStat.UID != 0 || impStat.GID != 10001 || impStat.Mode != 0o750 {
		t.Errorf("unexpected imports dir stat: %+v", impStat)
	}

	// Verify unrelated app untouched.
	if !slices.Contains(dk.apps, "other-app") || len(dk.mounts["other-app"]) != 1 || dk.mounts["other-app"][0] != "/srv/other:/data" {
		t.Errorf("unrelated app was modified: apps=%v mounts=%v", dk.apps, dk.mounts["other-app"])
	}

	// Second apply must perform ZERO writes and ZERO Dokku mutations and NO restart.
	f.WriteOps = nil
	dk.mutatingCalls = nil
	res2 := eng.Run(context.Background(), prof, Options{AllowRestart: true})
	if res2.ExitCode != output.ExitOK || res2.Report.Status != "ok" {
		t.Fatalf("second apply failed: code=%d err=%s", res2.ExitCode, res2.Report.Error)
	}
	if len(res2.Report.Changes) != 0 {
		t.Errorf("expected 0 changes on second apply, got %+v", res2.Report.Changes)
	}
	if len(f.WriteOps) != 0 {
		t.Errorf("expected 0 filesystem writes on second apply, got %v", f.WriteOps)
	}
	if len(dk.mutatingCalls) != 0 {
		t.Errorf("expected 0 Dokku mutation calls on second apply, got %v", dk.mutatingCalls)
	}
	if res2.Restarted {
		t.Errorf("expected no restart on second apply")
	}
}

func TestApplyHalfwayFailureConvergesOnRerun(t *testing.T) {
	dk := newStatefulDokku()
	dk.failOnceKey = "dokku storage:mount aura-fixture /var/lib/aura-deploy/apps/aura-fixture/imports:/app/imports:ro"
	f := fsx.NewFakeFS()
	eng := &Engine{Runner: dk.runner(), FS: f, Locker: &fsx.FakeLocker{}}
	prof := testProfile()

	res1 := eng.Run(context.Background(), prof, Options{})
	if res1.ExitCode != output.ExitError {
		t.Fatalf("expected exit 1 on halfway failure, got %d", res1.ExitCode)
	}

	// Rerun must converge cleanly and finish only the remaining steps.
	res2 := eng.Run(context.Background(), prof, Options{})
	if res2.ExitCode != output.ExitOK {
		t.Fatalf("expected convergence on rerun, got code=%d err=%s", res2.ExitCode, res2.Report.Error)
	}
	if len(res2.Report.Changes) != 3 { // mount imports, create_postgres, link_postgres
		t.Errorf("expected 3 remaining changes on convergence rerun, got %d: %+v", len(res2.Report.Changes), res2.Report.Changes)
	}
}

func TestApplyRefusesSilentRODowngrade(t *testing.T) {
	dk := newStatefulDokku()
	dk.dropRO = true
	eng := &Engine{Runner: dk.runner(), FS: fsx.NewFakeFS(), Locker: &fsx.FakeLocker{}}
	res := eng.Run(context.Background(), testProfile(), Options{})
	if res.ExitCode != output.ExitError || !strings.Contains(res.Report.Error, "refusing silent downgrade") {
		t.Fatalf("expected RO downgrade verification failure, got code=%d err=%q", res.ExitCode, res.Report.Error)
	}
}

func TestApplyRestartFlagPolicy(t *testing.T) {
	dk := newStatefulDokku()
	dk.apps = append(dk.apps, "aura-fixture")
	dk.running["aura-fixture"] = true
	dk.postgresServices = []string{"aura-fixture-db"}
	dk.postgresLinks["aura-fixture"] = []string{"aura-fixture-db"}

	f := fsx.NewFakeFS()
	f.Entries["/var/lib/aura-deploy/apps/aura-fixture/data"] = fsx.StatInfo{Presence: fsx.PresencePresent, IsDir: true, UID: 10001, GID: 10001, Mode: 0o750}
	f.Entries["/var/lib/aura-deploy/apps/aura-fixture/imports"] = fsx.StatInfo{Presence: fsx.PresencePresent, IsDir: true, UID: 0, GID: 10001, Mode: 0o750}

	eng := &Engine{Runner: dk.runner(), FS: f, Locker: &fsx.FakeLocker{}}

	// Mount only data first without --allow-restart.
	p1 := testProfile()
	p1.Storage = p1.Storage[:1]
	res := eng.Run(context.Background(), p1, Options{AllowRestart: false})
	if res.ExitCode != output.ExitOK || res.Restarted {
		t.Fatalf("expected ok without restart, got code=%d restarted=%v err=%s", res.ExitCode, res.Restarted, res.Report.Error)
	}
	if slices.Contains(dk.mutatingCalls, "dokku ps:restart aura-fixture") {
		t.Fatalf("unexpected restart when --allow-restart=false")
	}

	// Now mount imports with --allow-restart=true -> restarts exactly once.
	p2 := testProfile()
	res2 := eng.Run(context.Background(), p2, Options{AllowRestart: true})
	if res2.ExitCode != output.ExitOK || !res2.Restarted {
		t.Fatalf("expected ok with restart, got code=%d restarted=%v err=%s", res2.ExitCode, res2.Restarted, res2.Report.Error)
	}
	restarts := 0
	for _, c := range dk.mutatingCalls {
		if c == "dokku ps:restart aura-fixture" {
			restarts++
		}
	}
	if restarts != 1 {
		t.Fatalf("expected exactly 1 restart, got %d", restarts)
	}
}
