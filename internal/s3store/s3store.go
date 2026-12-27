package s3store

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/profile"
	"github.com/crushthenet/aura-deploy/internal/redact"
)

const DefaultEnvFile = "/etc/aura-deploy/s3.env"

// Credentials holds S3-compatible credentials loaded from a 0600 env file or environment.
// Values must never be serialized to JSON, logged, or placed in YAML profiles.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	Endpoint        string
	Region          string
	Source          string // "env-file" or "environment"
}

// ObjectInfo describes one remote object returned by ListObjectsV2.
type ObjectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
	ETag         string
}

// ObjectStore defines the ONLY S3 operations aura-deploy is permitted to call.
// ListBuckets, HeadBucket, and CreateBucket are intentionally absent so bucket-scoped
// credentials (e.g., DigitalOcean Spaces scoped keys) work without elevated permissions.
type ObjectStore interface {
	PutObject(ctx context.Context, bucket, key string, body io.ReadSeeker, size int64) (etag string, err error)
	ListObjects(ctx context.Context, bucket, prefix string) ([]ObjectInfo, error)
	GetObject(ctx context.Context, bucket, key string, dst io.Writer) (int64, error)
	DeleteObject(ctx context.Context, bucket, key string) error
}

// ValidateEnvFile enforces strict permission hygiene on the S3 credentials env file:
// no symlinks, no group/world read/write/exec bits (must be 0600 or 0400), and root-owned when euid==0.
func ValidateEnvFile(fs fsx.FS, envPath string, euid int) error {
	info := fs.Lstat(envPath)
	switch info.Presence {
	case fsx.PresenceAbsent:
		return os.ErrNotExist
	case fsx.PresencePermissionDenied:
		return fmt.Errorf("permission denied accessing S3 env file %s", envPath)
	case fsx.PresenceUnknown:
		return fmt.Errorf("could not inspect S3 env file %s: %s", envPath, redact.Text(info.Err))
	}
	if info.IsSymlink {
		return fmt.Errorf("S3 env file %s must not be a symlink", envPath)
	}
	if info.IsDir {
		return fmt.Errorf("S3 env file %s is a directory", envPath)
	}
	if info.Mode&0o077 != 0 {
		return fmt.Errorf("S3 env file %s has unsafe permissions %04o (require 0600 or 0400; no group/world access)", envPath, info.Mode)
	}
	if euid == 0 && info.UID != 0 {
		return fmt.Errorf("S3 env file %s is owned by uid %d; require root ownership (uid 0)", envPath, info.UID)
	}
	return nil
}

// LoadCredentials loads S3 credentials from a validated 0600 env file, falling back to
// process environment variables when the default env file is absent.
func LoadCredentials(envFile string, explicit bool, fs fsx.FS, euid int) (Credentials, error) {
	if strings.TrimSpace(envFile) == "" {
		envFile = DefaultEnvFile
	}
	if fs == nil {
		fs = fsx.OSFS{}
	}

	fileVals := map[string]string{}
	fromFile := false
	err := ValidateEnvFile(fs, envFile, euid)
	if err == nil {
		parsed, perr := parseEnvFile(envFile)
		if perr != nil {
			return Credentials{}, perr
		}
		fileVals = parsed
		fromFile = true
	} else if errors.Is(err, os.ErrNotExist) {
		if explicit {
			return Credentials{}, fmt.Errorf("S3 env file %s does not exist", envFile)
		}
	} else {
		return Credentials{}, err
	}

	lookup := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(fileVals[k]); v != "" {
				return v
			}
		}
		for _, k := range keys {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				return v
			}
		}
		return ""
	}

	creds := Credentials{
		AccessKeyID:     lookup("S3_ACCESS_KEY_ID", "AWS_ACCESS_KEY_ID"),
		SecretAccessKey: lookup("S3_SECRET_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY"),
		Endpoint:        lookup("S3_ENDPOINT"),
		Region:          lookup("S3_REGION", "AWS_REGION"),
		Source:          "environment",
	}
	if fromFile {
		creds.Source = "env-file"
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return Credentials{}, fmt.Errorf("missing S3 credentials (set S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY in %s or environment)", envFile)
	}
	return creds, nil
}

func parseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open S3 env file %s: %w", path, err)
	}
	defer f.Close()

	out := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.TrimSpace(line[idx+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read S3 env file %s: %w", path, err)
	}
	return out, nil
}

// AWSClient implements ObjectStore using github.com/aws/aws-sdk-go-v2/service/s3
// with bucket-scoped calls only (PutObject, ListObjectsV2, GetObject, DeleteObject).
type AWSClient struct {
	client *s3.Client
}

// NewAWSClient constructs a bucket-scoped S3-compatible client (DO Spaces, AWS S3, R2, B2, MinIO).
func NewAWSClient(spec profile.S3BackupSpec, creds Credentials) (*AWSClient, error) {
	region := spec.Region
	if region == "" {
		region = creds.Region
	}
	if region == "" {
		return nil, errors.New("S3 region is required")
	}
	endpoint := spec.Endpoint
	if endpoint == "" {
		endpoint = creds.Endpoint
	}

	awsCfg := aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, ""),
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = spec.ForcePathStyle
		// Required for broad S3-compatible provider support (DO Spaces, R2, B2, MinIO).
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	return &AWSClient{client: client}, nil
}

// PutObject uploads body to bucket/key and returns the normalized ETag.
func (c *AWSClient) PutObject(ctx context.Context, bucket, key string, body io.ReadSeeker, size int64) (string, error) {
	out, err := c.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(bucket),
		Key:           aws.String(key),
		Body:          body,
		ContentLength: aws.Int64(size),
		ContentType:   aws.String("application/octet-stream"),
	})
	if err != nil {
		return "", fmt.Errorf("S3 PutObject %s: %s", FormatS3URI(bucket, key), redact.Error(err))
	}
	etag := ""
	if out.ETag != nil {
		etag = strings.Trim(*out.ETag, `"`)
	}
	return etag, nil
}

// ListObjects lists all objects under bucket/prefix using ListObjectsV2 only (never ListBuckets).
func (c *AWSClient) ListObjects(ctx context.Context, bucket, prefix string) ([]ObjectInfo, error) {
	p := s3.NewListObjectsV2Paginator(c.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})
	var items []ObjectInfo
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("S3 ListObjectsV2 %s: %s", FormatS3URI(bucket, prefix), redact.Error(err))
		}
		for _, obj := range page.Contents {
			if obj.Key == nil {
				continue
			}
			var lm time.Time
			if obj.LastModified != nil {
				lm = obj.LastModified.UTC()
			}
			var sz int64
			if obj.Size != nil {
				sz = *obj.Size
			}
			etag := ""
			if obj.ETag != nil {
				etag = strings.Trim(*obj.ETag, `"`)
			}
			items = append(items, ObjectInfo{
				Key:          *obj.Key,
				Size:         sz,
				LastModified: lm,
				ETag:         etag,
			})
		}
	}
	return items, nil
}

// GetObject downloads bucket/key into dst.
func (c *AWSClient) GetObject(ctx context.Context, bucket, key string, dst io.Writer) (int64, error) {
	out, err := c.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return 0, fmt.Errorf("S3 GetObject %s: %s", FormatS3URI(bucket, key), redact.Error(err))
	}
	defer out.Body.Close()
	n, err := io.Copy(dst, out.Body)
	if err != nil {
		return n, fmt.Errorf("read S3 object %s: %s", FormatS3URI(bucket, key), redact.Error(err))
	}
	return n, nil
}

// DeleteObject removes bucket/key.
func (c *AWSClient) DeleteObject(ctx context.Context, bucket, key string) error {
	_, err := c.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("S3 DeleteObject %s: %s", FormatS3URI(bucket, key), redact.Error(err))
	}
	return nil
}

// ParseS3URI parses "s3://bucket/key/path" into bucket and key.
func ParseS3URI(uri string) (bucket, key string, ok bool) {
	if !strings.HasPrefix(uri, "s3://") {
		return "", "", false
	}
	rest := strings.TrimPrefix(uri, "s3://")
	idx := strings.IndexByte(rest, '/')
	if idx <= 0 || idx == len(rest)-1 {
		return "", "", false
	}
	return rest[:idx], rest[idx+1:], true
}

// FormatS3URI formats bucket and key as "s3://bucket/key".
func FormatS3URI(bucket, key string) string {
	return "s3://" + bucket + "/" + strings.TrimPrefix(key, "/")
}

// SortNewestFirst sorts objects by LastModified descending, breaking ties by Key descending.
func SortNewestFirst(items []ObjectInfo) {
	sort.Slice(items, func(i, j int) bool {
		if !items[i].LastModified.Equal(items[j].LastModified) {
			return items[i].LastModified.After(items[j].LastModified)
		}
		return items[i].Key > items[j].Key
	})
}

// MockObject stores one object in MockStore.
type MockObject struct {
	Data         []byte
	LastModified time.Time
	ETag         string
}

// MockStore is an in-memory ObjectStore for unit tests that also records all called operations.
type MockStore struct {
	mu      sync.Mutex
	Objects map[string]MockObject // key: "bucket/key"
	Ops     []string              // e.g. "PutObject", "ListObjectsV2", "GetObject", "DeleteObject"
	PutErr  error
	ListErr error
	GetErr  error
	DelErr  error
	Now     func() time.Time
}

// NewMockStore creates an initialized MockStore.
func NewMockStore() *MockStore {
	return &MockStore{
		Objects: make(map[string]MockObject),
		Now:     func() time.Time { return time.Now().UTC() },
	}
}

func (m *MockStore) PutObject(_ context.Context, bucket, key string, body io.ReadSeeker, _ int64) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Ops = append(m.Ops, "PutObject")
	if m.PutErr != nil {
		return "", fmt.Errorf("S3 PutObject %s: %s", FormatS3URI(bucket, key), redact.Error(m.PutErr))
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	if m.Now != nil {
		now = m.Now().UTC()
	}
	etag := fmt.Sprintf("etag-%d", len(b))
	m.Objects[bucket+"/"+key] = MockObject{
		Data:         b,
		LastModified: now,
		ETag:         etag,
	}
	return etag, nil
}

func (m *MockStore) ListObjects(_ context.Context, bucket, prefix string) ([]ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Ops = append(m.Ops, "ListObjectsV2")
	if m.ListErr != nil {
		return nil, fmt.Errorf("S3 ListObjectsV2 %s: %s", FormatS3URI(bucket, prefix), redact.Error(m.ListErr))
	}
	fullPrefix := bucket + "/" + prefix
	var out []ObjectInfo
	for fullKey, obj := range m.Objects {
		if strings.HasPrefix(fullKey, fullPrefix) {
			out = append(out, ObjectInfo{
				Key:          strings.TrimPrefix(fullKey, bucket+"/"),
				Size:         int64(len(obj.Data)),
				LastModified: obj.LastModified,
				ETag:         obj.ETag,
			})
		}
	}
	return out, nil
}

func (m *MockStore) GetObject(_ context.Context, bucket, key string, dst io.Writer) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Ops = append(m.Ops, "GetObject")
	if m.GetErr != nil {
		return 0, fmt.Errorf("S3 GetObject %s: %s", FormatS3URI(bucket, key), redact.Error(m.GetErr))
	}
	obj, ok := m.Objects[bucket+"/"+key]
	if !ok {
		return 0, fmt.Errorf("S3 GetObject %s: NoSuchKey", FormatS3URI(bucket, key))
	}
	return io.Copy(dst, bytes.NewReader(obj.Data))
}

func (m *MockStore) DeleteObject(_ context.Context, bucket, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Ops = append(m.Ops, "DeleteObject")
	if m.DelErr != nil {
		return fmt.Errorf("S3 DeleteObject %s: %s", FormatS3URI(bucket, key), redact.Error(m.DelErr))
	}
	delete(m.Objects, bucket+"/"+key)
	return nil
}
