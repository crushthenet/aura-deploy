package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
)

func TestInspectorAdoptionProfileScenarios(t *testing.T) {
	profPath := filepath.Join("..", "..", "examples", "aura-inspector.yaml")

	t.Run("legacy VPS mount conflict, wrong UID, and missing postgres plugin all block cleanly", func(t *testing.T) {
		r := execx.NewFakeRunner()
		r.Stub("dokku", []string{"version"}, execx.Result{Stdout: "dokku version 0.38.34\n"})
		r.Stub("docker", []string{"version", "--format", "{{.Server.Version}}"}, execx.Result{Stdout: "29.10.2\n"})
		r.Stub("docker", []string{"info", "--format", "{{json .SecurityOptions}}"}, execx.Result{Stdout: `["name=apparmor"]` + "\n"})
		r.Stub("dokku", []string{"apps:list"}, execx.Result{Stdout: "=====> My Apps\naura-inspector\n"})
		r.Stub("dokku", []string{"scheduler:report", "aura-inspector", "--scheduler-computed-selected"}, execx.Result{Stdout: "docker-local\n"})
		r.Stub("dokku", []string{"plugin:list"}, execx.Result{Stdout: "  apps 0.38.34 enabled core\n"})
		r.Stub("dokku", []string{"storage:report", "aura-inspector"}, execx.Result{
			Stdout: "       Storage deploy mounts: -v /var/lib/dokku/data/strix-results:/app/strix-reports:ro\n",
		})
		r.Stub("dokku", []string{"config:keys", "aura-inspector"}, execx.Result{Stdout: "DATABASE_URL\nAURA_ADMIN_PASSWORD_HASH\n"})
		r.Stub("dokku", []string{"ps:report", "aura-inspector"}, execx.Result{Stdout: "       Running: true\n       Processes: 1\n"})
		r.Stub("docker", []string{"ps", "--filter", "label=com.dokku.app-name=aura-inspector", "--format", "{{.ID}}\t{{.Label \"com.dokku.process-type\"}}"}, execx.Result{Stdout: ""})

		f := fsx.NewFakeFS()
		// Wrong UID (e.g. old dynamic Alpine UID 100:101 instead of pinned 10001:10001).
		f.Entries["/var/lib/aura-deploy/apps/aura-inspector/data"] = fsx.StatInfo{
			Presence: fsx.PresencePresent, IsDir: true, Mode: 0o750, UID: 100, GID: 101,
		}

		var out bytes.Buffer
		app := &App{Runner: r, FS: f, Stdout: &out, Stderr: &bytes.Buffer{}}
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
		for _, want := range []string{"STORAGE_OWNERSHIP_MISMATCH", "STORAGE_MOUNT_CONFLICT", "POSTGRES_PLUGIN_MISSING"} {
			if !codes[want] {
				t.Errorf("expected blocker %s, got %+v", want, rep.Blockers)
			}
		}
	})

	t.Run("secret redaction in human and JSON modes", func(t *testing.T) {
		r := execx.NewFakeRunner()
		r.Stub("dokku", []string{"version"}, execx.Result{
			ExitCode: 1,
			Stderr:   "fatal: DATABASE_URL=postgres://aura:topsecret99@db.internal:5432/prod OPENROUTER_API_KEY=sk-or-v1-supersecretkey12345\n",
			Err:      errors.New("exit status 1"),
		})
		r.Stub("docker", []string{"version", "--format", "{{.Server.Version}}"}, execx.Result{Stdout: "29.10.2\n"})
		r.Stub("docker", []string{"info", "--format", "{{json .SecurityOptions}}"}, execx.Result{Stdout: `["name=apparmor"]` + "\n"})

		for _, args := range [][]string{
			{"plan", "--file", profPath, "--json"},
			{"plan", "--file", profPath},
		} {
			var out, errBuf bytes.Buffer
			app := &App{Runner: r, FS: fsx.NewFakeFS(), Stdout: &out, Stderr: &errBuf}
			_ = app.Run(context.Background(), args)
			combined := out.String() + errBuf.String()
			for _, secret := range []string{"topsecret99", "sk-or-v1-supersecretkey12345"} {
				if strings.Contains(combined, secret) {
					t.Errorf("args=%v leaked secret %q in output:\n%s", args, secret, combined)
				}
			}
		}
	})
}
