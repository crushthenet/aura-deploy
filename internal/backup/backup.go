package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/crushthenet/aura-deploy/internal/discover"
	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
	"github.com/crushthenet/aura-deploy/internal/profile"
	"github.com/crushthenet/aura-deploy/internal/redact"
	"github.com/crushthenet/aura-deploy/internal/s3store"
)

const (
	BundleMagic         = "AURABKP1"
	ManifestSchemaV1    = "aura-deploy-backup/v1"
	DefaultStateDir     = "/var/lib/aura-deploy/state"
	saltSize            = 16
	nonceSize           = 12
	maxManifestBytes    = 1 << 20 // 1 MiB
	maxExtractedFileLen = 2 << 30 // 2 GiB
)

// FileDigest records the integrity metadata for one member inside the backup archive.
type FileDigest struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Manifest is stored inside the authenticated encrypted backup bundle.
type Manifest struct {
	SchemaVersion   string                `json:"schema_version"`
	App             string                `json:"app"`
	CreatedAt       time.Time             `json:"created_at"`
	DokkuVersion    string                `json:"dokku_version,omitempty"`
	PostgresService string                `json:"postgres_service,omitempty"`
	IncludedStorage []string              `json:"included_storage,omitempty"`
	Files           map[string]FileDigest `json:"files"`
}

// StateRecord persists last backup and last tested restore timestamps separately for doctor.
type StateRecord struct {
	App                   string     `json:"app"`
	LastSuccessfulBackup  *time.Time `json:"last_successful_backup,omitempty"`
	LastBackupArchive     string     `json:"last_backup_archive,omitempty"`
	LastTestedRestore     *time.Time `json:"last_tested_restore,omitempty"`
	LastRestoredArchive   string     `json:"last_restored_archive,omitempty"`
}

// LoadState reads the persisted backup/restore state record if present.
func LoadState(stateDir, app string) (StateRecord, bool) {
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	b, err := os.ReadFile(filepath.Join(stateDir, app+".json"))
	if err != nil {
		return StateRecord{}, false
	}
	var rec StateRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return StateRecord{}, false
	}
	return rec, true
}

func saveState(stateDir string, rec StateRecord) error {
	if stateDir == "" {
		stateDir = DefaultStateDir
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(stateDir, rec.App+".json.tmp")
	final := filepath.Join(stateDir, rec.App+".json")
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

// Engine executes backup, verify-backup, list-backups, and restore workflows.
type Engine struct {
	Runner   execx.Runner
	FS       fsx.WriteFS
	EnvFS    fsx.FS
	GetEUID  func() int
	StateDir string
	S3Store  s3store.ObjectStore
	// Optional overrides for testing without real Dokku postgres stdin/stdout.
	PGExportFunc  func(ctx context.Context, service string) ([]byte, error)
	PGImportFunc  func(ctx context.Context, service string, dump []byte) error
	PGIsEmptyFunc func(ctx context.Context, service string) (bool, error)
	// Optional override for host storage root in unit tests (defaults to profile.ManagedRoot).
	HostRootOverride string
}

// BackupOptions configures `aura-deploy backup`.
type BackupOptions struct {
	OutputPath        string
	KeyFile           string
	Upload            bool
	KeepLocal         bool
	S3EnvFile         string
	S3EnvFileExplicit bool
	Now               func() time.Time
}

// ListOptions configures `aura-deploy list-backups`.
type ListOptions struct {
	S3EnvFile         string
	S3EnvFileExplicit bool
}

// VerifyOptions configures `aura-deploy verify-backup`.
type VerifyOptions struct {
	ArchivePath       string
	Latest            bool
	KeyFile           string
	S3EnvFile         string
	S3EnvFileExplicit bool
	Now               func() time.Time
}

// RestoreOptions configures `aura-deploy restore`.
type RestoreOptions struct {
	ArchivePath       string
	Latest            bool
	KeyFile           string
	S3EnvFile         string
	S3EnvFileExplicit bool
	Execute           bool
}

// Result captures the command report and exit code.
type Result struct {
	Report   output.Report
	ExitCode int
}

func (e *Engine) hostPath(prof profile.Profile, storageName string) string {
	if e.HostRootOverride != "" {
		return filepath.Join(e.HostRootOverride, prof.App, storageName)
	}
	return prof.HostPath(storageName)
}

// Backup pauses the app if running, exports PostgreSQL + declared includeStorage directories,
// encrypts the bundle with AES-256-GCM, optionally uploads to S3 + prunes old backups,
// and ALWAYS resumes the app if it was running.
func (e *Engine) Backup(ctx context.Context, prof profile.Profile, opts BackupOptions) Result {
	rep := output.NewReport("backup", prof.App)

	s3Configured := prof.Backup != nil && prof.Backup.S3 != nil
	shouldUpload := opts.Upload || (s3Configured && strings.TrimSpace(opts.OutputPath) == "")

	if !shouldUpload && strings.TrimSpace(opts.OutputPath) == "" {
		rep.Status = "error"
		rep.Error = "--output is required when backup.s3 is not configured"
		return Result{Report: rep, ExitCode: output.ExitError}
	}
	keyMaterial, err := readKeyFile(opts.KeyFile)
	if err != nil {
		rep.Status = "error"
		rep.Error = redact.Error(err)
		return Result{Report: rep, ExitCode: output.ExitError}
	}

	var store s3store.ObjectStore
	if shouldUpload {
		if !s3Configured {
			rep.Status = "error"
			rep.Error = "--upload requested but backup.s3 is not configured in profile"
			return Result{Report: rep, ExitCode: output.ExitError}
		}
		store, err = e.resolveS3Store(prof, opts.S3EnvFile, opts.S3EnvFileExplicit)
		if err != nil {
			rep.Status = "error"
			rep.Error = redact.Error(err)
			return Result{Report: rep, ExitCode: output.ExitError}
		}
	}

	ins := &discover.Inspector{Runner: e.Runner, FS: e.FS}
	obs := ins.InspectProfile(ctx, prof)

	wasRunning := obs.PS != nil && obs.PS.Running
	if wasRunning {
		stopRes := e.Runner.Run(ctx, "dokku", "ps:stop", prof.App)
		if stopRes.Err != nil {
			rep.Status = "error"
			rep.Error = fmt.Sprintf("pause app %s before backup: %s", prof.App, redact.Text(firstNonEmpty(stopRes.Stderr, stopRes.Err.Error())))
			return Result{Report: rep, ExitCode: output.ExitError}
		}
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.pause",
			Status:  "pass",
			Message: fmt.Sprintf("Paused %s to drain active writes", prof.App),
		})
		defer func() {
			startRes := e.Runner.Run(context.Background(), "dokku", "ps:start", prof.App)
			if startRes.Err != nil {
				rep.Checks = append(rep.Checks, output.Check{
					ID:      "backup.resume",
					Status:  "fail",
					Message: fmt.Sprintf("Failed to resume %s after backup: %s", prof.App, redact.Text(firstNonEmpty(startRes.Stderr, startRes.Err.Error()))),
					Remedy:  fmt.Sprintf("Manually start app: dokku ps:start %s", prof.App),
				})
			} else {
				rep.Checks = append(rep.Checks, output.Check{
					ID:      "backup.resume",
					Status:  "pass",
					Message: fmt.Sprintf("Resumed %s after backup", prof.App),
				})
			}
		}()
	}

	now := time.Now().UTC()
	if opts.Now != nil {
		now = opts.Now().UTC()
	}
	manifest := Manifest{
		SchemaVersion: ManifestSchemaV1,
		App:           prof.App,
		CreatedAt:     now,
		Files:         make(map[string]FileDigest),
	}
	if obs.DokkuVersion != nil {
		manifest.DokkuVersion = obs.DokkuVersion.Raw
	}

	members := make(map[string][]byte)

	// 1. Export PostgreSQL database dump if declared.
	if prof.Postgres != nil {
		manifest.PostgresService = prof.Postgres.Service
		dump, err := e.exportPostgres(ctx, prof.Postgres.Service)
		if err != nil {
			rep.Status = "error"
			rep.Error = fmt.Sprintf("export postgres %s: %s", prof.Postgres.Service, redact.Error(err))
			return Result{Report: rep, ExitCode: output.ExitError}
		}
		if len(dump) == 0 {
			rep.Status = "error"
			rep.Error = fmt.Sprintf("postgres export for %s returned empty dump", prof.Postgres.Service)
			return Result{Report: rep, ExitCode: output.ExitError}
		}
		members["postgres.dump"] = dump
		manifest.Files["postgres.dump"] = digestBytes(dump)
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.postgres",
			Status:  "pass",
			Message: fmt.Sprintf("Exported Postgres service %s (%d bytes)", prof.Postgres.Service, len(dump)),
		})
	}

	// 2. Archive explicitly included persistent storage directories (excluding tmp/raw/caches).
	var includeNames []string
	if prof.Backup != nil && len(prof.Backup.IncludeStorage) > 0 {
		includeNames = prof.Backup.IncludeStorage
	}
	for _, name := range includeNames {
		hostDir := e.hostPath(prof, name)
		tarBytes, err := archiveDirectory(hostDir)
		if err != nil {
			rep.Status = "error"
			rep.Error = fmt.Sprintf("archive storage %s (%s): %s", name, hostDir, redact.Error(err))
			return Result{Report: rep, ExitCode: output.ExitError}
		}
		memberName := "storage/" + name + ".tar.gz"
		members[memberName] = tarBytes
		manifest.Files[memberName] = digestBytes(tarBytes)
		manifest.IncludedStorage = append(manifest.IncludedStorage, name)
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.storage." + name,
			Status:  "pass",
			Message: fmt.Sprintf("Archived storage %s (%d bytes)", name, len(tarBytes)),
		})
	}

	// 3. Marshal manifest, bundle tar.gz, and encrypt with AES-256-GCM.
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		rep.Status = "error"
		rep.Error = redact.Error(err)
		return Result{Report: rep, ExitCode: output.ExitError}
	}
	members["manifest.json"] = manifestBytes

	plainBundle, err := packBundle(members)
	if err != nil {
		rep.Status = "error"
		rep.Error = fmt.Sprintf("pack backup bundle: %s", redact.Error(err))
		return Result{Report: rep, ExitCode: output.ExitError}
	}
	encrypted, err := encryptBundle(plainBundle, keyMaterial)
	if err != nil {
		rep.Status = "error"
		rep.Error = fmt.Sprintf("encrypt backup bundle: %s", redact.Error(err))
		return Result{Report: rep, ExitCode: output.ExitError}
	}
	encDigest := digestBytes(encrypted)

	// 4. Write encrypted archive to target path or 0700 temp file.
	filename := fmt.Sprintf("%s-%s.enc", prof.App, now.Format("20060102T150405Z"))
	localPath := strings.TrimSpace(opts.OutputPath)
	keepLocal := !shouldUpload || opts.KeepLocal
	var tmpDir string
	if localPath == "" {
		tmpDir, err = os.MkdirTemp("", "aura-deploy-bkp-*")
		if err != nil {
			rep.Status = "error"
			rep.Error = redact.Error(err)
			return Result{Report: rep, ExitCode: output.ExitError}
		}
		_ = os.Chmod(tmpDir, 0o700)
		localPath = filepath.Join(tmpDir, filename)
		if !keepLocal {
			defer os.RemoveAll(tmpDir)
		}
	}

	if err := os.MkdirAll(filepath.Dir(localPath), 0o750); err != nil {
		rep.Status = "error"
		rep.Error = redact.Error(err)
		return Result{Report: rep, ExitCode: output.ExitError}
	}
	tmpOut := localPath + ".tmp"
	if err := os.WriteFile(tmpOut, encrypted, 0o600); err != nil {
		rep.Status = "error"
		rep.Error = redact.Error(err)
		return Result{Report: rep, ExitCode: output.ExitError}
	}
	if err := os.Rename(tmpOut, localPath); err != nil {
		_ = os.Remove(tmpOut)
		rep.Status = "error"
		rep.Error = redact.Error(err)
		return Result{Report: rep, ExitCode: output.ExitError}
	}

	bInfo := &output.BackupInfo{
		SizeBytes: encDigest.Size,
		SHA256:    encDigest.SHA256,
	}
	if keepLocal {
		bInfo.LocalPath = localPath
	}
	archiveRef := localPath

	// 5. Upload to S3-compatible offsite storage and prune objects older than retentionDays.
	if shouldUpload {
		s3Spec := *prof.Backup.S3
		prefix := s3Spec.EffectivePrefix(prof.App)
		remoteKey := prefix + "/" + filename
		remoteURI := s3store.FormatS3URI(s3Spec.Bucket, remoteKey)

		etag, err := store.PutObject(ctx, s3Spec.Bucket, remoteKey, bytes.NewReader(encrypted), encDigest.Size)
		if err != nil {
			rep.Status = "error"
			rep.Error = redact.Error(err)
			return Result{Report: rep, ExitCode: output.ExitError}
		}
		bInfo.RemoteURI = remoteURI
		bInfo.ETag = etag
		archiveRef = remoteURI

		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.s3.upload",
			Status:  "pass",
			Message: fmt.Sprintf("Uploaded encrypted bundle to %s (%d bytes, etag=%s)", remoteURI, encDigest.Size, etag),
		})

		if !keepLocal && tmpDir == "" {
			_ = os.Remove(localPath)
		}

		if s3Spec.RetentionDays > 0 {
			pruned, perr := pruneOldObjects(ctx, store, s3Spec.Bucket, prefix+"/", remoteKey, now, s3Spec.RetentionDays)
			bInfo.PrunedCount = pruned
			if perr != nil {
				rep.Checks = append(rep.Checks, output.Check{
					ID:      "backup.s3.prune",
					Status:  "warn",
					Message: fmt.Sprintf("Uploaded backup succeeded, but pruning old objects failed: %s", redact.Error(perr)),
					Remedy:  "Verify DeleteObject permission on the bucket-scoped S3 key",
				})
			} else {
				rep.Checks = append(rep.Checks, output.Check{
					ID:      "backup.s3.prune",
					Status:  "pass",
					Message: fmt.Sprintf("Retention policy (%dd): pruned %d expired object(s)", s3Spec.RetentionDays, pruned),
				})
			}
		}
	} else {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.bundle",
			Status:  "pass",
			Message: fmt.Sprintf("Wrote encrypted backup bundle %s (%d bytes)", localPath, len(encrypted)),
		})
	}

	// Record last successful backup timestamp for doctor.
	state, _ := LoadState(e.StateDir, prof.App)
	state.App = prof.App
	state.LastSuccessfulBackup = &now
	state.LastBackupArchive = archiveRef
	_ = saveState(e.StateDir, state)

	rep.Backup = bInfo
	if shouldUpload {
		rep.NextSteps = append(rep.NextSteps,
			fmt.Sprintf("Verify remote backup: aura-deploy verify-backup --file <profile.yaml> --latest --key-file <key>"),
		)
	} else {
		rep.NextSteps = append(rep.NextSteps,
			"Copy the encrypted backup bundle off-host to your offsite backup store",
			fmt.Sprintf("Verify bundle integrity: aura-deploy verify-backup --file <profile.yaml> --archive %s --key-file <key>", localPath),
		)
	}
	rep.Status = "ok"
	return Result{Report: rep, ExitCode: output.ExitOK}
}

// ListBackups lists remote .enc backup archives under the profile's S3 bucket/prefix sorted newest-first.
func (e *Engine) ListBackups(ctx context.Context, prof profile.Profile, opts ListOptions) Result {
	rep := output.NewReport("list-backups", prof.App)
	if prof.Backup == nil || prof.Backup.S3 == nil {
		rep.Status = "error"
		rep.Error = "backup.s3 is not configured in profile"
		return Result{Report: rep, ExitCode: output.ExitError}
	}
	store, err := e.resolveS3Store(prof, opts.S3EnvFile, opts.S3EnvFileExplicit)
	if err != nil {
		rep.Status = "error"
		rep.Error = redact.Error(err)
		return Result{Report: rep, ExitCode: output.ExitError}
	}

	s3Spec := *prof.Backup.S3
	prefix := s3Spec.EffectivePrefix(prof.App) + "/"
	objs, err := listEncryptedObjects(ctx, store, s3Spec.Bucket, prefix)
	if err != nil {
		rep.Status = "error"
		rep.Error = redact.Error(err)
		return Result{Report: rep, ExitCode: output.ExitError}
	}

	rep.Backups = make([]output.RemoteBackup, 0, len(objs))
	for _, o := range objs {
		rep.Backups = append(rep.Backups, output.RemoteBackup{
			Key:          o.Key,
			URI:          s3store.FormatS3URI(s3Spec.Bucket, o.Key),
			SizeBytes:    o.Size,
			LastModified: o.LastModified.UTC().Format(time.RFC3339),
		})
	}
	rep.Checks = append(rep.Checks, output.Check{
		ID:      "backup.s3.list",
		Status:  "pass",
		Message: fmt.Sprintf("Found %d encrypted backup(s) under %s", len(rep.Backups), s3store.FormatS3URI(s3Spec.Bucket, prefix)),
	})
	rep.Status = "ok"
	return Result{Report: rep, ExitCode: output.ExitOK}
}

// Verify checks access, AEAD authenticity, manifest integrity, required contents, and freshness.
// Supports local paths, s3:// URIs, or --latest.
func (e *Engine) Verify(ctx context.Context, prof profile.Profile, opts VerifyOptions) Result {
	rep := output.NewReport("verify-backup", prof.App)
	localArchive, sourceURI, cleanup, err := e.resolveArchiveToLocal(ctx, prof, opts.ArchivePath, opts.Latest, opts.S3EnvFile, opts.S3EnvFileExplicit)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		rep.Status = "fail"
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.verify",
			Status:  "fail",
			Message: redact.Error(err),
			Remedy:  "Confirm --archive / --latest, S3 credentials, and bucket prefix",
		})
		return Result{Report: rep, ExitCode: output.ExitDrift}
	}

	manifest, members, err := loadAndVerifyArchive(prof, localArchive, opts.KeyFile)
	if err != nil {
		rep.Status = "fail"
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.verify",
			Status:  "fail",
			Message: redact.Error(err),
			Remedy:  "Confirm the archive path, recovery key, and that the archive was not corrupted or tampered with",
		})
		return Result{Report: rep, ExitCode: output.ExitDrift}
	}

	if sourceURI != "" {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "backup.source",
			Status:  "pass",
			Message: fmt.Sprintf("Downloaded remote archive %s into 0600 temp file", sourceURI),
		})
	}
	rep.Checks = append(rep.Checks, output.Check{
		ID:      "backup.authenticity",
		Status:  "pass",
		Message: fmt.Sprintf("Authenticated AES-256-GCM bundle and verified %d file checksum(s)", len(manifest.Files)),
	})

	// Check required contents.
	failed := false
	if prof.Postgres != nil {
		if len(members["postgres.dump"]) == 0 {
			failed = true
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "backup.postgres",
				Status:  "fail",
				Message: "Backup is missing required postgres.dump",
				Remedy:  "Create a fresh backup with PostgreSQL export enabled",
			})
		} else {
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "backup.postgres",
				Status:  "pass",
				Message: fmt.Sprintf("postgres.dump present (%d bytes, service=%s)", len(members["postgres.dump"]), manifest.PostgresService),
			})
		}
	}
	if prof.Backup != nil {
		for _, name := range prof.Backup.IncludeStorage {
			mName := "storage/" + name + ".tar.gz"
			if _, ok := members[mName]; !ok {
				failed = true
				rep.Checks = append(rep.Checks, output.Check{
					ID:      "backup.storage." + name,
					Status:  "fail",
					Message: fmt.Sprintf("Backup is missing required storage archive %s", mName),
					Remedy:  "Verify backup.includeStorage matches the profile and create a fresh backup",
				})
			} else {
				rep.Checks = append(rep.Checks, output.Check{
					ID:      "backup.storage." + name,
					Status:  "pass",
					Message: fmt.Sprintf("Storage archive %s present and verified", mName),
				})
			}
		}

		// Freshness check.
		if prof.Backup.MaxAgeHours > 0 {
			nowFn := opts.Now
			if nowFn == nil {
				nowFn = func() time.Time { return time.Now().UTC() }
			}
			age := nowFn().Sub(manifest.CreatedAt)
			maxAge := time.Duration(prof.Backup.MaxAgeHours) * time.Hour
			if age > maxAge {
				failed = true
				rep.Checks = append(rep.Checks, output.Check{
					ID:      "backup.freshness",
					Status:  "fail",
					Message: fmt.Sprintf("Backup age %s exceeds maxAgeHours=%d", age.Round(time.Minute), prof.Backup.MaxAgeHours),
					Remedy:  "Run a new backup and verify scheduled backups are healthy",
				})
			} else {
				rep.Checks = append(rep.Checks, output.Check{
					ID:      "backup.freshness",
					Status:  "pass",
					Message: fmt.Sprintf("Backup created %s (%s ago, limit %dh)", manifest.CreatedAt.Format(time.RFC3339), age.Round(time.Second), prof.Backup.MaxAgeHours),
				})
			}
		}
	}

	if failed {
		rep.Status = "fail"
		return Result{Report: rep, ExitCode: output.ExitDrift}
	}
	rep.Status = "ok"
	return Result{Report: rep, ExitCode: output.ExitOK}
}

// Restore defaults to preview (dry-run). With Execute=true, verifies authenticity, refuses
// nonempty storage or database targets, keeps the app stopped, restores files & Postgres,
// and records the tested restore timestamp. Supports local paths, s3:// URIs, or --latest.
func (e *Engine) Restore(ctx context.Context, prof profile.Profile, opts RestoreOptions) Result {
	rep := output.NewReport("restore", prof.App)
	localArchive, sourceURI, cleanup, err := e.resolveArchiveToLocal(ctx, prof, opts.ArchivePath, opts.Latest, opts.S3EnvFile, opts.S3EnvFileExplicit)
	if cleanup != nil {
		defer cleanup()
	}
	archiveDisplay := opts.ArchivePath
	if sourceURI != "" {
		archiveDisplay = sourceURI
	}
	if err != nil {
		rep.Status = "fail"
		rep.Blockers = append(rep.Blockers, output.Blocker{
			Code:     "RESTORE_ARCHIVE_INVALID",
			Resource: "archive:" + archiveDisplay,
			Message:  redact.Error(err),
			Remedy:   "Verify --archive / --latest, S3 credentials, and archive availability",
		})
		return Result{Report: rep, ExitCode: output.ExitDrift}
	}

	manifest, members, err := loadAndVerifyArchive(prof, localArchive, opts.KeyFile)
	if err != nil {
		rep.Status = "fail"
		rep.Blockers = append(rep.Blockers, output.Blocker{
			Code:     "RESTORE_ARCHIVE_INVALID",
			Resource: "archive:" + archiveDisplay,
			Message:  redact.Error(err),
			Remedy:   "Verify the archive integrity and recovery key before restoring",
		})
		return Result{Report: rep, ExitCode: output.ExitDrift}
	}
	if sourceURI != "" {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "restore.source",
			Status:  "pass",
			Message: fmt.Sprintf("Downloaded remote archive %s into 0600 temp file", sourceURI),
		})
	}
	rep.Checks = append(rep.Checks, output.Check{
		ID:      "restore.authenticity",
		Status:  "pass",
		Message: fmt.Sprintf("Verified encrypted backup for %s created %s", manifest.App, manifest.CreatedAt.Format(time.RFC3339)),
	})

	// Refuse nonempty storage targets in v1.
	for _, name := range manifest.IncludedStorage {
		hostDir := e.hostPath(prof, name)
		entries, err := os.ReadDir(hostDir)
		if err != nil {
			if os.IsNotExist(err) {
				rep.Blockers = append(rep.Blockers, output.Blocker{
					Code:     "RESTORE_TARGET_MISSING",
					Resource: "dir:" + hostDir,
					Message:  fmt.Sprintf("Target directory %s does not exist", hostDir),
					Remedy:   "Run `sudo aura-deploy apply --file <profile.yaml>` first to provision empty managed directories",
				})
			} else {
				rep.Blockers = append(rep.Blockers, output.Blocker{
					Code:     "RESTORE_TARGET_UNREADABLE",
					Resource: "dir:" + hostDir,
					Message:  redact.Error(err),
					Remedy:   "Check directory permissions and run with sudo",
				})
			}
			continue
		}
		if len(entries) > 0 {
			rep.Blockers = append(rep.Blockers, output.Blocker{
				Code:     "RESTORE_TARGET_NONEMPTY",
				Resource: "dir:" + hostDir,
				Message:  fmt.Sprintf("Target directory %s is not empty (%d entries); v1 restore refuses nonempty targets", hostDir, len(entries)),
				Remedy:   "Restore only into freshly provisioned empty directories on a replacement host",
			})
		} else {
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "restore.target." + name,
				Status:  "pass",
				Message: fmt.Sprintf("Target directory %s is empty and ready", hostDir),
			})
		}
	}

	// Refuse nonempty Postgres database in v1.
	if prof.Postgres != nil && len(members["postgres.dump"]) > 0 {
		empty, err := e.isPostgresEmpty(ctx, prof.Postgres.Service)
		if err != nil {
			rep.Blockers = append(rep.Blockers, output.Blocker{
				Code:     "RESTORE_DB_CHECK_FAILED",
				Resource: "postgres:" + prof.Postgres.Service,
				Message:  fmt.Sprintf("Could not verify whether Postgres service %s is empty: %s", prof.Postgres.Service, redact.Error(err)),
				Remedy:   fmt.Sprintf("Ensure Postgres service %s exists and is running", prof.Postgres.Service),
			})
		} else if !empty {
			rep.Blockers = append(rep.Blockers, output.Blocker{
				Code:     "RESTORE_DB_NONEMPTY",
				Resource: "postgres:" + prof.Postgres.Service,
				Message:  fmt.Sprintf("Postgres service %s already contains tables; v1 restore refuses nonempty targets", prof.Postgres.Service),
				Remedy:   "Restore into an empty provisioned database only",
			})
		} else {
			rep.Checks = append(rep.Checks, output.Check{
				ID:      "restore.target.postgres",
				Status:  "pass",
				Message: fmt.Sprintf("Postgres service %s is empty and ready", prof.Postgres.Service),
			})
		}
	}

	// Build ordered restore plan.
	order := 1
	for _, name := range manifest.IncludedStorage {
		rep.Changes = append(rep.Changes, output.Change{
			Order:    order,
			Resource: "dir:" + e.hostPath(prof, name),
			Action:   "restore_storage",
			Before:   "empty",
			After:    "restored from storage/" + name + ".tar.gz",
			Summary:  fmt.Sprintf("Extract storage/%s.tar.gz into %s (owner %d:%d)", name, e.hostPath(prof, name), *prof.Runtime.UID, *prof.Runtime.GID),
		})
		order++
	}
	if prof.Postgres != nil && len(members["postgres.dump"]) > 0 {
		rep.Changes = append(rep.Changes, output.Change{
			Order:    order,
			Resource: "postgres:" + prof.Postgres.Service,
			Action:   "restore_postgres",
			Before:   "empty",
			After:    fmt.Sprintf("imported (%d bytes)", len(members["postgres.dump"])),
			Summary:  fmt.Sprintf("Import postgres.dump into %s", prof.Postgres.Service),
		})
	}

	if len(rep.Blockers) > 0 {
		rep.Status = "blocked"
		return Result{Report: rep, ExitCode: output.ExitDrift}
	}

	if !opts.Execute {
		rep.Status = "ok"
		rep.NextSteps = append(rep.NextSteps,
			fmt.Sprintf("Preview passed. Re-run with --execute to perform restore: sudo aura-deploy restore --file <profile.yaml> --archive %s --key-file <key> --execute", opts.ArchivePath),
		)
		return Result{Report: rep, ExitCode: output.ExitOK}
	}

	// Keep app stopped while restoring data and database.
	_ = e.Runner.Run(ctx, "dokku", "ps:stop", prof.App)

	uid := *prof.Runtime.UID
	gid := *prof.Runtime.GID
	for _, name := range manifest.IncludedStorage {
		hostDir := e.hostPath(prof, name)
		tarBytes := members["storage/"+name+".tar.gz"]
		if err := extractDirectory(tarBytes, hostDir, uid, gid); err != nil {
			rep.Status = "error"
			rep.Error = fmt.Sprintf("restore storage %s: %s", name, redact.Error(err))
			return Result{Report: rep, ExitCode: output.ExitError}
		}
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "restore.applied." + name,
			Status:  "pass",
			Message: fmt.Sprintf("Restored storage %s into %s", name, hostDir),
		})
	}

	if prof.Postgres != nil && len(members["postgres.dump"]) > 0 {
		if err := e.importPostgres(ctx, prof.Postgres.Service, members["postgres.dump"]); err != nil {
			rep.Status = "error"
			rep.Error = fmt.Sprintf("import postgres %s: %s", prof.Postgres.Service, redact.Error(err))
			return Result{Report: rep, ExitCode: output.ExitError}
		}
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "restore.applied.postgres",
			Status:  "pass",
			Message: fmt.Sprintf("Imported PostgreSQL dump into %s", prof.Postgres.Service),
		})
	}

	now := time.Now().UTC()
	state, _ := LoadState(e.StateDir, prof.App)
	state.App = prof.App
	state.LastTestedRestore = &now
	state.LastRestoredArchive = archiveDisplay
	_ = saveState(e.StateDir, state)

	rep.Status = "ok"
	rep.NextSteps = append(rep.NextSteps,
		"Restore required secret config keys from your separate secret store (dokku config:set --no-restart ...)",
		"Deploy the selected app revision via normal Git push (or start app after verifying migrations)",
		"Run: aura-deploy doctor --file <profile.yaml> --probe-write",
	)
	return Result{Report: rep, ExitCode: output.ExitOK}
}

func (e *Engine) resolveS3Store(prof profile.Profile, envFile string, explicit bool) (s3store.ObjectStore, error) {
	if e.S3Store != nil {
		return e.S3Store, nil
	}
	if prof.Backup == nil || prof.Backup.S3 == nil {
		return nil, errors.New("backup.s3 is not configured in profile")
	}
	euid := os.Geteuid()
	if e.GetEUID != nil {
		euid = e.GetEUID()
	}
	creds, err := s3store.LoadCredentials(envFile, explicit, e.EnvFS, euid)
	if err != nil {
		return nil, err
	}
	return s3store.NewAWSClient(*prof.Backup.S3, creds)
}

func (e *Engine) resolveArchiveToLocal(
	ctx context.Context,
	prof profile.Profile,
	archivePath string,
	latest bool,
	envFile string,
	explicit bool,
) (localPath string, remoteURI string, cleanup func(), err error) {
	if latest && strings.TrimSpace(archivePath) != "" {
		return "", "", nil, errors.New("cannot specify both --archive and --latest")
	}
	if !latest && strings.TrimSpace(archivePath) == "" {
		return "", "", nil, errors.New("either --archive or --latest is required")
	}

	var bucket, key string
	if latest {
		if prof.Backup == nil || prof.Backup.S3 == nil {
			return "", "", nil, errors.New("--latest requires backup.s3 in profile")
		}
		store, err := e.resolveS3Store(prof, envFile, explicit)
		if err != nil {
			return "", "", nil, err
		}
		s3Spec := *prof.Backup.S3
		prefix := s3Spec.EffectivePrefix(prof.App) + "/"
		objs, err := listEncryptedObjects(ctx, store, s3Spec.Bucket, prefix)
		if err != nil {
			return "", "", nil, err
		}
		if len(objs) == 0 {
			return "", "", nil, fmt.Errorf("no encrypted backups found under %s", s3store.FormatS3URI(s3Spec.Bucket, prefix))
		}
		bucket = s3Spec.Bucket
		key = objs[0].Key
		return downloadToTemp(ctx, store, bucket, key)
	}

	if b, k, ok := s3store.ParseS3URI(archivePath); ok {
		store, err := e.resolveS3Store(prof, envFile, explicit)
		if err != nil {
			return "", "", nil, err
		}
		return downloadToTemp(ctx, store, b, k)
	}
	return archivePath, "", nil, nil
}

func downloadToTemp(ctx context.Context, store s3store.ObjectStore, bucket, key string) (string, string, func(), error) {
	tmpDir, err := os.MkdirTemp("", "aura-deploy-dl-*")
	if err != nil {
		return "", "", nil, err
	}
	_ = os.Chmod(tmpDir, 0o700)
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	dstPath := filepath.Join(tmpDir, "archive.enc")
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	_, getErr := store.GetObject(ctx, bucket, key, f)
	closeErr := f.Close()
	if getErr != nil {
		cleanup()
		return "", "", nil, getErr
	}
	if closeErr != nil {
		cleanup()
		return "", "", nil, closeErr
	}
	return dstPath, s3store.FormatS3URI(bucket, key), cleanup, nil
}

func listEncryptedObjects(ctx context.Context, store s3store.ObjectStore, bucket, prefix string) ([]s3store.ObjectInfo, error) {
	all, err := store.ListObjects(ctx, bucket, prefix)
	if err != nil {
		return nil, err
	}
	var filtered []s3store.ObjectInfo
	for _, o := range all {
		if strings.HasSuffix(o.Key, ".enc") {
			filtered = append(filtered, o)
		}
	}
	s3store.SortNewestFirst(filtered)
	return filtered, nil
}

func pruneOldObjects(ctx context.Context, store s3store.ObjectStore, bucket, prefix, keepKey string, now time.Time, retentionDays int) (int, error) {
	objs, err := listEncryptedObjects(ctx, store, bucket, prefix)
	if err != nil {
		return 0, err
	}
	cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)
	pruned := 0
	for _, o := range objs {
		if o.Key == keepKey {
			continue
		}
		if !o.LastModified.IsZero() && o.LastModified.Before(cutoff) {
			if err := store.DeleteObject(ctx, bucket, o.Key); err != nil {
				return pruned, err
			}
			pruned++
		}
	}
	return pruned, nil
}

func (e *Engine) exportPostgres(ctx context.Context, service string) ([]byte, error) {
	if e.PGExportFunc != nil {
		return e.PGExportFunc(ctx, service)
	}
	res := e.Runner.Run(ctx, "dokku", "postgres:export", service)
	if res.Err != nil {
		return nil, fmt.Errorf("%s", firstNonEmpty(res.Stderr, res.Err.Error()))
	}
	return []byte(res.Stdout), nil
}

func (e *Engine) isPostgresEmpty(ctx context.Context, service string) (bool, error) {
	if e.PGIsEmptyFunc != nil {
		return e.PGIsEmptyFunc(ctx, service)
	}
	// Check public table count using dokku postgres:connect via stdin.
	cmd := exec.CommandContext(ctx, "/usr/bin/dokku", "postgres:connect", service)
	cmd.Stdin = strings.NewReader("SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public';\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return false, fmt.Errorf("%s", firstNonEmpty(stderr.String(), err.Error()))
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		trimmed := strings.TrimSpace(line)
		if n, err := strconv.Atoi(trimmed); err == nil {
			return n == 0, nil
		}
	}
	return false, fmt.Errorf("could not parse table count from postgres:connect output")
}

func (e *Engine) importPostgres(ctx context.Context, service string, dump []byte) error {
	if e.PGImportFunc != nil {
		return e.PGImportFunc(ctx, service, dump)
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/dokku", "postgres:import", service)
	cmd.Stdin = bytes.NewReader(dump)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s", firstNonEmpty(stderr.String(), err.Error()))
	}
	return nil
}

func readKeyFile(keyFile string) ([]byte, error) {
	if strings.TrimSpace(keyFile) == "" {
		return nil, errors.New("--key-file is required (never pass encryption keys on the command line)")
	}
	fi, err := os.Lstat(keyFile)
	if err != nil {
		return nil, fmt.Errorf("stat key file %s: %w", keyFile, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("key file %s must not be a symlink", keyFile)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("key file %s has overly broad permissions %04o (require 0600 or 0400)", keyFile, fi.Mode().Perm())
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	key := bytes.TrimSpace(raw)
	if len(key) < 16 {
		return nil, errors.New("key file must contain at least 16 bytes of key material")
	}
	return key, nil
}

func deriveAESKey(keyMaterial, salt []byte) []byte {
	h := sha256.New()
	h.Write([]byte("aura-deploy-backup-v1:"))
	h.Write(salt)
	h.Write(keyMaterial)
	return h.Sum(nil)
}

func encryptBundle(plaintext, keyMaterial []byte) ([]byte, error) {
	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aesKey := deriveAESKey(keyMaterial, salt)
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	aad := append([]byte(BundleMagic), salt...)
	ciphertext := gcm.Seal(nil, nonce, plaintext, aad)

	var out bytes.Buffer
	out.WriteString(BundleMagic)
	out.Write(salt)
	out.Write(nonce)
	out.Write(ciphertext)
	return out.Bytes(), nil
}

func decryptBundle(data, keyMaterial []byte) ([]byte, error) {
	headerLen := len(BundleMagic) + saltSize + nonceSize
	if len(data) < headerLen+16 {
		return nil, errors.New("invalid backup archive: file too small or truncated")
	}
	if string(data[:len(BundleMagic)]) != BundleMagic {
		return nil, errors.New("invalid backup archive: unrecognized header magic")
	}
	salt := data[len(BundleMagic) : len(BundleMagic)+saltSize]
	nonce := data[len(BundleMagic)+saltSize : headerLen]
	ciphertext := data[headerLen:]

	aesKey := deriveAESKey(keyMaterial, salt)
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	aad := append([]byte(BundleMagic), salt...)
	plain, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, errors.New("backup authentication failed: wrong key or corrupted/tampered archive")
	}
	return plain, nil
}

func loadAndVerifyArchive(prof profile.Profile, archivePath, keyFile string) (Manifest, map[string][]byte, error) {
	if strings.TrimSpace(archivePath) == "" {
		return Manifest{}, nil, errors.New("--archive is required")
	}
	keyMaterial, err := readKeyFile(keyFile)
	if err != nil {
		return Manifest{}, nil, err
	}
	enc, err := os.ReadFile(archivePath)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("read archive %s: %w", archivePath, err)
	}
	plain, err := decryptBundle(enc, keyMaterial)
	if err != nil {
		return Manifest{}, nil, err
	}
	members, err := unpackBundle(plain)
	if err != nil {
		return Manifest{}, nil, err
	}
	rawManifest, ok := members["manifest.json"]
	if !ok || len(rawManifest) > maxManifestBytes {
		return Manifest{}, nil, errors.New("backup archive missing valid manifest.json")
	}
	var manifest Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		return Manifest{}, nil, fmt.Errorf("decode manifest.json: %w", err)
	}
	if manifest.SchemaVersion != ManifestSchemaV1 {
		return Manifest{}, nil, fmt.Errorf("unsupported backup schema %q", manifest.SchemaVersion)
	}
	if manifest.App != prof.App {
		return Manifest{}, nil, fmt.Errorf("backup belongs to app %q, profile is for %q", manifest.App, prof.App)
	}
	for name, expected := range manifest.Files {
		b, exists := members[name]
		if !exists {
			return Manifest{}, nil, fmt.Errorf("manifest references missing archive member %q", name)
		}
		actual := digestBytes(b)
		if actual.SHA256 != expected.SHA256 || actual.Size != expected.Size {
			return Manifest{}, nil, fmt.Errorf("checksum mismatch for %q", name)
		}
	}
	return manifest, members, nil
}

func packBundle(members map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range members {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o600,
			Size: int64(len(data)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func unpackBundle(data []byte) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decompress backup bundle: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	out := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read backup bundle tar: %w", err)
		}
		if strings.Contains(hdr.Name, "..") || strings.HasPrefix(hdr.Name, "/") {
			return nil, fmt.Errorf("unsafe archive member path %q", hdr.Name)
		}
		if hdr.Size > maxExtractedFileLen {
			return nil, fmt.Errorf("archive member %q exceeds size limit", hdr.Name)
		}
		b, err := io.ReadAll(io.LimitReader(tr, maxExtractedFileLen))
		if err != nil {
			return nil, err
		}
		out[hdr.Name] = b
	}
	return out, nil
}

func archiveDirectory(root string) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	err := filepath.Walk(root, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		// Exclude temporary workspaces, disposable caches, and cookies by default (PRD Section 8).
		base := path.Base(rel)
		if info.IsDir() && (base == "tmp" || base == "raw" || base == ".cache") {
			return filepath.SkipDir
		}
		if strings.HasSuffix(base, ".tmp") || strings.HasPrefix(base, "cookies") {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to archive symlink %s", rel)
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = rel
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.IsDir() {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			_ = f.Close()
			if copyErr != nil {
				return copyErr
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func extractDirectory(tarBytes []byte, destDir string, uid, gid int) error {
	gz, err := gzip.NewReader(bytes.NewReader(tarBytes))
	if err != nil {
		return fmt.Errorf("open storage archive: %w", err)
	}
	defer gz.Close()

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read storage tar: %w", err)
		}
		clean := filepath.Clean(hdr.Name)
		if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || strings.Contains(clean, "../") {
			return fmt.Errorf("unsafe path in storage archive: %q", hdr.Name)
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			return fmt.Errorf("refusing symlink/hardlink in storage archive: %q", hdr.Name)
		}
		target := filepath.Join(absDest, clean)
		if !strings.HasPrefix(target, absDest+string(filepath.Separator)) {
			return fmt.Errorf("archive path escapes destination: %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			mode := os.FileMode(hdr.Mode).Perm() &^ 0o007
			if mode == 0 {
				mode = 0o750
			}
			if err := os.MkdirAll(target, mode); err != nil {
				return err
			}
			_ = os.Chown(target, uid, gid)
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode).Perm() &^ 0o007
			if mode == 0 {
				mode = 0o640
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, io.LimitReader(tr, maxExtractedFileLen))
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			_ = os.Chown(target, uid, gid)
		}
	}
	return nil
}

func digestBytes(b []byte) FileDigest {
	sum := sha256.Sum256(b)
	return FileDigest{
		SHA256: hex.EncodeToString(sum[:]),
		Size:   int64(len(b)),
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
