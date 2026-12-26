package fsx

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestValidatePrivilegedProfilePath(t *testing.T) {
	makeSafeFS := func() *FakeFS {
		f := NewFakeFS()
		f.Entries["/"] = StatInfo{Presence: PresencePresent, IsDir: true, Mode: 0o755, UID: 0, GID: 0}
		f.Entries["/etc"] = StatInfo{Presence: PresencePresent, IsDir: true, Mode: 0o755, UID: 0, GID: 0}
		f.Entries["/etc/aura-deploy"] = StatInfo{Presence: PresencePresent, IsDir: true, Mode: 0o750, UID: 0, GID: 0}
		f.Entries["/etc/aura-deploy/inspector.yaml"] = StatInfo{Presence: PresencePresent, IsDir: false, Mode: 0o640, UID: 0, GID: 0}
		return f
	}

	if err := ValidatePrivilegedProfilePath(makeSafeFS(), "/etc/aura-deploy/inspector.yaml", 0); err != nil {
		t.Fatalf("expected valid trusted profile path, got error: %v", err)
	}

	t.Run("rejects group/world writable profile", func(t *testing.T) {
		f := makeSafeFS()
		f.Entries["/etc/aura-deploy/inspector.yaml"] = StatInfo{Presence: PresencePresent, Mode: 0o664, UID: 0}
		err := ValidatePrivilegedProfilePath(f, "/etc/aura-deploy/inspector.yaml", 0)
		if err == nil || !strings.Contains(err.Error(), "unsafe writable") {
			t.Fatalf("expected unsafe writable error, got %v", err)
		}
	})

	t.Run("rejects symlink profile", func(t *testing.T) {
		f := makeSafeFS()
		f.Entries["/etc/aura-deploy/inspector.yaml"] = StatInfo{Presence: PresencePresent, IsSymlink: true, Mode: 0o640, UID: 0}
		err := ValidatePrivilegedProfilePath(f, "/etc/aura-deploy/inspector.yaml", 0)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
	})

	t.Run("rejects non-root owner when running as root", func(t *testing.T) {
		f := makeSafeFS()
		f.Entries["/etc/aura-deploy/inspector.yaml"] = StatInfo{Presence: PresencePresent, Mode: 0o640, UID: 1000}
		err := ValidatePrivilegedProfilePath(f, "/etc/aura-deploy/inspector.yaml", 0)
		if err == nil || !strings.Contains(err.Error(), "root ownership") {
			t.Fatalf("expected root ownership error, got %v", err)
		}
	})

	t.Run("rejects world-writable parent dir", func(t *testing.T) {
		f := makeSafeFS()
		f.Entries["/tmp"] = StatInfo{Presence: PresencePresent, IsDir: true, Mode: 0o777, UID: 0}
		f.Entries["/tmp/inspector.yaml"] = StatInfo{Presence: PresencePresent, Mode: 0o640, UID: 0}
		err := ValidatePrivilegedProfilePath(f, "/tmp/inspector.yaml", 0)
		if err == nil || !strings.Contains(err.Error(), "world-writable") {
			t.Fatalf("expected world-writable error, got %v", err)
		}
	})
}

func TestFileLockerExclusive(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "aura-deploy.lock")
	locker := FileLocker{}

	unlock, err := locker.Lock(lockPath)
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	if _, err := locker.Lock(lockPath); err == nil {
		t.Fatalf("expected second concurrent lock to fail")
	}
	if err := unlock(); err != nil {
		t.Fatalf("unlock failed: %v", err)
	}
	unlock2, err := locker.Lock(lockPath)
	if err != nil {
		t.Fatalf("re-lock after unlock failed: %v", err)
	}
	_ = unlock2()
}
