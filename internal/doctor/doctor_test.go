package doctor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
	"github.com/crushthenet/aura-deploy/internal/profile"
	"github.com/crushthenet/aura-deploy/internal/s3store"
)

func doctorProfile() profile.Profile {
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
		Postgres:           &profile.PostgresSpec{Service: "aura-fixture-db", Provision: false},
		RequiredConfigKeys: []string{"DATABASE_URL"},
		Processes:          []string{"web"},
		HealthPath:         "/healthz",
	}
}

func healthyDoctorEnv() (*execx.FakeRunner, *fsx.FakeFS) {
	r := execx.NewFakeRunner()
	r.Stub("dokku", []string{"version"}, execx.Result{Stdout: "dokku version 0.38.34\n"})
	r.Stub("docker", []string{"version", "--format", "{{.Server.Version}}"}, execx.Result{Stdout: "27.5.1\n"})
	r.Stub("docker", []string{"info", "--format", "{{json .SecurityOptions}}"}, execx.Result{Stdout: `["name=apparmor"]` + "\n"})
	r.Stub("dokku", []string{"plugin:list"}, execx.Result{Stdout: "  apps 0.38.34 enabled core\n  postgres 1.38.0 enabled pg\n"})
	r.Stub("dokku", []string{"apps:list"}, execx.Result{Stdout: "=====> My Apps\naura-fixture\n"})
	r.Stub("dokku", []string{"scheduler:report", "aura-fixture", "--scheduler-computed-selected"}, execx.Result{Stdout: "docker-local\n"})
	r.Stub("dokku", []string{"storage:report", "aura-fixture"}, execx.Result{
		Stdout: "       Storage deploy mounts: -v /var/lib/aura-deploy/apps/aura-fixture/data:/app/data -v /var/lib/aura-deploy/apps/aura-fixture/imports:/app/imports:ro\n",
	})
	r.Stub("dokku", []string{"config:keys", "aura-fixture"}, execx.Result{Stdout: "DATABASE_URL\n"})
	r.Stub("dokku", []string{"ps:report", "aura-fixture"}, execx.Result{Stdout: "       Running: true\n       Processes: 1\n"})
	r.Stub("dokku", []string{"postgres:list"}, execx.Result{Stdout: "aura-fixture-db\n"})
	r.Stub("dokku", []string{"postgres:app-links", "aura-fixture"}, execx.Result{Stdout: "aura-fixture-db\n"})
	r.Stub("docker", []string{"ps", "--filter", "label=com.dokku.app-name=aura-fixture", "--format", "{{.ID}}\t{{.Label \"com.dokku.process-type\"}}"}, execx.Result{
		Stdout: "abc123def456\tweb\n",
	})
	r.Stub("docker", []string{"inspect", "--format", "{{json .Config.User}}\n{{json .Mounts}}", "abc123def456"}, execx.Result{
		Stdout: "\"10001:10001\"\n[{\"Source\":\"/var/lib/aura-deploy/apps/aura-fixture/data\",\"Destination\":\"/app/data\",\"RW\":true},{\"Source\":\"/var/lib/aura-deploy/apps/aura-fixture/imports\",\"Destination\":\"/app/imports\",\"RW\":false}]\n",
	})

	f := fsx.NewFakeFS()
	f.Entries["/var/lib/aura-deploy/apps/aura-fixture/data"] = fsx.StatInfo{Presence: fsx.PresencePresent, IsDir: true, UID: 10001, GID: 10001, Mode: 0o750}
	f.Entries["/var/lib/aura-deploy/apps/aura-fixture/imports"] = fsx.StatInfo{Presence: fsx.PresencePresent, IsDir: true, UID: 0, GID: 10001, Mode: 0o750}
	return r, f
}

func TestDoctorHealthyWithWriteProbe(t *testing.T) {
	r, f := healthyDoctorEnv()
	// Writable mount succeeds touch & rm as 10001:10001.
	r.Stub("docker", []string{"exec", "-u", "10001:10001", "abc123def456", "touch", "/app/data/.aura-probe"}, execx.Result{})
	r.Stub("docker", []string{"exec", "-u", "10001:10001", "abc123def456", "rm", "-f", "/app/data/.aura-probe"}, execx.Result{})
	// Read-only mount rejects touch as 10001:10001.
	r.Stub("docker", []string{"exec", "-u", "10001:10001", "abc123def456", "touch", "/app/imports/.aura-probe"}, execx.Result{
		ExitCode: 1, Stderr: "touch: /app/imports/.aura-probe: Read-only file system\n", Err: errors.New("exit status 1"),
	})

	eng := &Engine{Runner: r, FS: f}
	res := eng.Run(context.Background(), doctorProfile(), Options{
		ProbeWrite:    true,
		ProbeNameFunc: func() string { return ".aura-probe" },
	})
	if res.ExitCode != output.ExitOK || res.Report.Status != "ok" {
		t.Fatalf("expected healthy doctor exit 0, got code=%d checks=%+v", res.ExitCode, res.Report.Checks)
	}
}

func TestDoctorFailsIfReadOnlyMountAllowsWrite(t *testing.T) {
	r, f := healthyDoctorEnv()
	r.Stub("docker", []string{"exec", "-u", "10001:10001", "abc123def456", "touch", "/app/data/.aura-probe"}, execx.Result{})
	r.Stub("docker", []string{"exec", "-u", "10001:10001", "abc123def456", "rm", "-f", "/app/data/.aura-probe"}, execx.Result{})
	// Read-only mount unexpectedly allows write!
	r.Stub("docker", []string{"exec", "-u", "10001:10001", "abc123def456", "touch", "/app/imports/.aura-probe"}, execx.Result{})
	r.Stub("docker", []string{"exec", "-u", "10001:10001", "abc123def456", "rm", "-f", "/app/imports/.aura-probe"}, execx.Result{})

	eng := &Engine{Runner: r, FS: f}
	res := eng.Run(context.Background(), doctorProfile(), Options{
		ProbeWrite:    true,
		ProbeNameFunc: func() string { return ".aura-probe" },
	})
	if res.ExitCode != output.ExitDrift || res.Report.Status != "fail" {
		t.Fatalf("expected exit 2 when ro mount allows write, got code=%d status=%s", res.ExitCode, res.Report.Status)
	}
}

func TestDoctorFailsOnMissingRequiredConfigKey(t *testing.T) {
	r, f := healthyDoctorEnv()
	r.Stub("dokku", []string{"config:keys", "aura-fixture"}, execx.Result{Stdout: ""})

	eng := &Engine{Runner: r, FS: f}
	res := eng.Run(context.Background(), doctorProfile(), Options{})
	if res.ExitCode != output.ExitDrift || res.Report.Status != "fail" {
		t.Fatalf("expected exit 2 when required config key is missing, got code=%d status=%s", res.ExitCode, res.Report.Status)
	}
}

func TestDoctorS3BackupChecks(t *testing.T) {
	prof := doctorProfile()
	prof.Backup = &profile.BackupSpec{
		IncludeStorage: []string{"data"},
		MaxAgeHours:    24,
		S3: &profile.S3BackupSpec{
			Bucket:   "my-backups",
			Prefix:   "prod-01/aura-fixture",
			Endpoint: "https://nyc3.digitaloceanspaces.com",
			Region:   "nyc3",
		},
	}

	t.Run("passes with 0600 s3.env and fresh remote backup", func(t *testing.T) {
		r, f := healthyDoctorEnv()
		envFS := fsx.NewFakeFS()
		envFS.Entries["/etc/aura-deploy/s3.env"] = fsx.StatInfo{Presence: fsx.PresencePresent, Mode: 0o600, UID: 0}
		mockS3 := s3store.NewMockStore()
		mockS3.Objects["my-backups/prod-01/aura-fixture/aura-fixture-latest.enc"] = s3store.MockObject{
			Data: []byte("encrypted"), LastModified: time.Now().UTC().Add(-2 * time.Hour),
		}

		eng := &Engine{Runner: r, FS: f, EnvFS: envFS, GetEUID: func() int { return 0 }, StateDir: t.TempDir(), S3Store: mockS3}
		res := eng.Run(context.Background(), prof, Options{})
		if res.ExitCode != output.ExitOK {
			t.Fatalf("expected exit 0, got %d checks=%+v", res.ExitCode, res.Report.Checks)
		}
	})

	t.Run("fails on unsafe 0644 s3.env and stale remote backup", func(t *testing.T) {
		r, f := healthyDoctorEnv()
		envFS := fsx.NewFakeFS()
		envFS.Entries["/etc/aura-deploy/s3.env"] = fsx.StatInfo{Presence: fsx.PresencePresent, Mode: 0o644, UID: 0}
		mockS3 := s3store.NewMockStore()
		mockS3.Objects["my-backups/prod-01/aura-fixture/aura-fixture-old.enc"] = s3store.MockObject{
			Data: []byte("encrypted"), LastModified: time.Now().UTC().Add(-72 * time.Hour),
		}

		eng := &Engine{Runner: r, FS: f, EnvFS: envFS, GetEUID: func() int { return 0 }, StateDir: t.TempDir(), S3Store: mockS3}
		res := eng.Run(context.Background(), prof, Options{})
		if res.ExitCode != output.ExitDrift || res.Report.Status != "fail" {
			t.Fatalf("expected exit 2 on unsafe s3.env + stale backup, got code=%d status=%s", res.ExitCode, res.Report.Status)
		}
	})
}
