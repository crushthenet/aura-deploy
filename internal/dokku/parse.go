package dokku

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// SemVer represents a parsed major.minor.patch version.
type SemVer struct {
	Major int    `json:"major"`
	Minor int    `json:"minor"`
	Patch int    `json:"patch"`
	Raw   string `json:"raw"`
}

// MinSupportedVersion is the minimum Dokku version supported by aura-deploy v1.
var MinSupportedVersion = SemVer{Major: 0, Minor: 30, Patch: 0, Raw: "0.30.0"}

var semverRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// ParseVersion extracts a semantic version from `dokku version` output.
func ParseVersion(out string) (SemVer, error) {
	m := semverRe.FindStringSubmatch(strings.TrimSpace(out))
	if len(m) != 4 {
		return SemVer{}, fmt.Errorf("could not parse dokku version from %q", strings.TrimSpace(out))
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	pat, _ := strconv.Atoi(m[3])
	return SemVer{
		Major: maj,
		Minor: min,
		Patch: pat,
		Raw:   fmt.Sprintf("%d.%d.%d", maj, min, pat),
	}, nil
}

// AtLeast reports whether v >= other.
func (v SemVer) AtLeast(other SemVer) bool {
	if v.Major != other.Major {
		return v.Major > other.Major
	}
	if v.Minor != other.Minor {
		return v.Minor > other.Minor
	}
	return v.Patch >= other.Patch
}

// IsPermissionDenied inspects command stderr/error for permission failures.
func IsPermissionDenied(stderr string, err error) bool {
	combined := strings.ToLower(stderr)
	if err != nil {
		combined += " " + strings.ToLower(err.Error())
	}
	return strings.Contains(combined, "permission denied") ||
		strings.Contains(combined, "must be run as root") ||
		strings.Contains(combined, "got permission denied") ||
		strings.Contains(combined, "operation not permitted") ||
		strings.Contains(combined, "cannot connect to the docker daemon") && strings.Contains(combined, "denied")
}

// ParseAppsList parses `dokku apps:list` output into app names.
func ParseAppsList(out string) []string {
	var apps []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "=====>") || strings.HasPrefix(line, "----->") {
			continue
		}
		apps = append(apps, line)
	}
	return apps
}

// MountSpec represents a parsed Dokku storage mount (`-v host:container[:opts]`).
type MountSpec struct {
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
	Access        string `json:"access"` // "rw" or "ro"
	Raw           string `json:"raw"`
}

// ParseStorageReport parses `dokku storage:report <app>` output and returns deploy mounts.
func ParseStorageReport(out string) []MountSpec {
	var deployLine, runLine string
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Storage deploy mounts:") {
			deployLine = strings.TrimSpace(strings.TrimPrefix(trimmed, "Storage deploy mounts:"))
		} else if strings.HasPrefix(trimmed, "Storage run mounts:") {
			runLine = strings.TrimSpace(strings.TrimPrefix(trimmed, "Storage run mounts:"))
		}
	}
	raw := deployLine
	if raw == "" {
		raw = runLine
	}
	return ParseMountFlags(raw)
}

// ParseMountFlags parses space-separated `-v host:container[:opts]` tokens.
func ParseMountFlags(raw string) []MountSpec {
	tokens := strings.Fields(raw)
	var mounts []MountSpec
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		var spec string
		switch {
		case tok == "-v" || tok == "--volume":
			if i+1 < len(tokens) {
				spec = tokens[i+1]
				i++
			}
		case strings.HasPrefix(tok, "-v="):
			spec = strings.TrimPrefix(tok, "-v=")
		case strings.Contains(tok, ":"):
			spec = tok
		default:
			continue
		}
		if m, ok := parseSingleMount(spec); ok {
			mounts = append(mounts, m)
		}
	}
	return mounts
}

func parseSingleMount(spec string) (MountSpec, bool) {
	parts := strings.Split(spec, ":")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return MountSpec{}, false
	}
	access := "rw"
	if len(parts) >= 3 {
		for _, opt := range strings.Split(parts[2], ",") {
			if strings.TrimSpace(opt) == "ro" {
				access = "ro"
				break
			}
		}
	}
	return MountSpec{
		HostPath:      parts[0],
		ContainerPath: parts[1],
		Access:        access,
		Raw:           spec,
	}, true
}

// PluginInfo represents one row of `dokku plugin:list`.
type PluginInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Enabled bool   `json:"enabled"`
}

// ParsePluginList parses `dokku plugin:list` output.
func ParsePluginList(out string) map[string]PluginInfo {
	plugins := make(map[string]PluginInfo)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		// Skip header lines like "plugn: ..." or "=====>"
		if strings.HasPrefix(fields[0], "=") || strings.HasSuffix(fields[0], ":") {
			continue
		}
		name := fields[0]
		ver := fields[1]
		enabled := strings.EqualFold(fields[2], "enabled")
		plugins[name] = PluginInfo{
			Name:    name,
			Version: ver,
			Enabled: enabled,
		}
	}
	return plugins
}

// ParseConfigKeys parses `dokku config:keys <app>` output (names only, never values).
func ParseConfigKeys(out string) []string {
	var keys []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "=====>") || strings.HasPrefix(line, "----->") {
			continue
		}
		for _, tok := range strings.Fields(line) {
			if !seen[tok] {
				seen[tok] = true
				keys = append(keys, tok)
			}
		}
	}
	return keys
}

// ParseServiceList parses `dokku postgres:list` or `dokku postgres:app-links <app>` output.
func ParseServiceList(out string) []string {
	var items []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "=====>") || strings.HasPrefix(line, "----->") {
			continue
		}
		items = append(items, line)
	}
	return items
}

// PSReport captures read-only process status from `dokku ps:report <app>`.
type PSReport struct {
	Running   bool              `json:"running"`
	Processes int               `json:"processes"`
	Statuses  map[string]string `json:"statuses,omitempty"`
}

// ParsePSReport parses `dokku ps:report <app>`.
func ParsePSReport(out string) PSReport {
	rep := PSReport{Statuses: make(map[string]string)}
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		idx := strings.Index(trimmed, ":")
		if idx == -1 {
			continue
		}
		key := strings.TrimSpace(trimmed[:idx])
		val := strings.TrimSpace(trimmed[idx+1:])
		switch {
		case key == "Running":
			rep.Running = strings.EqualFold(val, "true")
		case key == "Processes":
			if n, err := strconv.Atoi(val); err == nil {
				rep.Processes = n
			}
		case strings.HasPrefix(key, "Status "):
			procKey := strings.TrimPrefix(key, "Status ")
			rep.Statuses[procKey] = val
		}
	}
	return rep
}
