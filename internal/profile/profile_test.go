package profile

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadExampleProfiles(t *testing.T) {
	files := []string{
		filepath.Join("..", "..", "examples", "fixture.yaml"),
		filepath.Join("..", "..", "examples", "aura-inspector.yaml"),
	}
	for _, f := range files {
		p, err := LoadFile(f)
		if err != nil {
			t.Fatalf("LoadFile(%s) unexpected error: %v", f, err)
		}
		if p.APIVersion != APIVersionV1 {
			t.Errorf("%s: got apiVersion %q, want %q", f, p.APIVersion, APIVersionV1)
		}
		if got := p.HostPath("data"); got != "/var/lib/aura-deploy/apps/"+p.App+"/data" {
			t.Errorf("%s: unexpected host path %q", f, got)
		}
	}
}

func TestDecodeRejectsInvalidProfiles(t *testing.T) {
	baseValid := `
apiVersion: aura-deploy/v1
app: aura-fixture
scheduler: docker-local
runtime:
  uid: 10001
  gid: 10001
storage:
  - name: data
    containerPath: /app/data
    access: rw
    mode: "0750"
processes: [web]
`

	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "unknown field rejected strictly",
			yaml:    baseValid + "dockerOptions: ['--privileged']\n",
			wantErr: "field dockerOptions not found",
		},
		{
			name:    "multi-document YAML rejected",
			yaml:    baseValid + "---\napiVersion: aura-deploy/v1\n",
			wantErr: "multiple YAML documents",
		},
		{
			name: "root uid rejected",
			yaml: strings.Replace(baseValid, "uid: 10001", "uid: 0", 1),
			wantErr: "runtime.uid must be between 1 and 65534",
		},
		{
			name: "path traversal rejected",
			yaml: strings.Replace(baseValid, "/app/data", "/app/../etc", 1),
			wantErr: "path traversal",
		},
		{
			name: "sensitive path /root rejected",
			yaml: strings.Replace(baseValid, "/app/data", "/root/strix", 1),
			wantErr: "sensitive",
		},
		{
			name: "docker socket path rejected",
			yaml: strings.Replace(baseValid, "/app/data", "/var/run/docker.sock", 1),
			wantErr: "sensitive",
		},
		{
			name: "world-accessible mode rejected",
			yaml: strings.Replace(baseValid, `"0750"`, `"0755"`, 1),
			wantErr: "world access",
		},
		{
			name: "overlapping mounts rejected",
			yaml: baseValid + `
storage:
  - name: data
    containerPath: /app/data
    access: rw
    mode: "0750"
  - name: sub
    containerPath: /app/data/sub
    access: ro
    mode: "0750"
`,
			wantErr: "overlaps",
		},
		{
			name: "invalid scheduler rejected",
			yaml: strings.Replace(baseValid, "docker-local", "k3s", 1),
			wantErr: "scheduler must be",
		},
		{
			name: "undeclared backup storage rejected",
			yaml: baseValid + "backup:\n  includeStorage: [nonexistent]\n",
			wantErr: "does not match any declared storage entry",
		},
		{
			name: "s3 credentials in YAML rejected strictly",
			yaml: baseValid + "backup:\n  s3:\n    bucket: my-backups\n    region: nyc3\n    secretAccessKey: nope\n",
			wantErr: "field secretAccessKey not found",
		},
		{
			name: "s3 endpoint with embedded credentials rejected",
			yaml: baseValid + "backup:\n  s3:\n    bucket: my-backups\n    region: nyc3\n    endpoint: https://user:pass@nyc3.digitaloceanspaces.com\n",
			wantErr: "must not embed credentials",
		},
		{
			name: "s3 prefix traversal rejected",
			yaml: baseValid + "backup:\n  s3:\n    bucket: my-backups\n    region: nyc3\n    prefix: prod/../other\n",
			wantErr: "normalized relative prefix",
		},
		{
			name: "s3 negative retentionDays rejected",
			yaml: baseValid + "backup:\n  s3:\n    bucket: my-backups\n    region: nyc3\n    retentionDays: -1\n",
			wantErr: "retentionDays must be >= 0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Replace duplicate storage block cleanly for overlapping test.
			input := tc.yaml
			if tc.name == "overlapping mounts rejected" {
				input = `
apiVersion: aura-deploy/v1
app: aura-fixture
scheduler: docker-local
runtime:
  uid: 10001
  gid: 10001
storage:
  - name: data
    containerPath: /app/data
    access: rw
    mode: "0750"
  - name: sub
    containerPath: /app/data/sub
    access: ro
    mode: "0750"
processes: [web]
`
			}
			_, err := Decode(strings.NewReader(input))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}
