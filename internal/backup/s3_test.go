package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
	"github.com/crushthenet/aura-deploy/internal/profile"
	"github.com/crushthenet/aura-deploy/internal/s3store"
)

func testS3Profile() profile.Profile {
	p := testBackupProfile()
	p.Backup.S3 = &profile.S3BackupSpec{
		Bucket:        "my-backups",
		Prefix:        "prod-01/aura-fixture",
		Endpoint:      "https://nyc3.digitaloceanspaces.com",
		Region:        "nyc3",
		RetentionDays: 14,
	}
	return p
}

func TestS3BackupUploadPruneListVerifyRestoreScopedContract(t *testing.T) {
	srcRoot := t.TempDir()
	dstRoot := t.TempDir()
	stateDir := t.TempDir()
	prof := testS3Profile()

	srcData := filepath.Join(srcRoot, prof.App, "data")
	if err := os.MkdirAll(srcData, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcData, "evidence.md"), []byte("# S3 Evidence\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	mockS3 := s3store.NewMockStore()
	mockS3.Now = func() time.Time { return now }

	// Seed 2 expired backups (>14d), 1 fresh backup (2d), and 1 unrelated non-.enc object.
	mockS3.Objects["my-backups/prod-01/aura-fixture/aura-fixture-20261201T000000Z.enc"] = s3store.MockObject{
		Data: []byte("old1"), LastModified: now.Add(-26 * 24 * time.Hour),
	}
	mockS3.Objects["my-backups/prod-01/aura-fixture/aura-fixture-20261205T000000Z.enc"] = s3store.MockObject{
		Data: []byte("old2"), LastModified: now.Add(-22 * 24 * time.Hour),
	}
	mockS3.Objects["my-backups/prod-01/aura-fixture/aura-fixture-20261225T000000Z.enc"] = s3store.MockObject{
		Data: []byte("recent"), LastModified: now.Add(-2 * 24 * time.Hour),
	}
	mockS3.Objects["my-backups/prod-01/aura-fixture/readme.txt"] = s3store.MockObject{
		Data: []byte("keep"), LastModified: now.Add(-90 * 24 * time.Hour),
	}

	keyFile := makeKeyFile(t, "0123456789abcdef0123456789abcdef")
	pgDump := []byte("-- pg dump s3\nSELECT 1;\n")

	eng := &Engine{
		Runner:           stubRunningHost(),
		FS:               fsx.NewFakeFS(),
		StateDir:         stateDir,
		S3Store:          mockS3,
		HostRootOverride: srcRoot,
		PGExportFunc:     func(_ context.Context, _ string) ([]byte, error) { return pgDump, nil },
	}

	// 1. Backup with automatic S3 upload (no --output), temp file deleted, 2 old backups pruned.
	bRes := eng.Backup(context.Background(), prof, BackupOptions{
		KeyFile: keyFile,
		Upload:  true,
		Now:     func() time.Time { return now },
	})
	if bRes.ExitCode != output.ExitOK || bRes.Report.Status != "ok" {
		t.Fatalf("S3 backup failed: code=%d err=%s", bRes.ExitCode, bRes.Report.Error)
	}
	if bRes.Report.Backup == nil {
		t.Fatalf("expected Report.Backup metadata")
	}
	wantURI := "s3://my-backups/prod-01/aura-fixture/aura-fixture-20261227T120000Z.enc"
	if bRes.Report.Backup.RemoteURI != wantURI {
		t.Errorf("got RemoteURI=%q, want %q", bRes.Report.Backup.RemoteURI, wantURI)
	}
	if bRes.Report.Backup.LocalPath != "" {
		t.Errorf("expected LocalPath empty when --keep-local is false, got %q", bRes.Report.Backup.LocalPath)
	}
	if bRes.Report.Backup.PrunedCount != 2 {
		t.Errorf("expected PrunedCount=2, got %d", bRes.Report.Backup.PrunedCount)
	}
	if bRes.Report.Backup.SizeBytes <= 0 || len(bRes.Report.Backup.SHA256) != 64 {
		t.Errorf("expected valid SizeBytes and SHA256, got %+v", bRes.Report.Backup)
	}

	// 2. list-backups returns newest-first (.enc only, excluding readme.txt).
	lRes := eng.ListBackups(context.Background(), prof, ListOptions{})
	if lRes.ExitCode != output.ExitOK || len(lRes.Report.Backups) != 2 {
		t.Fatalf("expected 2 remaining remote .enc backups, got code=%d backups=%+v", lRes.ExitCode, lRes.Report.Backups)
	}
	if lRes.Report.Backups[0].URI != wantURI {
		t.Errorf("expected newest backup first (%s), got %s", wantURI, lRes.Report.Backups[0].URI)
	}

	// 3. verify-backup --latest downloads to 0600 temp and validates authenticity + freshness.
	vRes := eng.Verify(context.Background(), prof, VerifyOptions{
		Latest:  true,
		KeyFile: keyFile,
		Now:     func() time.Time { return now.Add(1 * time.Hour) },
	})
	if vRes.ExitCode != output.ExitOK || vRes.Report.Status != "ok" {
		t.Fatalf("verify-backup --latest failed: code=%d checks=%+v", vRes.ExitCode, vRes.Report.Checks)
	}

	// 4. restore --latest --execute into empty destination.
	dstData := filepath.Join(dstRoot, prof.App, "data")
	if err := os.MkdirAll(dstData, 0o750); err != nil {
		t.Fatal(err)
	}
	var imported []byte
	dstEng := &Engine{
		Runner:           stubRunningHost(),
		FS:               fsx.NewFakeFS(),
		StateDir:         stateDir,
		S3Store:          mockS3,
		HostRootOverride: dstRoot,
		PGIsEmptyFunc:    func(_ context.Context, _ string) (bool, error) { return true, nil },
		PGImportFunc:     func(_ context.Context, _ string, dump []byte) error { imported = dump; return nil },
	}
	rRes := dstEng.Restore(context.Background(), prof, RestoreOptions{
		Latest:  true,
		KeyFile: keyFile,
		Execute: true,
	})
	if rRes.ExitCode != output.ExitOK || !bytes.Equal(imported, pgDump) {
		t.Fatalf("restore --latest failed: code=%d err=%s blockers=%+v", rRes.ExitCode, rRes.Report.Error, rRes.Report.Blockers)
	}
	gotEv, err := os.ReadFile(filepath.Join(dstData, "evidence.md"))
	if err != nil || string(gotEv) != "# S3 Evidence\n" {
		t.Fatalf("restored evidence mismatch: err=%v got=%q", err, string(gotEv))
	}

	// 5. Assert strict bucket-scoped contract: ONLY PutObject/ListObjectsV2/GetObject/DeleteObject called.
	allowed := map[string]bool{
		"PutObject":     true,
		"ListObjectsV2": true,
		"GetObject":     true,
		"DeleteObject":  true,
	}
	for _, op := range mockS3.Ops {
		if !allowed[op] {
			t.Fatalf("disallowed non-scoped S3 operation called: %s", op)
		}
	}
}

func TestS3ErrorRedactsSecrets(t *testing.T) {
	prof := testS3Profile()
	mockS3 := s3store.NewMockStore()
	mockS3.ListErr = errors.New("request failed with S3_SECRET_ACCESS_KEY=supersecret999 and DO00ABCDEF1234567890 and X-Amz-Signature=deadbeef123456")

	eng := &Engine{
		Runner:  stubRunningHost(),
		FS:      fsx.NewFakeFS(),
		S3Store: mockS3,
	}
	res := eng.ListBackups(context.Background(), prof, ListOptions{})
	if res.ExitCode != output.ExitError {
		t.Fatalf("expected exit 1, got %d", res.ExitCode)
	}
	for _, leaked := range []string{"supersecret999", "DO00ABCDEF1234567890", "deadbeef123456"} {
		if strings.Contains(res.Report.Error, leaked) {
			t.Errorf("S3 error leaked %q: %s", leaked, res.Report.Error)
		}
	}
}
