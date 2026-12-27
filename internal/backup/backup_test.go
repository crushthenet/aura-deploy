package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
	"github.com/crushthenet/aura-deploy/internal/profile"
)

func testBackupProfile() profile.Profile {
	uid, gid := 10001, 10001
	return profile.Profile{
		APIVersion: profile.APIVersionV1,
		App:        "aura-fixture",
		Scheduler:  "docker-local",
		Runtime:    profile.RuntimeSpec{UID: &uid, GID: &gid},
		Storage: []profile.StorageSpec{
			{Name: "data", ContainerPath: "/app/data", Access: "rw", Mode: "0750"},
			{Name: "imports", ContainerPath: "/app/imports", Access: "ro", Mode: "0750"},
		},
		Postgres:  &profile.PostgresSpec{Service: "aura-fixture-db"},
		Processes: []string{"web"},
		Backup:    &profile.BackupSpec{IncludeStorage: []string{"data"}, MaxAgeHours: 24},
	}
}

func makeKeyFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "recovery.key")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return p
}

func stubRunningHost() *execx.FakeRunner {
	r := execx.NewFakeRunner()
	r.Stub("dokku", []string{"version"}, execx.Result{Stdout: "dokku version 0.38.34\n"})
	r.Stub("docker", []string{"version", "--format", "{{.Server.Version}}"}, execx.Result{Stdout: "29.10.2\n"})
	r.Stub("docker", []string{"info", "--format", "{{json .SecurityOptions}}"}, execx.Result{Stdout: `["name=apparmor"]` + "\n"})
	r.Stub("dokku", []string{"plugin:list"}, execx.Result{Stdout: "  postgres 2.8.0 enabled pg\n"})
	r.Stub("dokku", []string{"apps:list"}, execx.Result{Stdout: "aura-fixture\n"})
	r.Stub("dokku", []string{"scheduler:report", "aura-fixture", "--scheduler-computed-selected"}, execx.Result{Stdout: "docker-local\n"})
	r.Stub("dokku", []string{"storage:report", "aura-fixture"}, execx.Result{Stdout: ""})
	r.Stub("dokku", []string{"config:keys", "aura-fixture"}, execx.Result{Stdout: "DATABASE_URL\n"})
	r.Stub("dokku", []string{"ps:report", "aura-fixture"}, execx.Result{Stdout: "       Running: true\n       Processes: 1\n"})
	r.Stub("dokku", []string{"postgres:list"}, execx.Result{Stdout: "aura-fixture-db\n"})
	r.Stub("dokku", []string{"postgres:app-links", "aura-fixture"}, execx.Result{Stdout: "aura-fixture-db\n"})
	r.Stub("docker", []string{"ps", "--filter", "label=com.dokku.app-name=aura-fixture", "--format", "{{.ID}}\t{{.Label \"com.dokku.process-type\"}}"}, execx.Result{Stdout: ""})
	r.Stub("dokku", []string{"ps:stop", "aura-fixture"}, execx.Result{Stdout: "Stopped\n"})
	r.Stub("dokku", []string{"ps:start", "aura-fixture"}, execx.Result{Stdout: "Started\n"})
	return r
}

func TestBackupVerifyAndRestoreRoundTrip(t *testing.T) {
	srcRoot := t.TempDir()
	dstRoot := t.TempDir()
	stateDir := t.TempDir()
	prof := testBackupProfile()

	// Seed source data dir with persistent evidence + excluded tmp/raw files.
	srcData := filepath.Join(srcRoot, prof.App, "data")
	if err := os.MkdirAll(filepath.Join(srcData, "reviews", "rev_01"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcData, "tmp"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcData, "reviews", "rev_01", "summary.md"), []byte("# Evidence OK\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcData, "tmp", "ephemeral.txt"), []byte("ignore me"), 0o640); err != nil {
		t.Fatal(err)
	}

	keyFile := makeKeyFile(t, "0123456789abcdef0123456789abcdef")
	archivePath := filepath.Join(t.TempDir(), "aura-fixture.tar.gz.enc")
	pgDump := []byte("-- PostgreSQL database dump\nCREATE TABLE findings (id int);\nINSERT INTO findings VALUES (42);\n")

	r := stubRunningHost()
	eng := &Engine{
		Runner:           r,
		FS:               fsx.NewFakeFS(),
		StateDir:         stateDir,
		HostRootOverride: srcRoot,
		PGExportFunc:     func(_ context.Context, _ string) ([]byte, error) { return pgDump, nil },
	}

	// 1. Backup
	bRes := eng.Backup(context.Background(), prof, BackupOptions{OutputPath: archivePath, KeyFile: keyFile})
	if bRes.ExitCode != output.ExitOK || bRes.Report.Status != "ok" {
		t.Fatalf("backup failed: code=%d err=%s", bRes.ExitCode, bRes.Report.Error)
	}
	// Verify app was stopped then resumed.
	var cmds []string
	for _, c := range r.Calls {
		cmds = append(cmds, execx.Key(c.Bin, c.Args...))
	}
	if !slices.Contains(cmds, "dokku ps:stop aura-fixture") || !slices.Contains(cmds, "dokku ps:start aura-fixture") {
		t.Fatalf("expected ps:stop and ps:start during backup, got calls=%v", cmds)
	}

	// 2. Verify-backup (valid)
	vRes := eng.Verify(context.Background(), prof, VerifyOptions{ArchivePath: archivePath, KeyFile: keyFile})
	if vRes.ExitCode != output.ExitOK || vRes.Report.Status != "ok" {
		t.Fatalf("verify-backup failed: code=%d checks=%+v", vRes.ExitCode, vRes.Report.Checks)
	}

	// 3. Verify-backup fails on stale archive (> 24h)
	staleRes := eng.Verify(context.Background(), prof, VerifyOptions{
		ArchivePath: archivePath,
		KeyFile:     keyFile,
		Now:         func() time.Time { return time.Now().UTC().Add(48 * time.Hour) },
	})
	if staleRes.ExitCode != output.ExitDrift {
		t.Fatalf("expected stale archive to fail verify-backup with exit 2, got %d", staleRes.ExitCode)
	}

	// 4. Verify-backup fails on wrong key and on tampered byte
	wrongKey := makeKeyFile(t, "fedcba9876543210fedcba9876543210")
	if res := eng.Verify(context.Background(), prof, VerifyOptions{ArchivePath: archivePath, KeyFile: wrongKey}); res.ExitCode != output.ExitDrift {
		t.Fatalf("expected wrong key to fail verify-backup, got %d", res.ExitCode)
	}
	tamperedPath := filepath.Join(t.TempDir(), "tampered.enc")
	raw, _ := os.ReadFile(archivePath)
	raw[len(raw)-1] ^= 0xFF
	_ = os.WriteFile(tamperedPath, raw, 0o600)
	if res := eng.Verify(context.Background(), prof, VerifyOptions{ArchivePath: tamperedPath, KeyFile: keyFile}); res.ExitCode != output.ExitDrift {
		t.Fatalf("expected tampered archive to fail verify-backup, got %d", res.ExitCode)
	}

	// 5. Restore into empty destination (preview first, then execute)
	dstData := filepath.Join(dstRoot, prof.App, "data")
	if err := os.MkdirAll(dstData, 0o750); err != nil {
		t.Fatal(err)
	}
	var importedDump []byte
	dstEng := &Engine{
		Runner:           stubRunningHost(),
		FS:               fsx.NewFakeFS(),
		StateDir:         stateDir,
		HostRootOverride: dstRoot,
		PGIsEmptyFunc:    func(_ context.Context, _ string) (bool, error) { return true, nil },
		PGImportFunc:     func(_ context.Context, _ string, dump []byte) error { importedDump = dump; return nil },
	}

	prevRes := dstEng.Restore(context.Background(), prof, RestoreOptions{ArchivePath: archivePath, KeyFile: keyFile, Execute: false})
	if prevRes.ExitCode != output.ExitOK || len(importedDump) != 0 {
		t.Fatalf("expected preview to succeed without importing, got code=%d imported=%d", prevRes.ExitCode, len(importedDump))
	}

	execRes := dstEng.Restore(context.Background(), prof, RestoreOptions{ArchivePath: archivePath, KeyFile: keyFile, Execute: true})
	if execRes.ExitCode != output.ExitOK || execRes.Report.Status != "ok" {
		t.Fatalf("restore --execute failed: code=%d err=%s blockers=%+v", execRes.ExitCode, execRes.Report.Error, execRes.Report.Blockers)
	}
	if !bytes.Equal(importedDump, pgDump) {
		t.Fatalf("imported Postgres dump mismatch")
	}
	restoredFile, err := os.ReadFile(filepath.Join(dstData, "reviews", "rev_01", "summary.md"))
	if err != nil || string(restoredFile) != "# Evidence OK\n" {
		t.Fatalf("restored evidence mismatch: err=%v content=%q", err, string(restoredFile))
	}
	if _, err := os.Stat(filepath.Join(dstData, "tmp", "ephemeral.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected tmp/ to be excluded from backup")
	}

	// 6. Refuses nonempty target on second restore attempt
	nonEmptyRes := dstEng.Restore(context.Background(), prof, RestoreOptions{ArchivePath: archivePath, KeyFile: keyFile, Execute: true})
	if nonEmptyRes.ExitCode != output.ExitDrift || nonEmptyRes.Report.Status != "blocked" {
		t.Fatalf("expected nonempty target to be blocked (exit 2), got code=%d status=%s", nonEmptyRes.ExitCode, nonEmptyRes.Report.Status)
	}
}

func TestBackupResumesAppEvenOnFailure(t *testing.T) {
	r := stubRunningHost()
	eng := &Engine{
		Runner:           r,
		FS:               fsx.NewFakeFS(),
		StateDir:         t.TempDir(),
		HostRootOverride: t.TempDir(),
		PGExportFunc:     func(_ context.Context, _ string) ([]byte, error) { return nil, errors.New("simulated pg_dump error") },
	}
	res := eng.Backup(context.Background(), testBackupProfile(), BackupOptions{
		OutputPath: filepath.Join(t.TempDir(), "out.enc"),
		KeyFile:    makeKeyFile(t, "0123456789abcdef0123456789abcdef"),
	})
	if res.ExitCode != output.ExitError {
		t.Fatalf("expected exit 1 on pg_dump failure, got %d", res.ExitCode)
	}
	var cmds []string
	for _, c := range r.Calls {
		cmds = append(cmds, execx.Key(c.Bin, c.Args...))
	}
	if !slices.Contains(cmds, "dokku ps:start aura-fixture") {
		t.Fatalf("expected app to be resumed even when backup fails, calls=%v", cmds)
	}
}
