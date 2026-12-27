package s3store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crushthenet/aura-deploy/internal/fsx"
)

func TestValidateEnvFilePermissions(t *testing.T) {
	t.Run("accepts root-owned 0600", func(t *testing.T) {
		f := fsx.NewFakeFS()
		f.Entries["/etc/aura-deploy/s3.env"] = fsx.StatInfo{
			Presence: fsx.PresencePresent, Mode: 0o600, UID: 0, GID: 0,
		}
		if err := ValidateEnvFile(f, "/etc/aura-deploy/s3.env", 0); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects group-readable 0640", func(t *testing.T) {
		f := fsx.NewFakeFS()
		f.Entries["/etc/aura-deploy/s3.env"] = fsx.StatInfo{
			Presence: fsx.PresencePresent, Mode: 0o640, UID: 0, GID: 0,
		}
		err := ValidateEnvFile(f, "/etc/aura-deploy/s3.env", 0)
		if err == nil || !strings.Contains(err.Error(), "unsafe permissions") {
			t.Fatalf("expected unsafe permissions error, got %v", err)
		}
	})

	t.Run("rejects world-readable 0644", func(t *testing.T) {
		f := fsx.NewFakeFS()
		f.Entries["/etc/aura-deploy/s3.env"] = fsx.StatInfo{
			Presence: fsx.PresencePresent, Mode: 0o644, UID: 0, GID: 0,
		}
		err := ValidateEnvFile(f, "/etc/aura-deploy/s3.env", 0)
		if err == nil || !strings.Contains(err.Error(), "unsafe permissions") {
			t.Fatalf("expected unsafe permissions error, got %v", err)
		}
	})

	t.Run("rejects symlink", func(t *testing.T) {
		f := fsx.NewFakeFS()
		f.Entries["/etc/aura-deploy/s3.env"] = fsx.StatInfo{
			Presence: fsx.PresencePresent, IsSymlink: true, Mode: 0o600, UID: 0,
		}
		err := ValidateEnvFile(f, "/etc/aura-deploy/s3.env", 0)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
	})

	t.Run("rejects non-root owner when running as root", func(t *testing.T) {
		f := fsx.NewFakeFS()
		f.Entries["/etc/aura-deploy/s3.env"] = fsx.StatInfo{
			Presence: fsx.PresencePresent, Mode: 0o600, UID: 1000,
		}
		err := ValidateEnvFile(f, "/etc/aura-deploy/s3.env", 0)
		if err == nil || !strings.Contains(err.Error(), "root ownership") {
			t.Fatalf("expected root ownership error, got %v", err)
		}
	})
}

func TestLoadCredentialsFromEnvFile(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "s3.env")
	content := "# DO Spaces scoped key\nS3_ACCESS_KEY_ID=DO00EXAMPLEKEY123456\nS3_SECRET_ACCESS_KEY=\"super-secret-value\"\nS3_REGION=nyc3\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	creds, err := LoadCredentials(envPath, true, fsx.OSFS{}, os.Geteuid())
	if err != nil {
		t.Fatalf("LoadCredentials failed: %v", err)
	}
	if creds.AccessKeyID != "DO00EXAMPLEKEY123456" || creds.SecretAccessKey != "super-secret-value" || creds.Region != "nyc3" {
		t.Fatalf("unexpected credentials parsed: source=%s region=%s", creds.Source, creds.Region)
	}

	// Changing to 0644 must be rejected.
	if err := os.Chmod(envPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCredentials(envPath, true, fsx.OSFS{}, os.Geteuid()); err == nil {
		t.Fatalf("expected 0644 s3.env to be rejected")
	}
}

func TestParseS3URI(t *testing.T) {
	b, k, ok := ParseS3URI("s3://my-backups/prod-01/aura-inspector/backup.enc")
	if !ok || b != "my-backups" || k != "prod-01/aura-inspector/backup.enc" {
		t.Fatalf("unexpected ParseS3URI result: b=%q k=%q ok=%v", b, k, ok)
	}
	if _, _, ok := ParseS3URI("/var/backups/local.enc"); ok {
		t.Fatalf("expected local path to return ok=false")
	}
}
