package fsx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Presence distinguishes present, absent, permission_denied, and unknown states.
type Presence string

const (
	PresencePresent          Presence = "present"
	PresenceAbsent           Presence = "absent"
	PresencePermissionDenied Presence = "permission_denied"
	PresenceUnknown          Presence = "unknown"
)

// StatInfo captures read-only metadata for a host filesystem path without reading file bodies.
type StatInfo struct {
	Path       string      `json:"path"`
	Presence   Presence    `json:"presence"`
	IsDir      bool        `json:"is_dir,omitempty"`
	IsSymlink  bool        `json:"is_symlink,omitempty"`
	Mode       os.FileMode `json:"mode,omitempty"`
	UID        uint32      `json:"uid,omitempty"`
	GID        uint32      `json:"gid,omitempty"`
	LinkTarget string      `json:"link_target,omitempty"`
	Err        string      `json:"error,omitempty"`
}

// FS provides read-only filesystem metadata inspection (replaceable by FakeFS in tests).
type FS interface {
	Lstat(path string) StatInfo
}

// WriteFS extends FS with scoped, non-recursive host directory provisioning operations.
type WriteFS interface {
	FS
	MkdirAll(path string, mode os.FileMode) error
	Chown(path string, uid, gid int) error
	Chmod(path string, mode os.FileMode) error
}

// Locker acquires an exclusive non-blocking host lock for apply operations.
type Locker interface {
	Lock(path string) (unlock func() error, err error)
}

// OSFS inspects and manages the real local Linux filesystem.
type OSFS struct{}

// Lstat reads path metadata without following symlinks and without reading directory/file contents.
func (OSFS) Lstat(p string) StatInfo {
	fi, err := os.Lstat(p)
	if err != nil {
		info := StatInfo{Path: p, Err: err.Error()}
		switch {
		case errors.Is(err, os.ErrNotExist):
			info.Presence = PresenceAbsent
		case errors.Is(err, os.ErrPermission):
			info.Presence = PresencePermissionDenied
		default:
			info.Presence = PresenceUnknown
		}
		return info
	}

	info := StatInfo{
		Path:      p,
		Presence:  PresencePresent,
		IsDir:     fi.IsDir(),
		IsSymlink: fi.Mode()&os.ModeSymlink != 0,
		Mode:      fi.Mode().Perm(),
	}
	if stat, ok := fi.Sys().(*syscall.Stat_t); ok {
		info.UID = stat.Uid
		info.GID = stat.Gid
	}
	if info.IsSymlink {
		if target, err := os.Readlink(p); err == nil {
			info.LinkTarget = target
		}
	}
	return info
}

// MkdirAll creates directory p and any missing parents with mode.
func (OSFS) MkdirAll(p string, mode os.FileMode) error {
	return os.MkdirAll(p, mode)
}

// Chown changes ownership of the single path p (never recursive).
func (OSFS) Chown(p string, uid, gid int) error {
	return os.Chown(p, uid, gid)
}

// Chmod changes permissions of the single path p (never recursive).
func (OSFS) Chmod(p string, mode os.FileMode) error {
	return os.Chmod(p, mode)
}

// FileLocker implements Locker using flock(2) on Linux.
type FileLocker struct{}

// Lock opens or creates the lock file and acquires an exclusive non-blocking flock.
func (FileLocker) Lock(lockPath string) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("prepare lock directory: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("another aura-deploy apply is already running (lock %s held)", lockPath)
		}
		return nil, fmt.Errorf("acquire exclusive lock %s: %w", lockPath, err)
	}
	unlock := func() error {
		uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		cerr := f.Close()
		if uerr != nil {
			return uerr
		}
		return cerr
	}
	return unlock, nil
}

// ValidatePrivilegedProfilePath verifies that a profile file and its parent directory chain
// are safe for privileged operations (no symlinks, no group/world write on the file, no
// world-writable parent directories, and root ownership when running as root).
func ValidatePrivilegedProfilePath(fs FS, filePath string, euid int) error {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("resolve profile path: %w", err)
	}
	info := fs.Lstat(abs)
	if info.Presence != PresencePresent {
		return fmt.Errorf("cannot verify profile file %s (%s)", abs, info.Presence)
	}
	if info.IsSymlink {
		return fmt.Errorf("profile file %s must not be a symlink", abs)
	}
	if info.IsDir {
		return fmt.Errorf("profile file %s is a directory", abs)
	}
	if info.Mode&0o022 != 0 {
		return fmt.Errorf("profile file %s has unsafe writable permissions %04o (must not be group/world writable)", abs, info.Mode)
	}
	if euid == 0 && info.UID != 0 {
		return fmt.Errorf("profile file %s is owned by uid %d; privileged apply requires root ownership (uid 0)", abs, info.UID)
	}

	dir := filepath.Dir(abs)
	for {
		dinfo := fs.Lstat(dir)
		if dinfo.Presence != PresencePresent {
			return fmt.Errorf("cannot verify parent directory %s (%s)", dir, dinfo.Presence)
		}
		if dinfo.IsSymlink {
			return fmt.Errorf("parent directory %s must not be a symlink", dir)
		}
		if dinfo.Mode&0o002 != 0 {
			return fmt.Errorf("parent directory %s is world-writable (%04o); refusing privileged apply", dir, dinfo.Mode)
		}
		if euid == 0 && dinfo.UID != 0 {
			return fmt.Errorf("parent directory %s is owned by uid %d; refusing privileged apply from untrusted directory", dir, dinfo.UID)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return nil
}

// FakeFS is an in-memory WriteFS implementation for rootless tests.
type FakeFS struct {
	Entries  map[string]StatInfo
	WriteOps []string
	FailOn   map[string]error
}

// NewFakeFS creates an empty FakeFS.
func NewFakeFS() *FakeFS {
	return &FakeFS{
		Entries: make(map[string]StatInfo),
		FailOn:  make(map[string]error),
	}
}

// Lstat returns the stubbed StatInfo or PresenceAbsent if not registered.
func (f *FakeFS) Lstat(p string) StatInfo {
	if f != nil && f.Entries != nil {
		if info, ok := f.Entries[p]; ok {
			if info.Path == "" {
				info.Path = p
			}
			return info
		}
	}
	return StatInfo{Path: p, Presence: PresenceAbsent}
}

// MkdirAll records the operation and creates the directory entry in memory.
func (f *FakeFS) MkdirAll(p string, mode os.FileMode) error {
	f.WriteOps = append(f.WriteOps, "mkdir:"+p)
	if err := f.FailOn["mkdir:"+p]; err != nil {
		return err
	}
	if f.Entries == nil {
		f.Entries = make(map[string]StatInfo)
	}
	if _, exists := f.Entries[p]; !exists {
		f.Entries[p] = StatInfo{
			Path:     p,
			Presence: PresencePresent,
			IsDir:    true,
			Mode:     mode.Perm(),
			UID:      0,
			GID:      0,
		}
	}
	return nil
}

// Chown updates ownership of p in memory.
func (f *FakeFS) Chown(p string, uid, gid int) error {
	f.WriteOps = append(f.WriteOps, fmt.Sprintf("chown:%s:%d:%d", p, uid, gid))
	if err := f.FailOn["chown:"+p]; err != nil {
		return err
	}
	info, ok := f.Entries[p]
	if !ok || info.Presence != PresencePresent {
		return os.ErrNotExist
	}
	info.UID = uint32(uid)
	info.GID = uint32(gid)
	f.Entries[p] = info
	return nil
}

// Chmod updates permissions of p in memory.
func (f *FakeFS) Chmod(p string, mode os.FileMode) error {
	f.WriteOps = append(f.WriteOps, fmt.Sprintf("chmod:%s:%04o", p, mode.Perm()))
	if err := f.FailOn["chmod:"+p]; err != nil {
		return err
	}
	info, ok := f.Entries[p]
	if !ok || info.Presence != PresencePresent {
		return os.ErrNotExist
	}
	info.Mode = mode.Perm()
	f.Entries[p] = info
	return nil
}

// FakeLocker is an in-memory Locker for testing lock acquisition and contention.
type FakeLocker struct {
	Err    error
	Locked bool
	Calls  int
}

func (l *FakeLocker) Lock(_ string) (func() error, error) {
	l.Calls++
	if l.Err != nil {
		return nil, l.Err
	}
	if l.Locked {
		return nil, errors.New("lock already held")
	}
	l.Locked = true
	return func() error {
		l.Locked = false
		return nil
	}, nil
}
