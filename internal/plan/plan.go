package plan

import (
	"fmt"
	"slices"
	"strings"

	"github.com/crushthenet/aura-deploy/internal/discover"
	"github.com/crushthenet/aura-deploy/internal/dokku"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
	"github.com/crushthenet/aura-deploy/internal/profile"
)

// Result holds the deterministic plan computed from a validated Profile and ObservedState.
type Result struct {
	Report   output.Report
	ExitCode int
}

// Build computes the ordered changes, checks, blockers, and next steps without mutating host state.
// Both `plan` and `apply` share this single planner.
func Build(prof profile.Profile, obs discover.ObservedState, command string) Result {
	rep := output.NewReport(command, prof.App)
	rep.Observed = &obs

	nextOrder := 1
	addChange := func(resource, action, before, after string, restart bool, summary string) {
		rep.Changes = append(rep.Changes, output.Change{
			Order:           nextOrder,
			Resource:        resource,
			Action:          action,
			Before:          before,
			After:           after,
			RestartRequired: restart,
			Summary:         summary,
		})
		nextOrder++
	}
	addCheck := func(id, status, msg, remedy string) {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      id,
			Status:  status,
			Message: msg,
			Remedy:  remedy,
		})
	}
	addBlocker := func(code, resource, msg, remedy string) {
		rep.Blockers = append(rep.Blockers, output.Blocker{
			Code:     code,
			Resource: resource,
			Message:  msg,
			Remedy:   remedy,
		})
	}

	// 1. Dokku presence and minimum version check.
	switch obs.DokkuPresence {
	case fsx.PresenceAbsent:
		addCheck("dokku.version", "fail", "Dokku binary is not installed", "Install Dokku >= 0.30.0 on the target Ubuntu host")
		addBlocker("DOKKU_ABSENT", "host:dokku", "Dokku is not installed on this host", "Provision Ubuntu with Dokku before running aura-deploy")
	case fsx.PresencePermissionDenied:
		addCheck("dokku.version", "fail", "Permission denied running dokku", "Run with an account that can execute dokku (or via sudo)")
		addBlocker("DOKKU_PERMISSION_DENIED", "host:dokku", "Permission denied executing dokku", "Verify user permissions or run with sudo")
	case fsx.PresenceUnknown:
		addCheck("dokku.version", "unknown", "Could not determine Dokku version: "+obs.DokkuError, "Verify dokku CLI works locally on the host")
		addBlocker("DOKKU_VERSION_UNKNOWN", "host:dokku", "Unable to determine installed Dokku version", "Run `dokku version` on the host to diagnose")
	case fsx.PresencePresent:
		if obs.DokkuVersion == nil {
			addCheck("dokku.version", "fail", fmt.Sprintf("Unrecognized Dokku version output: %q", obs.DokkuVersionRaw), "Upgrade to a supported Dokku release (>= 0.30.0)")
			addBlocker("DOKKU_VERSION_UNKNOWN", "host:dokku", "Could not parse installed Dokku version", "Confirm Dokku version >= 0.30.0")
		} else if !obs.DokkuVersion.AtLeast(dokku.MinSupportedVersion) {
			addCheck("dokku.version", "fail", fmt.Sprintf("Dokku %s is below minimum supported version %s", obs.DokkuVersion.Raw, dokku.MinSupportedVersion.Raw), "Upgrade Dokku to >= 0.30.0")
			addBlocker("DOKKU_VERSION_UNSUPPORTED", "host:dokku", fmt.Sprintf("Dokku %s is unsupported (minimum %s)", obs.DokkuVersion.Raw, dokku.MinSupportedVersion.Raw), "Upgrade Dokku to >= 0.30.0")
		} else {
			addCheck("dokku.version", "pass", fmt.Sprintf("Dokku %s is supported", obs.DokkuVersion.Raw), "")
		}
	}

	// 2. Docker & userns-remap check.
	switch obs.DockerPresence {
	case fsx.PresencePermissionDenied:
		addCheck("docker.access", "warn", "Permission denied accessing Docker daemon; live container inspection skipped", "Run as a user in the docker group or with sudo for full container checks")
	case fsx.PresencePresent:
		if obs.UsernsRemap != nil && *obs.UsernsRemap {
			addCheck("docker.userns", "fail", "Docker userns-remap is enabled on this host", "Explicitly verify subordinate UID/GID mapping before provisioning directories")
			addBlocker("DOCKER_USERNS_REMAP", "host:docker", "Docker userns-remap is enabled; automatic UID/GID mapping is blocked to prevent wrong ownership", "Inspect /etc/subuid and /etc/subgid and verify mapped host IDs before applying")
		} else {
			addCheck("docker.access", "pass", fmt.Sprintf("Docker %s reachable (userns-remap disabled)", obs.DockerVersion), "")
		}
	case fsx.PresenceAbsent:
		addCheck("docker.access", "fail", "Docker is not installed", "Install Docker and Dokku before running aura-deploy")
		addBlocker("DOCKER_ABSENT", "host:docker", "Docker is not installed", "Install Docker on the host")
	}

	// 3. Scheduler check (never mutate global Dokku scheduler).
	if obs.DokkuPresence == fsx.PresencePresent {
		switch obs.SchedulerPresence {
		case fsx.PresencePresent:
			if obs.Scheduler != prof.Scheduler {
				addCheck("dokku.scheduler", "fail", fmt.Sprintf("Scheduler is %q, expected %q", obs.Scheduler, prof.Scheduler), "Switch app scheduler to docker-local via Ops Capn or Dokku CLI")
				addBlocker("SCHEDULER_MISMATCH", "app:"+prof.App, fmt.Sprintf("Observed scheduler %q does not match profile scheduler %q", obs.Scheduler, prof.Scheduler), "aura-deploy does not alter global Dokku scheduler settings")
			} else {
				addCheck("dokku.scheduler", "pass", fmt.Sprintf("Scheduler is %s", obs.Scheduler), "")
			}
		case fsx.PresencePermissionDenied:
			addCheck("dokku.scheduler", "fail", "Permission denied reading Dokku scheduler", "Verify user permissions")
			addBlocker("SCHEDULER_PERMISSION_DENIED", "host:dokku", "Permission denied inspecting Dokku scheduler", "Run with appropriate privileges")
		default:
			addCheck("dokku.scheduler", "unknown", "Could not determine Dokku scheduler", "Run `dokku scheduler:report` on the host")
			addBlocker("SCHEDULER_UNKNOWN", "host:dokku", "Unable to determine Dokku scheduler", "Verify Dokku scheduler configuration")
		}
	}

	// 4. App existence.
	appRunning := obs.PS != nil && obs.PS.Running
	appWillExist := obs.AppPresence == fsx.PresencePresent
	if obs.DokkuPresence == fsx.PresencePresent {
		switch obs.AppPresence {
		case fsx.PresencePresent:
			addCheck("dokku.app", "pass", fmt.Sprintf("Dokku app %s exists", prof.App), "")
		case fsx.PresenceAbsent:
			if prof.CreateAppIfMissing {
				addChange("app:"+prof.App, "create_app", "absent", "present", false, fmt.Sprintf("Create Dokku app %s", prof.App))
				appWillExist = true
			} else {
				addCheck("dokku.app", "fail", fmt.Sprintf("Dokku app %s does not exist and createAppIfMissing is false", prof.App), fmt.Sprintf("Create app via Ops Capn: dokku apps:create %s", prof.App))
				addBlocker("APP_MISSING", "app:"+prof.App, fmt.Sprintf("Dokku app %s is absent and createAppIfMissing is false", prof.App), fmt.Sprintf("Run `dokku apps:create %s` or set createAppIfMissing: true", prof.App))
			}
		case fsx.PresencePermissionDenied:
			addCheck("dokku.app", "fail", "Permission denied listing Dokku apps", "Run with an account that can execute dokku")
			addBlocker("APP_PERMISSION_DENIED", "app:"+prof.App, "Permission denied inspecting Dokku apps", "Verify user permissions")
		default:
			addCheck("dokku.app", "unknown", "Could not determine whether app exists: "+obs.AppError, "Run `dokku apps:list` on the host")
			addBlocker("APP_STATE_UNKNOWN", "app:"+prof.App, "Unable to determine whether Dokku app exists", "Check Dokku CLI health")
		}
	}

	// 5. Storage directories and Dokku mounts.
	runtimeUID := uint32(*prof.Runtime.UID)
	runtimeGID := uint32(*prof.Runtime.GID)
	for _, st := range prof.Storage {
		hostPath := prof.HostPath(st.Name)
		expectedUID := runtimeUID
		expectedGID := runtimeGID
		if st.Access == "ro" {
			// Read-only inbox belongs to trusted host publisher (root by default) with mapped app group.
			expectedUID = 0
		}
		expectedMode, _ := profile.ParseMode(st.Mode)
		dirRes := "dir:" + hostPath

		stat, ok := obs.Directories[hostPath]
		if !ok {
			stat = fsx.StatInfo{Path: hostPath, Presence: fsx.PresenceUnknown}
		}

		switch stat.Presence {
		case fsx.PresenceAbsent:
			addChange(dirRes, "create_dir", "absent",
				fmt.Sprintf("dir owner=%d:%d mode=%s", expectedUID, expectedGID, st.Mode),
				false,
				fmt.Sprintf("Create managed storage directory %s (%s)", hostPath, st.Access))
		case fsx.PresencePermissionDenied:
			addCheck("storage.dir."+st.Name, "fail", fmt.Sprintf("Permission denied inspecting %s", hostPath), "Run with sudo or an account able to stat /var/lib/aura-deploy/apps")
			addBlocker("STORAGE_DIR_PERMISSION_DENIED", dirRes, fmt.Sprintf("Permission denied inspecting %s", hostPath), "Run with sudo to inspect managed storage directories")
		case fsx.PresenceUnknown:
			addCheck("storage.dir."+st.Name, "unknown", fmt.Sprintf("Could not stat %s: %s", hostPath, stat.Err), "Inspect host filesystem path manually")
			addBlocker("STORAGE_DIR_UNKNOWN", dirRes, fmt.Sprintf("Unable to inspect %s", hostPath), "Verify filesystem health")
		case fsx.PresencePresent:
			switch {
			case stat.IsSymlink:
				addCheck("storage.dir."+st.Name, "fail", fmt.Sprintf("%s is a symlink (-> %s); expected a real directory", hostPath, stat.LinkTarget), "Remove or migrate unexpected symlink manually")
				addBlocker("STORAGE_DIR_SYMLINK", dirRes, fmt.Sprintf("Managed path %s is an unexpected symlink", hostPath), "Replace symlink with a real directory before applying")
			case !stat.IsDir:
				addCheck("storage.dir."+st.Name, "fail", fmt.Sprintf("%s exists but is not a directory", hostPath), "Move or remove the conflicting file manually")
				addBlocker("STORAGE_DIR_NOT_DIR", dirRes, fmt.Sprintf("Managed path %s is not a directory", hostPath), "Resolve path conflict manually")
			case stat.UID != expectedUID || stat.GID != expectedGID:
				addCheck("storage.dir."+st.Name, "fail",
					fmt.Sprintf("%s owner is %d:%d, expected %d:%d", hostPath, stat.UID, stat.GID, expectedUID, expectedGID),
					fmt.Sprintf("Review existing contents and repair ownership explicitly (e.g. chown %d:%d %s)", expectedUID, expectedGID, hostPath))
				addBlocker("STORAGE_OWNERSHIP_MISMATCH", dirRes,
					fmt.Sprintf("Existing directory %s has owner %d:%d instead of %d:%d (aura-deploy never auto-recursively chowns)", hostPath, stat.UID, stat.GID, expectedUID, expectedGID),
					fmt.Sprintf("Review files under %s and repair ownership explicitly", hostPath))
			case stat.Mode != expectedMode:
				addChange(dirRes, "chmod_dir",
					fmt.Sprintf("%04o", stat.Mode),
					st.Mode,
					false,
					fmt.Sprintf("Set directory permissions on %s to %s", hostPath, st.Mode))
			default:
				addCheck("storage.dir."+st.Name, "pass",
					fmt.Sprintf("%s matches owner=%d:%d mode=%s", hostPath, stat.UID, stat.GID, st.Mode), "")
			}
		}

		// Storage mount planning.
		if obs.DokkuPresence == fsx.PresencePresent && appWillExist {
			switch obs.StoragePresence {
			case fsx.PresencePermissionDenied:
				addCheck("storage.mount."+st.Name, "fail", "Permission denied reading Dokku storage report", "Run with appropriate privileges")
				addBlocker("STORAGE_REPORT_PERMISSION_DENIED", "mount:"+st.ContainerPath, "Permission denied reading Dokku storage mappings", "Verify user permissions")
			case fsx.PresenceUnknown:
				if obs.AppPresence == fsx.PresencePresent {
					addCheck("storage.mount."+st.Name, "unknown", "Could not read Dokku storage report: "+obs.StorageError, "Run `dokku storage:report "+prof.App+"`")
					addBlocker("STORAGE_REPORT_UNKNOWN", "mount:"+st.ContainerPath, "Unable to inspect existing Dokku storage mounts", "Check Dokku storage plugin")
				}
			case fsx.PresencePresent, fsx.PresenceAbsent:
				desiredMount := formatMount(hostPath, st.ContainerPath, st.Access)
				var existing *dokku.MountSpec
				for i := range obs.StorageMounts {
					if obs.StorageMounts[i].ContainerPath == st.ContainerPath {
						existing = &obs.StorageMounts[i]
						break
					}
				}
				if existing == nil {
					addChange("mount:"+st.ContainerPath, "mount_storage", "absent", desiredMount, appRunning,
						fmt.Sprintf("Mount %s at %s (%s)", hostPath, st.ContainerPath, st.Access))
				} else if existing.HostPath != hostPath {
					addCheck("storage.mount."+st.Name, "fail",
						fmt.Sprintf("Container path %s is currently mounted from %s, expected %s", st.ContainerPath, existing.HostPath, hostPath),
						fmt.Sprintf("Migrate data explicitly from %s to %s before updating mount", existing.HostPath, hostPath))
					addBlocker("STORAGE_MOUNT_CONFLICT", "mount:"+st.ContainerPath,
						fmt.Sprintf("Conflicting existing mount %s -> %s (aura-deploy never auto-detaches)", existing.HostPath, existing.ContainerPath),
						fmt.Sprintf("Plan an explicit data migration from %s to %s, then unmount the old path manually", existing.HostPath, hostPath))
				} else if existing.Access != st.Access {
					addCheck("storage.mount."+st.Name, "fail",
						fmt.Sprintf("Mount %s -> %s has access %q, expected %q", existing.HostPath, existing.ContainerPath, existing.Access, st.Access),
						"Update mount access explicitly; aura-deploy will not silently downgrade ro to rw or auto-detach")
					addBlocker("STORAGE_MOUNT_ACCESS_MISMATCH", "mount:"+st.ContainerPath,
						fmt.Sprintf("Mount %s has access %q instead of %q", st.ContainerPath, existing.Access, st.Access),
						fmt.Sprintf("Explicitly replace mount %s with %s", existing.Raw, desiredMount))
				} else {
					addCheck("storage.mount."+st.Name, "pass",
						fmt.Sprintf("Mount %s -> %s (%s) matches profile", existing.HostPath, existing.ContainerPath, existing.Access), "")
				}
			}
		}
	}

	// 6. Postgres plugin, service, and link checks.
	plannedPostgresLink := false
	if prof.Postgres != nil && obs.DokkuPresence == fsx.PresencePresent {
		svc := prof.Postgres.Service
		switch obs.PostgresPluginPresence {
		case fsx.PresenceAbsent:
			addCheck("postgres.plugin", "fail", "Dokku postgres plugin is not installed", "Install dokku-postgres via Ops Capn or administrator runbook")
			addBlocker("POSTGRES_PLUGIN_MISSING", "postgres:"+svc, "Dokku postgres plugin is not installed", "Install dokku-postgres before applying")
		case fsx.PresencePermissionDenied:
			addCheck("postgres.plugin", "fail", "Permission denied listing Dokku plugins", "Run with appropriate privileges")
			addBlocker("POSTGRES_PLUGIN_PERMISSION_DENIED", "postgres:"+svc, "Permission denied checking Dokku plugins", "Verify user permissions")
		case fsx.PresenceUnknown:
			addCheck("postgres.plugin", "unknown", "Could not determine whether Dokku postgres plugin is installed", "Run `dokku plugin:list` on the host")
			addBlocker("POSTGRES_PLUGIN_UNKNOWN", "postgres:"+svc, "Unable to verify Dokku postgres plugin", "Check `dokku plugin:list`")
		case fsx.PresencePresent:
			addCheck("postgres.plugin", "pass", fmt.Sprintf("Dokku postgres plugin %s enabled", obs.PostgresPluginVersion), "")

			// Never replace a different existing database link.
			var otherLinks []string
			for _, linked := range obs.PostgresLinkedServices {
				if linked != svc {
					otherLinks = append(otherLinks, linked)
				}
			}
			if len(otherLinks) > 0 {
				addCheck("postgres.link", "fail",
					fmt.Sprintf("App %s is linked to different Postgres service(s): %s", prof.App, strings.Join(otherLinks, ", ")),
					"Review existing database link; aura-deploy never replaces a different existing database link")
				addBlocker("POSTGRES_DIFFERENT_SERVICE_LINKED", "postgres:"+svc,
					fmt.Sprintf("App %s is already linked to %s (profile expects %s)", prof.App, strings.Join(otherLinks, ", "), svc),
					"Verify whether the profile service name is correct or unlink manually after backup")
			} else {
				svcExists := slices.Contains(obs.PostgresServices, svc)
				svcLinked := slices.Contains(obs.PostgresLinkedServices, svc)

				switch {
				case svcExists && svcLinked:
					addCheck("postgres.link", "pass", fmt.Sprintf("Postgres service %s exists and is linked to %s", svc, prof.App), "")
				case !svcExists && !prof.Postgres.Provision:
					addCheck("postgres.service", "fail", fmt.Sprintf("Postgres service %s does not exist (provision=false)", svc),
						fmt.Sprintf("Create and link via Ops Capn: dokku postgres:create %s && dokku postgres:link %s %s", svc, svc, prof.App))
					addBlocker("POSTGRES_SERVICE_MISSING", "postgres:"+svc,
						fmt.Sprintf("Postgres service %s is absent and provision is false", svc),
						fmt.Sprintf("Run `dokku postgres:create %s && dokku postgres:link %s %s`", svc, svc, prof.App))
				case !svcExists && prof.Postgres.Provision:
					addChange("postgres:"+svc, "create_postgres", "absent", "present", false, fmt.Sprintf("Create Dokku Postgres service %s", svc))
					addChange("postgres-link:"+svc, "link_postgres", "unlinked", prof.App, appRunning, fmt.Sprintf("Link Postgres service %s to %s", svc, prof.App))
					plannedPostgresLink = true
				case svcExists && !svcLinked && !prof.Postgres.Provision:
					addCheck("postgres.link", "fail", fmt.Sprintf("Postgres service %s exists but is not linked to %s (provision=false)", svc, prof.App),
						fmt.Sprintf("Link via Ops Capn: dokku postgres:link %s %s", svc, prof.App))
					addBlocker("POSTGRES_SERVICE_UNLINKED", "postgres:"+svc,
						fmt.Sprintf("Postgres service %s is not linked to %s and provision is false", svc, prof.App),
						fmt.Sprintf("Run `dokku postgres:link %s %s`", svc, prof.App))
				case svcExists && !svcLinked && prof.Postgres.Provision:
					addChange("postgres-link:"+svc, "link_postgres", "unlinked", prof.App, appRunning, fmt.Sprintf("Link Postgres service %s to %s", svc, prof.App))
					plannedPostgresLink = true
				}
			}
		}
	}

	// 7. Required config keys (names only — never values).
	if len(prof.RequiredConfigKeys) > 0 && obs.DokkuPresence == fsx.PresencePresent {
		var missing []string
		for _, key := range prof.RequiredConfigKeys {
			if slices.Contains(obs.ConfigKeys, key) {
				continue
			}
			if key == "DATABASE_URL" && plannedPostgresLink {
				continue
			}
			missing = append(missing, key)
		}
		if len(missing) == 0 {
			addCheck("config.keys", "pass", fmt.Sprintf("All %d required config key(s) present", len(prof.RequiredConfigKeys)), "")
		} else {
			addCheck("config.keys", "warn",
				fmt.Sprintf("Missing required config key(s): %s", strings.Join(missing, ", ")),
				fmt.Sprintf("Set via Ops Capn or secret store: dokku config:set --no-restart %s %s", prof.App, formatKeyPlaceholders(missing)))
			rep.NextSteps = append(rep.NextSteps, fmt.Sprintf("Set missing secret/config keys from your secret store: %s", strings.Join(missing, ", ")))
		}
	}

	// 8. Final status, next steps, and exit code.
	exitCode := output.ExitOK
	switch {
	case len(rep.Blockers) > 0:
		rep.Status = "blocked"
		exitCode = output.ExitDrift
		rep.NextSteps = append(rep.NextSteps, "Resolve all blockers above before running apply")
	case len(rep.Changes) > 0:
		rep.Status = "drift"
		exitCode = output.ExitDrift
		rep.NextSteps = append(rep.NextSteps, fmt.Sprintf("Review planned changes and run: sudo aura-deploy apply --file <profile.yaml>"))
	default:
		rep.Status = "ok"
		exitCode = output.ExitOK
	}

	return Result{
		Report:   rep,
		ExitCode: exitCode,
	}
}

func formatMount(hostPath, containerPath, access string) string {
	if access == "ro" {
		return hostPath + ":" + containerPath + ":ro"
	}
	return hostPath + ":" + containerPath
}

func formatKeyPlaceholders(keys []string) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=<from-secret-store>"
	}
	return strings.Join(parts, " ")
}
