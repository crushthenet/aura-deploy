package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/crushthenet/aura-deploy/internal/dokku"
	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/profile"
	"github.com/crushthenet/aura-deploy/internal/redact"
)

// ProcessRuntime captures runtime identity and live mounts of a running container.
type ProcessRuntime struct {
	ProcessType string             `json:"process_type"`
	ContainerID string             `json:"container_id"`
	User        string             `json:"user"`
	Mounts      []ContainerMount   `json:"mounts,omitempty"`
}

// ContainerMount captures a live Docker container mount from `docker inspect`.
type ContainerMount struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	RW          bool   `json:"rw"`
}

// ObservedState is the complete read-only snapshot of a host and target app.
// It never contains secret values or report bodies.
type ObservedState struct {
	App string `json:"app"`

	DokkuPresence     fsx.Presence  `json:"dokku_presence"`
	DokkuVersion      *dokku.SemVer `json:"dokku_version,omitempty"`
	DokkuVersionRaw   string        `json:"dokku_version_raw,omitempty"`
	DokkuError        string        `json:"dokku_error,omitempty"`

	DockerPresence    fsx.Presence  `json:"docker_presence"`
	DockerVersion     string        `json:"docker_version,omitempty"`
	UsernsRemap       *bool         `json:"userns_remap,omitempty"`
	DockerError       string        `json:"docker_error,omitempty"`

	Scheduler         string        `json:"scheduler,omitempty"`
	SchedulerPresence fsx.Presence  `json:"scheduler_presence"`

	AppPresence       fsx.Presence  `json:"app_presence"`
	AppError          string        `json:"app_error,omitempty"`

	StoragePresence   fsx.Presence      `json:"storage_presence"`
	StorageMounts     []dokku.MountSpec `json:"storage_mounts,omitempty"`
	StorageError      string            `json:"storage_error,omitempty"`

	ConfigKeysPresence fsx.Presence `json:"config_keys_presence"`
	ConfigKeys         []string     `json:"config_keys,omitempty"`

	PostgresPluginPresence fsx.Presence      `json:"postgres_plugin_presence"`
	PostgresPluginVersion  string            `json:"postgres_plugin_version,omitempty"`
	PostgresServices       []string          `json:"postgres_services,omitempty"`
	PostgresServicesState  fsx.Presence      `json:"postgres_services_state"`
	PostgresLinkedServices []string          `json:"postgres_linked_services,omitempty"`
	PostgresLinkedState    fsx.Presence      `json:"postgres_linked_state"`

	PSPresence        fsx.Presence      `json:"ps_presence"`
	PS                *dokku.PSReport   `json:"ps,omitempty"`
	RunningProcesses  []ProcessRuntime  `json:"running_processes,omitempty"`
	ProcessesPresence fsx.Presence      `json:"processes_presence"`

	Directories       map[string]fsx.StatInfo `json:"directories,omitempty"`
}

// Inspector performs read-only host discovery using a Runner and FS.
type Inspector struct {
	Runner execx.Runner
	FS     fsx.FS
}

// InspectApp discovers host and app state for a given app name and optional expected host paths.
func (ins *Inspector) InspectApp(ctx context.Context, app string, extraPaths []string) ObservedState {
	obs := ObservedState{
		App:                    app,
		DokkuPresence:          fsx.PresenceUnknown,
		DockerPresence:         fsx.PresenceUnknown,
		SchedulerPresence:      fsx.PresenceUnknown,
		AppPresence:            fsx.PresenceUnknown,
		StoragePresence:        fsx.PresenceUnknown,
		ConfigKeysPresence:     fsx.PresenceUnknown,
		PostgresPluginPresence: fsx.PresenceUnknown,
		PostgresServicesState:  fsx.PresenceUnknown,
		PostgresLinkedState:    fsx.PresenceUnknown,
		PSPresence:             fsx.PresenceUnknown,
		ProcessesPresence:      fsx.PresenceUnknown,
		Directories:            make(map[string]fsx.StatInfo),
	}

	ins.discoverDokku(ctx, &obs)
	ins.discoverDocker(ctx, &obs)

	if obs.DokkuPresence == fsx.PresencePresent {
		ins.discoverApp(ctx, &obs)
		ins.discoverScheduler(ctx, &obs)
		ins.discoverPlugins(ctx, &obs)

		if obs.AppPresence == fsx.PresencePresent {
			ins.discoverStorage(ctx, &obs)
			ins.discoverConfigKeys(ctx, &obs)
			ins.discoverPS(ctx, &obs)
			if obs.PostgresPluginPresence == fsx.PresencePresent {
				ins.discoverPostgresLinks(ctx, &obs)
			}
		} else if obs.AppPresence == fsx.PresenceAbsent {
			obs.StoragePresence = fsx.PresenceAbsent
			obs.ConfigKeysPresence = fsx.PresenceAbsent
			obs.PSPresence = fsx.PresenceAbsent
			obs.ProcessesPresence = fsx.PresenceAbsent
			if obs.PostgresPluginPresence == fsx.PresencePresent {
				obs.PostgresLinkedState = fsx.PresenceAbsent
			}
		}

		if obs.PostgresPluginPresence == fsx.PresencePresent {
			ins.discoverPostgresServices(ctx, &obs)
		} else if obs.PostgresPluginPresence == fsx.PresenceAbsent {
			obs.PostgresServicesState = fsx.PresenceAbsent
			obs.PostgresLinkedState = fsx.PresenceAbsent
		}
	}

	if obs.DockerPresence == fsx.PresencePresent && obs.AppPresence == fsx.PresencePresent {
		ins.discoverRunningContainers(ctx, &obs)
	}

	// Collect read-only metadata for all observed mount host paths + requested profile paths.
	seenPaths := make(map[string]bool)
	for _, m := range obs.StorageMounts {
		if m.HostPath != "" && !seenPaths[m.HostPath] {
			seenPaths[m.HostPath] = true
			obs.Directories[m.HostPath] = ins.statPath(m.HostPath)
		}
	}
	for _, p := range extraPaths {
		if p != "" && !seenPaths[p] {
			seenPaths[p] = true
			obs.Directories[p] = ins.statPath(p)
		}
	}

	return obs
}

// InspectProfile discovers host state for a validated profile, including its derived host paths.
func (ins *Inspector) InspectProfile(ctx context.Context, prof profile.Profile) ObservedState {
	paths := make([]string, 0, len(prof.Storage))
	for _, st := range prof.Storage {
		paths = append(paths, prof.HostPath(st.Name))
	}
	return ins.InspectApp(ctx, prof.App, paths)
}

func (ins *Inspector) statPath(p string) fsx.StatInfo {
	if ins.FS == nil {
		return fsx.StatInfo{Path: p, Presence: fsx.PresenceUnknown}
	}
	info := ins.FS.Lstat(p)
	info.Err = redact.Text(info.Err)
	return info
}

func (ins *Inspector) discoverDokku(ctx context.Context, obs *ObservedState) {
	res := ins.Runner.Run(ctx, "dokku", "version")
	if res.Err != nil {
		if dokku.IsPermissionDenied(res.Stderr, res.Err) {
			obs.DokkuPresence = fsx.PresencePermissionDenied
		} else if strings.Contains(strings.ToLower(res.Err.Error()), "not found") || res.ExitCode == 127 {
			obs.DokkuPresence = fsx.PresenceAbsent
		} else {
			obs.DokkuPresence = fsx.PresenceUnknown
		}
		obs.DokkuError = redact.Text(firstNonEmpty(res.Stderr, res.Err.Error()))
		return
	}
	obs.DokkuPresence = fsx.PresencePresent
	obs.DokkuVersionRaw = strings.TrimSpace(res.Stdout)
	if ver, err := dokku.ParseVersion(res.Stdout); err == nil {
		obs.DokkuVersion = &ver
	} else {
		obs.DokkuError = redact.Error(err)
	}
}

func (ins *Inspector) discoverDocker(ctx context.Context, obs *ObservedState) {
	res := ins.Runner.Run(ctx, "docker", "version", "--format", "{{.Server.Version}}")
	if res.Err != nil {
		if dokku.IsPermissionDenied(res.Stderr, res.Err) {
			obs.DockerPresence = fsx.PresencePermissionDenied
		} else if strings.Contains(strings.ToLower(res.Err.Error()), "not found") || res.ExitCode == 127 {
			obs.DockerPresence = fsx.PresenceAbsent
		} else {
			obs.DockerPresence = fsx.PresenceUnknown
		}
		obs.DockerError = redact.Text(firstNonEmpty(res.Stderr, res.Err.Error()))
		return
	}
	obs.DockerPresence = fsx.PresencePresent
	obs.DockerVersion = strings.TrimSpace(res.Stdout)

	infoRes := ins.Runner.Run(ctx, "docker", "info", "--format", "{{json .SecurityOptions}}")
	if infoRes.Err == nil {
		var secOpts []string
		if err := json.Unmarshal([]byte(strings.TrimSpace(infoRes.Stdout)), &secOpts); err == nil {
			remapped := false
			for _, opt := range secOpts {
				if strings.Contains(strings.ToLower(opt), "userns") {
					remapped = true
					break
				}
			}
			obs.UsernsRemap = &remapped
		}
	}
}

func (ins *Inspector) discoverApp(ctx context.Context, obs *ObservedState) {
	res := ins.Runner.Run(ctx, "dokku", "apps:list")
	if res.Err != nil {
		obs.AppPresence = classifyErr(res)
		obs.AppError = redact.Text(firstNonEmpty(res.Stderr, res.Err.Error()))
		return
	}
	for _, name := range dokku.ParseAppsList(res.Stdout) {
		if name == obs.App {
			obs.AppPresence = fsx.PresencePresent
			return
		}
	}
	obs.AppPresence = fsx.PresenceAbsent
}

func (ins *Inspector) discoverScheduler(ctx context.Context, obs *ObservedState) {
	var res execx.Result
	if obs.AppPresence == fsx.PresencePresent {
		res = ins.Runner.Run(ctx, "dokku", "scheduler:report", obs.App, "--scheduler-computed-selected")
	} else {
		res = ins.Runner.Run(ctx, "dokku", "scheduler:report", "--global", "--scheduler-computed-selected")
	}
	if res.Err != nil {
		obs.SchedulerPresence = classifyErr(res)
		return
	}
	val := strings.TrimSpace(res.Stdout)
	if val == "" {
		obs.SchedulerPresence = fsx.PresenceUnknown
		return
	}
	obs.Scheduler = val
	obs.SchedulerPresence = fsx.PresencePresent
}

func (ins *Inspector) discoverPlugins(ctx context.Context, obs *ObservedState) {
	res := ins.Runner.Run(ctx, "dokku", "plugin:list")
	if res.Err != nil {
		obs.PostgresPluginPresence = classifyErr(res)
		return
	}
	plugins := dokku.ParsePluginList(res.Stdout)
	if pg, ok := plugins["postgres"]; ok && pg.Enabled {
		obs.PostgresPluginPresence = fsx.PresencePresent
		obs.PostgresPluginVersion = pg.Version
		return
	}
	obs.PostgresPluginPresence = fsx.PresenceAbsent
}

func (ins *Inspector) discoverStorage(ctx context.Context, obs *ObservedState) {
	res := ins.Runner.Run(ctx, "dokku", "storage:report", obs.App)
	if res.Err != nil {
		obs.StoragePresence = classifyErr(res)
		obs.StorageError = redact.Text(firstNonEmpty(res.Stderr, res.Err.Error()))
		return
	}
	obs.StoragePresence = fsx.PresencePresent
	obs.StorageMounts = dokku.ParseStorageReport(res.Stdout)
}

func (ins *Inspector) discoverConfigKeys(ctx context.Context, obs *ObservedState) {
	res := ins.Runner.Run(ctx, "dokku", "config:keys", obs.App)
	if res.Err != nil {
		obs.ConfigKeysPresence = classifyErr(res)
		return
	}
	obs.ConfigKeysPresence = fsx.PresencePresent
	obs.ConfigKeys = dokku.ParseConfigKeys(res.Stdout)
}

func (ins *Inspector) discoverPostgresServices(ctx context.Context, obs *ObservedState) {
	res := ins.Runner.Run(ctx, "dokku", "postgres:list")
	if res.Err != nil {
		obs.PostgresServicesState = classifyErr(res)
		return
	}
	obs.PostgresServicesState = fsx.PresencePresent
	obs.PostgresServices = dokku.ParseServiceList(res.Stdout)
}

func (ins *Inspector) discoverPostgresLinks(ctx context.Context, obs *ObservedState) {
	res := ins.Runner.Run(ctx, "dokku", "postgres:app-links", obs.App)
	if res.Err != nil {
		// dokku postgres:app-links exits non-zero if no services are linked in some versions
		lower := strings.ToLower(res.Stderr)
		if strings.Contains(lower, "not linked") || strings.Contains(lower, "no services") {
			obs.PostgresLinkedState = fsx.PresencePresent
			obs.PostgresLinkedServices = nil
			return
		}
		obs.PostgresLinkedState = classifyErr(res)
		return
	}
	obs.PostgresLinkedState = fsx.PresencePresent
	obs.PostgresLinkedServices = dokku.ParseServiceList(res.Stdout)
}

func (ins *Inspector) discoverPS(ctx context.Context, obs *ObservedState) {
	res := ins.Runner.Run(ctx, "dokku", "ps:report", obs.App)
	if res.Err != nil {
		obs.PSPresence = classifyErr(res)
		return
	}
	rep := dokku.ParsePSReport(res.Stdout)
	obs.PSPresence = fsx.PresencePresent
	obs.PS = &rep
}

func (ins *Inspector) discoverRunningContainers(ctx context.Context, obs *ObservedState) {
	filter := fmt.Sprintf("label=com.dokku.app-name=%s", obs.App)
	res := ins.Runner.Run(ctx, "docker", "ps", "--filter", filter, "--format", "{{.ID}}\t{{.Label \"com.dokku.process-type\"}}")
	if res.Err != nil {
		obs.ProcessesPresence = classifyErr(res)
		return
	}
	obs.ProcessesPresence = fsx.PresencePresent
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		cid := strings.TrimSpace(parts[0])
		ptype := ""
		if len(parts) == 2 {
			ptype = strings.TrimSpace(parts[1])
		}
		pr := ProcessRuntime{
			ProcessType: ptype,
			ContainerID: cid,
		}
		inspRes := ins.Runner.Run(ctx, "docker", "inspect", "--format", "{{json .Config.User}}\n{{json .Mounts}}", cid)
		if inspRes.Err == nil {
			lines := strings.SplitN(strings.TrimSpace(inspRes.Stdout), "\n", 2)
			if len(lines) >= 1 {
				var user string
				if err := json.Unmarshal([]byte(lines[0]), &user); err == nil {
					pr.User = user
				}
			}
			if len(lines) == 2 {
				var rawMounts []struct {
					Source      string `json:"Source"`
					Destination string `json:"Destination"`
					RW          bool   `json:"RW"`
				}
				if err := json.Unmarshal([]byte(lines[1]), &rawMounts); err == nil {
					for _, rm := range rawMounts {
						pr.Mounts = append(pr.Mounts, ContainerMount{
							Source:      rm.Source,
							Destination: rm.Destination,
							RW:          rm.RW,
						})
					}
				}
			}
		}
		obs.RunningProcesses = append(obs.RunningProcesses, pr)
	}
}

func classifyErr(res execx.Result) fsx.Presence {
	if dokku.IsPermissionDenied(res.Stderr, res.Err) {
		return fsx.PresencePermissionDenied
	}
	return fsx.PresenceUnknown
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
