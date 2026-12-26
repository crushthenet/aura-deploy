package redact

import (
	"errors"
	"strings"
	"testing"
)

func TestTextRedactsSecrets(t *testing.T) {
	in := "failed connecting to postgres://aura:supersecret@10.0.0.5:5432/db with Bearer eyJhbGciOiJIUzI1NiJ9.abc and sk-or-v1-1234567890abcdef and AURA_ADMIN_PASSWORD=hunter2"
	got := Text(in)

	forbidden := []string{"supersecret", "eyJhbGciOiJIUzI1NiJ9.abc", "sk-or-v1-1234567890abcdef", "hunter2"}
	for _, secret := range forbidden {
		if strings.Contains(got, secret) {
			t.Errorf("redacted output still contains %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "postgres://<redacted>") {
		t.Errorf("expected postgres://<redacted> in %q", got)
	}
	if !strings.Contains(got, "Bearer <redacted>") {
		t.Errorf("expected Bearer <redacted> in %q", got)
	}
	if !strings.Contains(got, "AURA_ADMIN_PASSWORD=<redacted>") {
		t.Errorf("expected AURA_ADMIN_PASSWORD=<redacted> in %q", got)
	}
}

func TestErrorRedacts(t *testing.T) {
	err := errors.New("DATABASE_URL=postgres://user:pass@localhost:5432/prod failed")
	got := Error(err)
	if strings.Contains(got, "pass") {
		t.Fatalf("expected password to be redacted, got %q", got)
	}
}
