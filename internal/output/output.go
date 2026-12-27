package output

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/crushthenet/aura-deploy/internal/discover"
	"github.com/crushthenet/aura-deploy/internal/redact"
)

const SchemaVersion = "aura-deploy/v1"

// Exit codes defined by the Aura Deploy CLI contract.
const (
	ExitOK    = 0
	ExitError = 1
	ExitDrift = 2
)

// Check represents a single verification or discovery check result.
type Check struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // "pass", "warn", "fail", "unknown"
	Message string `json:"message"`
	Remedy  string `json:"remedy,omitempty"`
}

// Change represents one ordered planned or applied mutation.
type Change struct {
	Order           int    `json:"order"`
	Resource        string `json:"resource"`
	Action          string `json:"action"`
	Before          string `json:"before"`
	After           string `json:"after"`
	RestartRequired bool   `json:"restart_required"`
	Summary         string `json:"summary"`
}

// Blocker represents a condition that prevents safe automated apply.
type Blocker struct {
	Code     string `json:"code"`
	Resource string `json:"resource"`
	Message  string `json:"message"`
	Remedy   string `json:"remedy,omitempty"`
}

// BackupInfo captures upload and integrity metadata for a completed backup.
type BackupInfo struct {
	RemoteURI   string `json:"remote_uri,omitempty"`
	LocalPath   string `json:"local_path,omitempty"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	ETag        string `json:"etag,omitempty"`
	PrunedCount int    `json:"pruned_count"`
}

// RemoteBackup describes one remote encrypted backup object in S3-compatible storage.
type RemoteBackup struct {
	Key          string `json:"key"`
	URI          string `json:"uri"`
	SizeBytes    int64  `json:"size_bytes"`
	LastModified string `json:"last_modified"`
}

// Report is the versioned JSON envelope emitted by every aura-deploy command.
type Report struct {
	SchemaVersion string                  `json:"schema_version"`
	App           string                  `json:"app"`
	Command       string                  `json:"command"`
	Status        string                  `json:"status"` // "ok", "drift", "blocked", "error"
	Observed      *discover.ObservedState `json:"observed,omitempty"`
	Backup        *BackupInfo             `json:"backup,omitempty"`
	Backups       []RemoteBackup          `json:"backups,omitempty"`
	Checks        []Check                 `json:"checks"`
	Changes       []Change                `json:"changes"`
	Blockers      []Blocker               `json:"blockers"`
	NextSteps     []string                `json:"next_steps"`
	Error         string                  `json:"error,omitempty"`
}

// NewReport initializes a Report with non-nil slices for clean JSON output.
func NewReport(command, app string) Report {
	return Report{
		SchemaVersion: SchemaVersion,
		App:           app,
		Command:       command,
		Status:        "ok",
		Checks:        []Check{},
		Changes:       []Change{},
		Blockers:      []Blocker{},
		NextSteps:     []string{},
	}
}

// Sanitize redacts any accidental secret-like values across all text fields.
func (r *Report) Sanitize() {
	r.Error = redact.Text(r.Error)
	for i := range r.Checks {
		r.Checks[i].Message = redact.Text(r.Checks[i].Message)
		r.Checks[i].Remedy = redact.Text(r.Checks[i].Remedy)
	}
	for i := range r.Changes {
		r.Changes[i].Before = redact.Text(r.Changes[i].Before)
		r.Changes[i].After = redact.Text(r.Changes[i].After)
		r.Changes[i].Summary = redact.Text(r.Changes[i].Summary)
	}
	for i := range r.Blockers {
		r.Blockers[i].Message = redact.Text(r.Blockers[i].Message)
		r.Blockers[i].Remedy = redact.Text(r.Blockers[i].Remedy)
	}
	for i := range r.NextSteps {
		r.NextSteps[i] = redact.Text(r.NextSteps[i])
	}
}

// WriteJSON writes the sanitized Report as formatted JSON to w.
func WriteJSON(w io.Writer, rep Report) error {
	rep.Sanitize()
	if rep.Checks == nil {
		rep.Checks = []Check{}
	}
	if rep.Changes == nil {
		rep.Changes = []Change{}
	}
	if rep.Blockers == nil {
		rep.Blockers = []Blocker{}
	}
	if rep.NextSteps == nil {
		rep.NextSteps = []string{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

// WriteHuman writes a concise, operator-friendly summary to w.
func WriteHuman(w io.Writer, rep Report) {
	rep.Sanitize()
	fmt.Fprintf(w, "aura-deploy %s · app=%s · status=%s\n", rep.Command, rep.App, rep.Status)

	if rep.Error != "" {
		fmt.Fprintf(w, "\nError: %s\n", rep.Error)
	}

	if rep.Observed != nil && rep.Command == "inspect" {
		obs := rep.Observed
		fmt.Fprintf(w, "\nObserved host state:\n")
		dokkuVal := string(obs.DokkuPresence)
		if obs.DokkuVersion != nil {
			dokkuVal = obs.DokkuVersion.Raw
		}
		fmt.Fprintf(w, "  Dokku:       %s\n", dokkuVal)
		dockerVal := string(obs.DockerPresence)
		if obs.DockerVersion != "" {
			dockerVal = obs.DockerVersion
			if obs.UsernsRemap != nil {
				dockerVal += fmt.Sprintf(" (userns-remap=%v)", *obs.UsernsRemap)
			}
		}
		fmt.Fprintf(w, "  Docker:      %s\n", dockerVal)
		schedVal := string(obs.SchedulerPresence)
		if obs.Scheduler != "" {
			schedVal = obs.Scheduler
		}
		fmt.Fprintf(w, "  Scheduler:   %s\n", schedVal)
		fmt.Fprintf(w, "  App:         %s\n", obs.AppPresence)
		pgVal := string(obs.PostgresPluginPresence)
		if obs.PostgresPluginVersion != "" {
			pgVal = fmt.Sprintf("enabled (%s)", obs.PostgresPluginVersion)
		}
		fmt.Fprintf(w, "  Postgres:    plugin=%s linked=%v\n", pgVal, obs.PostgresLinkedServices)
		if len(obs.StorageMounts) > 0 {
			fmt.Fprintf(w, "  Mounts:\n")
			for _, m := range obs.StorageMounts {
				fmt.Fprintf(w, "    - %s -> %s (%s)\n", m.HostPath, m.ContainerPath, m.Access)
			}
		}
		if len(obs.ConfigKeys) > 0 {
			fmt.Fprintf(w, "  Config keys: %s\n", strings.Join(obs.ConfigKeys, ", "))
		}
		if len(obs.RunningProcesses) > 0 {
			fmt.Fprintf(w, "  Processes:\n")
			for _, pr := range obs.RunningProcesses {
				fmt.Fprintf(w, "    - %s (%s) user=%q\n", pr.ProcessType, shortID(pr.ContainerID), pr.User)
			}
		}
		if len(obs.Directories) > 0 {
			fmt.Fprintf(w, "  Directories:\n")
			for p, d := range obs.Directories {
				if d.Presence == "present" {
					fmt.Fprintf(w, "    - %s: present dir=%v symlink=%v owner=%d:%d mode=%04o\n",
						p, d.IsDir, d.IsSymlink, d.UID, d.GID, d.Mode)
				} else {
					fmt.Fprintf(w, "    - %s: %s\n", p, d.Presence)
				}
			}
		}
	}

	if len(rep.Checks) > 0 {
		fmt.Fprintf(w, "\nChecks:\n")
		for _, c := range rep.Checks {
			fmt.Fprintf(w, "  [%s] %s: %s\n", strings.ToUpper(c.Status), c.ID, c.Message)
			if c.Remedy != "" {
				fmt.Fprintf(w, "         remedy: %s\n", c.Remedy)
			}
		}
	}

	if rep.Backup != nil {
		fmt.Fprintf(w, "\nBackup artifact:\n")
		if rep.Backup.RemoteURI != "" {
			fmt.Fprintf(w, "  Remote URI:   %s\n", rep.Backup.RemoteURI)
		}
		if rep.Backup.LocalPath != "" {
			fmt.Fprintf(w, "  Local path:   %s\n", rep.Backup.LocalPath)
		}
		fmt.Fprintf(w, "  Size:         %d bytes\n", rep.Backup.SizeBytes)
		fmt.Fprintf(w, "  SHA-256:      %s\n", rep.Backup.SHA256)
		if rep.Backup.PrunedCount > 0 {
			fmt.Fprintf(w, "  Pruned old:   %d object(s)\n", rep.Backup.PrunedCount)
		}
	}

	if len(rep.Backups) > 0 {
		fmt.Fprintf(w, "\nRemote backups (%d):\n", len(rep.Backups))
		for _, b := range rep.Backups {
			fmt.Fprintf(w, "  - %s  (%d bytes, modified %s)\n", b.URI, b.SizeBytes, b.LastModified)
		}
	}

	if len(rep.Changes) > 0 {
		fmt.Fprintf(w, "\nPlanned changes (%d):\n", len(rep.Changes))
		for _, ch := range rep.Changes {
			restart := ""
			if ch.RestartRequired {
				restart = " [restart required]"
			}
			fmt.Fprintf(w, "  %d. [%s] %s: %s -> %s%s\n", ch.Order, ch.Action, ch.Resource, ch.Before, ch.After, restart)
			if ch.Summary != "" {
				fmt.Fprintf(w, "     %s\n", ch.Summary)
			}
		}
	}

	if len(rep.Blockers) > 0 {
		fmt.Fprintf(w, "\nBlockers (%d):\n", len(rep.Blockers))
		for _, b := range rep.Blockers {
			fmt.Fprintf(w, "  - [%s] %s: %s\n", b.Code, b.Resource, b.Message)
			if b.Remedy != "" {
				fmt.Fprintf(w, "    remedy: %s\n", b.Remedy)
			}
		}
	}

	if len(rep.NextSteps) > 0 {
		fmt.Fprintf(w, "\nNext steps:\n")
		for _, step := range rep.NextSteps {
			fmt.Fprintf(w, "  - %s\n", step)
		}
	}
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
