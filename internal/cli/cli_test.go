package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
)

func writeTempProfile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "profile.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp profile: %v", err)
	}
	return p
}

func baseFixtureYAML(provisionPG bool) string {
	prov := "false"
	if provisionPG {
		prov = "true"
	}
	return `apiVersion: aura-deploy/v1
app: aura-fixture
scheduler: docker-local
createAppIfMissing: true
runtime:
  uid: 10001
  gid: 10001
storage:
  - name: data
    containerPath: /app/data
    access: rw
    mode: "0750"
  - name: imports
    containerPath: /app/imports
    access: ro
    mode: "0750"
postgres:
  service: aura-fixture-db
  provision: ` + prov + `
requiredConfigKeys:
  - DATABASE_URL
processes:
  - web
healthPath: /healthz
`
}

func stubBaseHealthyHost(r *execx.FakeRunner) {
	r.Stub("dokku", []string{"version"}, execx.Result{Stdout: "dokku version 0.38.34\n"})
	r.Stub("docker", []string{"version", "--format", "{{.Server.Version}}"}, execx.Result{Stdout: "27.5.1\n"})
	r.Stub("docker", []string{"info", "--format", "{{json .SecurityOptions}}"}, execx.Result{Stdout: `["name=apparmor","name=seccomp,profile=builtin"]` + "\n"})
	r.Stub("dokku", []string{"plugin:list"}, execx.Result{Stdout: "  apps 0.38.34 enabled dokku core apps plugin\n  postgres 1.38.0 enabled dokku postgres service plugin\n"})
}

func TestPlanCleanHost(t *testing.T) {
	r := execx.NewFakeRunner()
	stubBaseHealthyHost(r)
	r.Stub("dokku", []string{"apps:list"}, execx.Result{Stdout: "=====> My Apps\nother-app\n"})
	r.Stub("dokku", []string{"scheduler:report", "--global", "--scheduler-computed-selected"}, execx.Result{Stdout: "docker-local\n"})
	r.Stub("dokku", []string{"postgres:list"}, execx.Result{Stdout: "=====> Postgres services\n"})

	var out, errBuf bytes.Buffer
	app := &App{Runner: r, FS: fsx.NewFakeFS(), Stdout: &out, Stderr: &errBuf}

	profPath := writeTempProfile(t, baseFixtureYAML(true))
	code := app.Run(context.Background(), []string{"plan", "--file", profPath, "--json"})
	if code != output.ExitDrift {
		t.Fatalf("expected exit %d (drift), got %d (stderr=%s, stdout=%s)", output.ExitDrift, code, errBuf.String(), out.String())
	}

	var rep output.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal json: %v\nraw: %s", err, out.String())
	}
	if rep.SchemaVersion != output.SchemaVersion {
		t.Errorf("unexpected schema_version %q", rep.SchemaVersion)
	}
	if rep.Status != "drift" {
		t.Errorf("expected status drift, got %q", rep.Status)
	}
	if len(rep.Blockers) != 0 {
		t.Errorf("expected 0 blockers on clean host with provision=true, got %+v", rep.Blockers)
	}
	// Expect: create_app, create_dir(data), mount_storage(data), create_dir(imports), mount_storage(imports), create_postgres, link_postgres = 7 changes.
	if len(rep.Changes) != 7 {
		t.Errorf("expected 7 ordered changes, got %d: %+v", len(rep.Changes), rep.Changes)
	}
}

func TestPlanMatchingHost(t *testing.T) {
	r := execx.NewFakeRunner()
	stubBaseHealthyHost(r)
	r.Stub("dokku", []string{"apps:list"}, execx.Result{Stdout: "=====> My Apps\naura-fixture\n"})
	r.Stub("dokku", []string{"scheduler:report", "aura-fixture", "--scheduler-computed-selected"}, execx.Result{Stdout: "docker-local\n"})
	r.Stub("dokku", []string{"storage:report", "aura-fixture"}, execx.Result{
		Stdout: "       Storage deploy mounts:         -v /var/lib/aura-deploy/apps/aura-fixture/data:/app/data -v /var/lib/aura-deploy/apps/aura-fixture/imports:/app/imports:ro\n",
	})
	r.Stub("dokku", []string{"config:keys", "aura-fixture"}, execx.Result{Stdout: "DATABASE_URL\n"})
	r.Stub("dokku", []string{"ps:report", "aura-fixture"}, execx.Result{Stdout: "       Running: true\n       Processes: 1\n"})
	r.Stub("dokku", []string{"postgres:list"}, execx.Result{Stdout: "=====> Postgres services\naura-fixture-db\n"})
	r.Stub("dokku", []string{"postgres:app-links", "aura-fixture"}, execx.Result{Stdout: "aura-fixture-db\n"})
	r.Stub("docker", []string{"ps", "--filter", "label=com.dokku.app-name=aura-fixture", "--format", "{{.ID}}\t{{.Label \"com.dokku.process-type\"}}"}, execx.Result{Stdout: ""})

	f := fsx.NewFakeFS()
	f.Entries["/var/lib/aura-deploy/apps/aura-fixture/data"] = fsx.StatInfo{
		Presence: fsx.PresencePresent, IsDir: true, Mode: 0o750, UID: 10001, GID: 10001,
	}
	f.Entries["/var/lib/aura-deploy/apps/aura-fixture/imports"] = fsx.StatInfo{
		Presence: fsx.PresencePresent, IsDir: true, Mode: 0o750, UID: 0, GID: 10001,
	}

	var out, errBuf bytes.Buffer
	app := &App{Runner: r, FS: f, Stdout: &out, Stderr: &errBuf}
	profPath := writeTempProfile(t, baseFixtureYAML(false))

	code := app.Run(context.Background(), []string{"plan", "--file", profPath, "--json"})
	if code != output.ExitOK {
		t.Fatalf("expected exit 0, got %d: %s", code, out.String())
	}
	var rep output.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rep.Status != "ok" || len(rep.Changes) != 0 || len(rep.Blockers) != 0 {
		t.Fatalf("expected matching ok report, got status=%s changes=%d blockers=%d", rep.Status, len(rep.Changes), len(rep.Blockers))
	}
}

func TestPlanDriftedHostBlockers(t *testing.T) {
	r := execx.NewFakeRunner()
	stubBaseHealthyHost(r)
	r.Stub("dokku", []string{"apps:list"}, execx.Result{Stdout: "=====> My Apps\naura-fixture\n"})
	r.Stub("dokku", []string{"scheduler:report", "aura-fixture", "--scheduler-computed-selected"}, execx.Result{Stdout: "docker-local\n"})
	// Conflicting existing host path for /app/imports and rw instead of ro or wrong path.
	r.Stub("dokku", []string{"storage:report", "aura-fixture"}, execx.Result{
		Stdout: "       Storage deploy mounts:         -v /var/lib/aura-deploy/apps/aura-fixture/data:/app/data -v /var/lib/dokku/data/strix-results:/app/imports:ro\n",
	})
	r.Stub("dokku", []string{"config:keys", "aura-fixture"}, execx.Result{Stdout: ""})
	r.Stub("dokku", []string{"ps:report", "aura-fixture"}, execx.Result{Stdout: "       Running: false\n"})
	r.Stub("dokku", []string{"postgres:list"}, execx.Result{Stdout: "=====> Postgres services\nother-db\n"})
	r.Stub("dokku", []string{"postgres:app-links", "aura-fixture"}, execx.Result{Stdout: "other-db\n"})
	r.Stub("docker", []string{"ps", "--filter", "label=com.dokku.app-name=aura-fixture", "--format", "{{.ID}}\t{{.Label \"com.dokku.process-type\"}}"}, execx.Result{Stdout: ""})

	f := fsx.NewFakeFS()
	// Ownership mismatch on existing data dir -> must block, never auto-chown.
	f.Entries["/var/lib/aura-deploy/apps/aura-fixture/data"] = fsx.StatInfo{
		Presence: fsx.PresencePresent, IsDir: true, Mode: 0o750, UID: 1001, GID: 1001,
	}

	var out bytes.Buffer
	app := &App{Runner: r, FS: f, Stdout: &out, Stderr: &bytes.Buffer{}}
	profPath := writeTempProfile(t, baseFixtureYAML(false))

	code := app.Run(context.Background(), []string{"plan", "--file", profPath, "--json"})
	if code != output.ExitDrift {
		t.Fatalf("expected exit 2 (blocked), got %d", code)
	}
	var rep output.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rep.Status != "blocked" {
		t.Fatalf("expected status blocked, got %q", rep.Status)
	}
	codes := map[string]bool{}
	for _, b := range rep.Blockers {
		codes[b.Code] = true
	}
	for _, want := range []string{"STORAGE_OWNERSHIP_MISMATCH", "STORAGE_MOUNT_CONFLICT", "POSTGRES_DIFFERENT_SERVICE_LINKED"} {
		if !codes[want] {
			t.Errorf("expected blocker %s, got %+v", want, rep.Blockers)
		}
	}
}

func TestPermissionDeniedDistinguished(t *testing.T) {
	r := execx.NewFakeRunner()
	r.Stub("dokku", []string{"version"}, execx.Result{ExitCode: 1, Stderr: "Permission denied\n", Err: errors.New("exit status 1")})
	r.Stub("docker", []string{"version", "--format", "{{.Server.Version}}"}, execx.Result{ExitCode: 1, Stderr: "Got permission denied while trying to connect to the Docker daemon socket\n", Err: errors.New("exit status 1")})

	f := fsx.NewFakeFS()
	f.Entries["/var/lib/aura-deploy/apps/aura-fixture/data"] = fsx.StatInfo{
		Presence: fsx.PresencePermissionDenied, Err: "lstat: permission denied",
	}

	var out bytes.Buffer
	app := &App{Runner: r, FS: f, Stdout: &out, Stderr: &bytes.Buffer{}}
	profPath := writeTempProfile(t, baseFixtureYAML(false))

	// Inspect should succeed (exit 0) and report permission_denied accurately.
	code := app.Run(context.Background(), []string{"inspect", "--file", profPath, "--json"})
	if code != output.ExitOK {
		t.Fatalf("inspect expected exit 0, got %d", code)
	}
	var rep output.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal inspect: %v", err)
	}
	if rep.Observed.DokkuPresence != fsx.PresencePermissionDenied {
		t.Errorf("expected dokku permission_denied, got %s", rep.Observed.DokkuPresence)
	}
	if rep.Observed.DockerPresence != fsx.PresencePermissionDenied {
		t.Errorf("expected docker permission_denied, got %s", rep.Observed.DockerPresence)
	}
	if rep.Observed.Directories["/var/lib/aura-deploy/apps/aura-fixture/data"].Presence != fsx.PresencePermissionDenied {
		t.Errorf("expected dir permission_denied, got %+v", rep.Observed.Directories)
	}
}

func TestUnsupportedVersionAndUsernsBlock(t *testing.T) {
	r := execx.NewFakeRunner()
	r.Stub("dokku", []string{"version"}, execx.Result{Stdout: "dokku version 0.27.5\n"})
	r.Stub("docker", []string{"version", "--format", "{{.Server.Version}}"}, execx.Result{Stdout: "24.0.0\n"})
	r.Stub("docker", []string{"info", "--format", "{{json .SecurityOptions}}"}, execx.Result{Stdout: `["name=userns"]` + "\n"})
	r.Stub("dokku", []string{"apps:list"}, execx.Result{Stdout: "=====> My Apps\n"})
	r.Stub("dokku", []string{"scheduler:report", "--global", "--scheduler-computed-selected"}, execx.Result{Stdout: "k3s\n"})
	r.Stub("dokku", []string{"plugin:list"}, execx.Result{Stdout: "  apps 0.27.5 enabled dokku core apps plugin\n"})

	var out bytes.Buffer
	app := &App{Runner: r, FS: fsx.NewFakeFS(), Stdout: &out, Stderr: &bytes.Buffer{}}
	profPath := writeTempProfile(t, baseFixtureYAML(false))

	code := app.Run(context.Background(), []string{"plan", "--file", profPath, "--json"})
	if code != output.ExitDrift {
		t.Fatalf("expected exit 2, got %d", code)
	}
	var rep output.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	codes := map[string]bool{}
	for _, b := range rep.Blockers {
		codes[b.Code] = true
	}
	for _, want := range []string{"DOKKU_VERSION_UNSUPPORTED", "DOCKER_USERNS_REMAP", "SCHEDULER_MISMATCH", "POSTGRES_PLUGIN_MISSING"} {
		if !codes[want] {
			t.Errorf("expected blocker %s, got %+v", want, rep.Blockers)
		}
	}
}

func TestNoPlaceholderSuccessForFutureCommands(t *testing.T) {
	for _, cmd := range []string{"backup", "restore", "verify-backup"} {
		var out, errBuf bytes.Buffer
		app := &App{Runner: execx.NewFakeRunner(), FS: fsx.NewFakeFS(), Stdout: &out, Stderr: &errBuf}
		code := app.Run(context.Background(), []string{cmd, "--json"})
		if code != output.ExitError {
			t.Errorf("%s: expected exit 1, got %d", cmd, code)
		}
		if !strings.Contains(out.String(), `"status": "error"`) {
			t.Errorf("%s: expected error status in JSON, got %s", cmd, out.String())
		}
	}
}
