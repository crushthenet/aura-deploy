package dokku

import "testing"

func TestParseVersion(t *testing.T) {
	v, err := ParseVersion("dokku version 0.38.34\n")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v.Raw != "0.38.34" || !v.AtLeast(MinSupportedVersion) {
		t.Fatalf("unexpected parsed version: %+v", v)
	}

	old, err := ParseVersion("dokku version 0.27.5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if old.AtLeast(MinSupportedVersion) {
		t.Fatalf("expected 0.27.5 to be below %s", MinSupportedVersion.Raw)
	}
}

func TestParseStorageReport(t *testing.T) {
	out := `=====> aura-inspector storage information
       Storage build mounts:
       Storage deploy mounts:         -v /var/lib/aura-deploy/apps/aura-inspector/data:/app/data -v /var/lib/aura-deploy/apps/aura-inspector/strix-reports:/app/strix-reports:ro
       Storage run mounts:            -v /var/lib/aura-deploy/apps/aura-inspector/data:/app/data -v /var/lib/aura-deploy/apps/aura-inspector/strix-reports:/app/strix-reports:ro
`
	mounts := ParseStorageReport(out)
	if len(mounts) != 2 {
		t.Fatalf("expected 2 mounts, got %d: %+v", len(mounts), mounts)
	}
	if mounts[0].HostPath != "/var/lib/aura-deploy/apps/aura-inspector/data" || mounts[0].ContainerPath != "/app/data" || mounts[0].Access != "rw" {
		t.Errorf("unexpected mount[0]: %+v", mounts[0])
	}
	if mounts[1].HostPath != "/var/lib/aura-deploy/apps/aura-inspector/strix-reports" || mounts[1].ContainerPath != "/app/strix-reports" || mounts[1].Access != "ro" {
		t.Errorf("unexpected mount[1]: %+v", mounts[1])
	}
}

func TestParsePluginList(t *testing.T) {
	out := `  plugn: 0.14.0
  apps                 0.38.34 enabled    dokku core apps plugin
  postgres             1.38.0 enabled    dokku postgres service plugin
  storage              0.38.34 enabled    dokku core storage plugin
`
	plugins := ParsePluginList(out)
	pg, ok := plugins["postgres"]
	if !ok || !pg.Enabled || pg.Version != "1.38.0" {
		t.Fatalf("unexpected postgres plugin info: %+v (ok=%v)", pg, ok)
	}
}

func TestParsePSReport(t *testing.T) {
	out := `=====> aura-inspector ps information
       Deployed:                      true
       Processes:                     1
       Running:                       true
       Status web 1:                  running (CID: abcdef123456)
`
	rep := ParsePSReport(out)
	if !rep.Running || rep.Processes != 1 || rep.Statuses["web 1"] == "" {
		t.Fatalf("unexpected PSReport: %+v", rep)
	}
}
