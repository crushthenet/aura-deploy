package profile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	APIVersionV1 = "aura-deploy/v1"
	ManagedRoot  = "/var/lib/aura-deploy/apps"
)

var (
	appNameRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	storageNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	serviceNameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	processNameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	configKeyRe   = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	octalModeRe   = regexp.MustCompile(`^0[0-7]{3}$`)
	s3BucketRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	s3RegionRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

	sensitivePaths = []string{
		"/",
		"/bin",
		"/boot",
		"/dev",
		"/etc",
		"/lib",
		"/lib64",
		"/proc",
		"/root",
		"/run",
		"/sbin",
		"/sys",
		"/usr",
		"/var/lib/docker",
		"/var/lib/dokku",
		"/var/run",
	}
)

// Profile declares the desired host preparation state for a single Dokku app.
type Profile struct {
	APIVersion         string        `yaml:"apiVersion"`
	App                string        `yaml:"app"`
	Scheduler          string        `yaml:"scheduler"`
	CreateAppIfMissing bool          `yaml:"createAppIfMissing"`
	Runtime            RuntimeSpec   `yaml:"runtime"`
	Storage            []StorageSpec `yaml:"storage"`
	Postgres           *PostgresSpec `yaml:"postgres,omitempty"`
	RequiredConfigKeys []string      `yaml:"requiredConfigKeys,omitempty"`
	Processes          []string      `yaml:"processes"`
	HealthPath         string        `yaml:"healthPath,omitempty"`
	Backup             *BackupSpec   `yaml:"backup,omitempty"`
}

// RuntimeSpec pins the numeric UID/GID used inside the deployed container.
type RuntimeSpec struct {
	UID *int `yaml:"uid"`
	GID *int `yaml:"gid"`
}

// StorageSpec declares a managed persistent host mount for the app.
type StorageSpec struct {
	Name          string `yaml:"name"`
	ContainerPath string `yaml:"containerPath"`
	Access        string `yaml:"access"`
	Mode          string `yaml:"mode"`
}

// PostgresSpec declares expected Dokku PostgreSQL service wiring.
type PostgresSpec struct {
	Service   string `yaml:"service"`
	Provision bool   `yaml:"provision"`
}

// BackupSpec declares backup inclusion, freshness targets, and optional S3-compatible offsite target.
type BackupSpec struct {
	IncludeStorage []string      `yaml:"includeStorage,omitempty"`
	MaxAgeHours    int           `yaml:"maxAgeHours,omitempty"`
	S3             *S3BackupSpec `yaml:"s3,omitempty"`
}

// S3BackupSpec holds non-secret S3-compatible destination metadata (never credentials).
type S3BackupSpec struct {
	Bucket         string `yaml:"bucket"`
	Prefix         string `yaml:"prefix,omitempty"`
	Endpoint       string `yaml:"endpoint,omitempty"`
	Region         string `yaml:"region"`
	ForcePathStyle bool   `yaml:"forcePathStyle,omitempty"`
	RetentionDays  int    `yaml:"retentionDays,omitempty"`
}

// EffectivePrefix returns the normalized key prefix, defaulting to app when omitted.
func (s S3BackupSpec) EffectivePrefix(app string) string {
	if strings.TrimSpace(s.Prefix) != "" {
		return strings.Trim(s.Prefix, "/")
	}
	return app
}

// LoadFile reads, strictly decodes, and validates a profile YAML file.
func LoadFile(filePath string) (Profile, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return Profile{}, fmt.Errorf("read profile %s: %w", filePath, err)
	}
	return Decode(bytes.NewReader(data))
}

// Decode strictly decodes a single YAML document and validates the resulting Profile.
func Decode(r io.Reader) (Profile, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)

	var p Profile
	if err := dec.Decode(&p); err != nil {
		return Profile{}, fmt.Errorf("decode profile YAML: %w", err)
	}

	// Reject multi-document YAML streams.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return Profile{}, errors.New("decode profile YAML: multiple YAML documents are not allowed")
		}
		return Profile{}, fmt.Errorf("decode profile YAML: trailing content: %w", err)
	}

	if err := p.Validate(); err != nil {
		return Profile{}, err
	}
	return p, nil
}

// HostPath returns the derived managed host directory for a declared storage entry.
func (p Profile) HostPath(storageName string) string {
	return path.Join(ManagedRoot, p.App, storageName)
}

// ParseMode parses a validated 4-digit octal mode string (e.g. "0750").
func ParseMode(modeStr string) (os.FileMode, error) {
	if !octalModeRe.MatchString(modeStr) {
		return 0, fmt.Errorf("mode %q must be a 4-digit octal string like \"0750\"", modeStr)
	}
	v, err := strconv.ParseUint(modeStr, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("parse mode %q: %w", modeStr, err)
	}
	return os.FileMode(v), nil
}

// Validate checks every profile constraint before any discovery or mutation occurs.
func (p Profile) Validate() error {
	var errs []string

	if p.APIVersion != APIVersionV1 {
		errs = append(errs, fmt.Sprintf("apiVersion must be %q (got %q)", APIVersionV1, p.APIVersion))
	}
	if !appNameRe.MatchString(p.App) {
		errs = append(errs, fmt.Sprintf("app %q must match %s", p.App, appNameRe.String()))
	}
	if p.Scheduler != "docker-local" {
		errs = append(errs, fmt.Sprintf("scheduler must be \"docker-local\" (got %q)", p.Scheduler))
	}

	if p.Runtime.UID == nil {
		errs = append(errs, "runtime.uid is required")
	} else if *p.Runtime.UID < 1 || *p.Runtime.UID > 65534 {
		errs = append(errs, fmt.Sprintf("runtime.uid must be between 1 and 65534 (got %d)", *p.Runtime.UID))
	}
	if p.Runtime.GID == nil {
		errs = append(errs, "runtime.gid is required")
	} else if *p.Runtime.GID < 1 || *p.Runtime.GID > 65534 {
		errs = append(errs, fmt.Sprintf("runtime.gid must be between 1 and 65534 (got %d)", *p.Runtime.GID))
	}

	storageNames := make(map[string]bool, len(p.Storage))
	containerPaths := make([]string, 0, len(p.Storage))
	for i, st := range p.Storage {
		prefix := fmt.Sprintf("storage[%d]", i)
		if !storageNameRe.MatchString(st.Name) {
			errs = append(errs, fmt.Sprintf("%s.name %q must match %s", prefix, st.Name, storageNameRe.String()))
		} else if storageNames[st.Name] {
			errs = append(errs, fmt.Sprintf("%s.name %q is duplicated", prefix, st.Name))
		} else {
			storageNames[st.Name] = true
		}

		if err := validateContainerPath(st.ContainerPath); err != nil {
			errs = append(errs, fmt.Sprintf("%s.containerPath: %v", prefix, err))
		} else {
			for _, prev := range containerPaths {
				if pathsOverlap(prev, st.ContainerPath) {
					errs = append(errs, fmt.Sprintf("%s.containerPath %q overlaps with %q", prefix, st.ContainerPath, prev))
				}
			}
			containerPaths = append(containerPaths, st.ContainerPath)
		}

		if st.Access != "rw" && st.Access != "ro" {
			errs = append(errs, fmt.Sprintf("%s.access must be \"rw\" or \"ro\" (got %q)", prefix, st.Access))
		}

		mode, err := ParseMode(st.Mode)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s.%v", prefix, err))
		} else {
			if mode&0o007 != 0 {
				errs = append(errs, fmt.Sprintf("%s.mode %q must not grant world access", prefix, st.Mode))
			}
			if mode&0o7000 != 0 {
				errs = append(errs, fmt.Sprintf("%s.mode %q must not set setuid/setgid/sticky bits", prefix, st.Mode))
			}
			if mode&0o700 != 0o700 {
				errs = append(errs, fmt.Sprintf("%s.mode %q must grant owner rwx (0700)", prefix, st.Mode))
			}
		}
	}

	if p.Postgres != nil {
		if !serviceNameRe.MatchString(p.Postgres.Service) {
			errs = append(errs, fmt.Sprintf("postgres.service %q must match %s", p.Postgres.Service, serviceNameRe.String()))
		}
	}

	seenKeys := make(map[string]bool, len(p.RequiredConfigKeys))
	for i, k := range p.RequiredConfigKeys {
		if !configKeyRe.MatchString(k) {
			errs = append(errs, fmt.Sprintf("requiredConfigKeys[%d] %q must match %s", i, k, configKeyRe.String()))
		} else if seenKeys[k] {
			errs = append(errs, fmt.Sprintf("requiredConfigKeys[%d] %q is duplicated", i, k))
		} else {
			seenKeys[k] = true
		}
	}

	if len(p.Processes) == 0 {
		errs = append(errs, "processes must include at least one process type (e.g. web)")
	}
	seenProcs := make(map[string]bool, len(p.Processes))
	for i, proc := range p.Processes {
		if !processNameRe.MatchString(proc) {
			errs = append(errs, fmt.Sprintf("processes[%d] %q must match %s", i, proc, processNameRe.String()))
		} else if seenProcs[proc] {
			errs = append(errs, fmt.Sprintf("processes[%d] %q is duplicated", i, proc))
		} else {
			seenProcs[proc] = true
		}
	}

	if p.HealthPath != "" {
		if !strings.HasPrefix(p.HealthPath, "/") || strings.ContainsAny(p.HealthPath, " \t\r\n") || strings.Contains(p.HealthPath, "..") {
			errs = append(errs, fmt.Sprintf("healthPath %q must be a normalized path starting with '/'", p.HealthPath))
		}
	}

	if p.Backup != nil {
		if p.Backup.MaxAgeHours < 0 {
			errs = append(errs, fmt.Sprintf("backup.maxAgeHours must be >= 0 (got %d)", p.Backup.MaxAgeHours))
		}
		seenInc := make(map[string]bool, len(p.Backup.IncludeStorage))
		for i, name := range p.Backup.IncludeStorage {
			if !storageNames[name] {
				errs = append(errs, fmt.Sprintf("backup.includeStorage[%d] %q does not match any declared storage entry", i, name))
			} else if seenInc[name] {
				errs = append(errs, fmt.Sprintf("backup.includeStorage[%d] %q is duplicated", i, name))
			} else {
				seenInc[name] = true
			}
		}
		if p.Backup.S3 != nil {
			errs = append(errs, validateS3Backup(*p.Backup.S3)...)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid profile:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

func validateContainerPath(p string) error {
	if p == "" {
		return errors.New("must not be empty")
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("%q must be an absolute path", p)
	}
	if strings.ContainsAny(p, " \t\r\n:") {
		return fmt.Errorf("%q must not contain whitespace or ':'", p)
	}
	if strings.Contains(p, "..") {
		return fmt.Errorf("%q must not contain path traversal ('..')", p)
	}
	cleaned := path.Clean(p)
	if cleaned != p {
		return fmt.Errorf("%q must be normalized (expected %q)", p, cleaned)
	}
	for _, forbidden := range sensitivePaths {
		if p == forbidden {
			return fmt.Errorf("%q is a sensitive host/system path", p)
		}
		if forbidden != "/" && strings.HasPrefix(p, forbidden+"/") {
			return fmt.Errorf("%q is inside sensitive system path %q", p, forbidden)
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func validateS3Backup(s S3BackupSpec) []string {
	var errs []string
	if !s3BucketRe.MatchString(s.Bucket) || strings.Contains(s.Bucket, "..") {
		errs = append(errs, fmt.Sprintf("backup.s3.bucket %q must be a valid S3 bucket name", s.Bucket))
	}
	if s.Prefix != "" {
		if strings.ContainsAny(s.Prefix, " \t\r\n") || strings.Contains(s.Prefix, "..") || strings.HasPrefix(s.Prefix, "/") || strings.HasSuffix(s.Prefix, "/") || path.Clean(s.Prefix) != s.Prefix {
			errs = append(errs, fmt.Sprintf("backup.s3.prefix %q must be a normalized relative prefix without leading/trailing '/' or '..'", s.Prefix))
		}
	}
	if s.Endpoint != "" {
		u, err := url.Parse(s.Endpoint)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			errs = append(errs, fmt.Sprintf("backup.s3.endpoint %q must be a valid http:// or https:// URL", s.Endpoint))
		} else if u.User != nil {
			errs = append(errs, "backup.s3.endpoint must not embed credentials")
		}
	}
	if !s3RegionRe.MatchString(s.Region) {
		errs = append(errs, fmt.Sprintf("backup.s3.region %q must be a valid region identifier (e.g. nyc3, us-east-1, auto)", s.Region))
	}
	if s.RetentionDays < 0 {
		errs = append(errs, fmt.Sprintf("backup.s3.retentionDays must be >= 0 (got %d)", s.RetentionDays))
	}
	return errs
}
