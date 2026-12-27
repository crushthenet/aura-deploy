package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/crushthenet/aura-deploy/internal/apply"
	"github.com/crushthenet/aura-deploy/internal/backup"
	"github.com/crushthenet/aura-deploy/internal/discover"
	"github.com/crushthenet/aura-deploy/internal/doctor"
	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
	"github.com/crushthenet/aura-deploy/internal/output"
	"github.com/crushthenet/aura-deploy/internal/plan"
	"github.com/crushthenet/aura-deploy/internal/profile"
	"github.com/crushthenet/aura-deploy/internal/s3store"
)

// Version is set at release build time via -ldflags.
var Version = "0.1.0-dev"

// App wires CLI dependencies so commands can be tested cleanly without root or real Dokku.
type App struct {
	Runner        execx.Runner
	FS            fsx.WriteFS
	ProfileFS     fsx.FS
	Locker        fsx.Locker
	S3Store       s3store.ObjectStore
	GetEUID       func() int
	LockPath      string
	ProbeNameFunc func() string
	Stdout        io.Writer
	Stderr        io.Writer
}

// Run dispatches a CLI invocation and returns the process exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printUsage()
		return output.ExitError
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "inspect":
		return a.runInspect(ctx, rest)
	case "plan":
		return a.runPlan(ctx, rest)
	case "apply":
		return a.runApply(ctx, rest)
	case "doctor":
		return a.runDoctor(ctx, rest)
	case "backup":
		return a.runBackup(ctx, rest)
	case "list-backups":
		return a.runListBackups(ctx, rest)
	case "verify-backup":
		return a.runVerifyBackup(ctx, rest)
	case "restore":
		return a.runRestore(ctx, rest)
	case "version", "--version", "-v":
		fmt.Fprintf(a.Stdout, "aura-deploy %s\n", Version)
		return output.ExitOK
	case "help", "--help", "-h":
		a.printUsage()
		return output.ExitOK
	default:
		fmt.Fprintf(a.Stderr, "aura-deploy: unknown command %q\n", cmd)
		a.printUsage()
		return output.ExitError
	}
}

func (a *App) runInspect(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	appName := fs.String("app", "", "Dokku application name")
	filePath := fs.String("file", "", "optional profile YAML to also inspect declared host paths")
	jsonOut := fs.Bool("json", false, "emit versioned JSON to stdout")
	if err := fs.Parse(args); err != nil {
		return a.emitError("inspect", "", *jsonOut, err)
	}

	var extraPaths []string
	targetApp := strings.TrimSpace(*appName)
	if *filePath != "" {
		prof, err := profile.LoadFile(*filePath)
		if err != nil {
			return a.emitError("inspect", targetApp, *jsonOut, err)
		}
		if targetApp == "" {
			targetApp = prof.App
		}
		for _, st := range prof.Storage {
			extraPaths = append(extraPaths, prof.HostPath(st.Name))
		}
	}
	if targetApp == "" {
		return a.emitError("inspect", "", *jsonOut, fmt.Errorf("either --app or --file is required"))
	}

	ins := &discover.Inspector{Runner: a.Runner, FS: a.FS}
	obs := ins.InspectApp(ctx, targetApp, extraPaths)

	rep := output.NewReport("inspect", targetApp)
	rep.Observed = &obs
	rep.Status = "ok"

	if obs.DokkuPresence == fsx.PresencePermissionDenied {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "dokku.access",
			Status:  "fail",
			Message: "Permission denied running dokku",
			Remedy:  "Run with an account that can execute dokku (or via sudo)",
		})
	} else if obs.DokkuPresence == fsx.PresenceAbsent {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "dokku.access",
			Status:  "fail",
			Message: "Dokku is not installed",
		})
	} else if obs.DokkuPresence == fsx.PresencePresent && obs.DokkuVersion != nil {
		rep.Checks = append(rep.Checks, output.Check{
			ID:      "dokku.version",
			Status:  "pass",
			Message: fmt.Sprintf("Dokku %s detected", obs.DokkuVersion.Raw),
		})
	}

	return a.emitReport(rep, *jsonOut, output.ExitOK)
}

func (a *App) runPlan(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	filePath := fs.String("file", "", "path to profile YAML (required)")
	jsonOut := fs.Bool("json", false, "emit versioned JSON to stdout")
	if err := fs.Parse(args); err != nil {
		return a.emitError("plan", "", *jsonOut, err)
	}
	if strings.TrimSpace(*filePath) == "" {
		return a.emitError("plan", "", *jsonOut, fmt.Errorf("--file is required"))
	}

	prof, err := profile.LoadFile(*filePath)
	if err != nil {
		return a.emitError("plan", "", *jsonOut, err)
	}

	ins := &discover.Inspector{Runner: a.Runner, FS: a.FS}
	obs := ins.InspectProfile(ctx, prof)
	res := plan.Build(prof, obs, "plan")
	return a.emitReport(res.Report, *jsonOut, res.ExitCode)
}

func (a *App) runApply(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	filePath := fs.String("file", "", "path to profile YAML (required)")
	allowRestart := fs.Bool("allow-restart", false, "allow at most one app restart if changes require it")
	lockFile := fs.String("lock-file", "", "override exclusive host lock path")
	jsonOut := fs.Bool("json", false, "emit versioned JSON to stdout")
	if err := fs.Parse(args); err != nil {
		return a.emitError("apply", "", *jsonOut, err)
	}
	if strings.TrimSpace(*filePath) == "" {
		return a.emitError("apply", "", *jsonOut, fmt.Errorf("--file is required"))
	}

	// Verify profile file & parent directory permissions before privileged apply.
	euid := os.Geteuid()
	if a.GetEUID != nil {
		euid = a.GetEUID()
	}
	// Check profile path permissions before privileged apply (defaults to real OS filesystem).
	pfs := a.ProfileFS
	if pfs == nil {
		pfs = fsx.OSFS{}
	}
	if err := fsx.ValidatePrivilegedProfilePath(pfs, *filePath, euid); err != nil {
		return a.emitError("apply", "", *jsonOut, err)
	}

	prof, err := profile.LoadFile(*filePath)
	if err != nil {
		return a.emitError("apply", "", *jsonOut, err)
	}

	locker := a.Locker
	if locker == nil {
		locker = fsx.FileLocker{}
	}
	lp := a.LockPath
	if strings.TrimSpace(*lockFile) != "" {
		lp = strings.TrimSpace(*lockFile)
	}

	eng := &apply.Engine{
		Runner: a.Runner,
		FS:     a.FS,
		Locker: locker,
	}
	res := eng.Run(ctx, prof, apply.Options{
		LockPath:     lp,
		AllowRestart: *allowRestart,
	})
	return a.emitReport(res.Report, *jsonOut, res.ExitCode)
}

func (a *App) runDoctor(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	filePath := fs.String("file", "", "path to profile YAML (required)")
	probeWrite := fs.Bool("probe-write", false, "probe writable and read-only mounts as the actual runtime user")
	s3EnvFile := fs.String("s3-env-file", "", "path to 0600 S3 credentials env file (default /etc/aura-deploy/s3.env)")
	jsonOut := fs.Bool("json", false, "emit versioned JSON to stdout")
	if err := fs.Parse(args); err != nil {
		return a.emitError("doctor", "", *jsonOut, err)
	}
	if strings.TrimSpace(*filePath) == "" {
		return a.emitError("doctor", "", *jsonOut, fmt.Errorf("--file is required"))
	}

	prof, err := profile.LoadFile(*filePath)
	if err != nil {
		return a.emitError("doctor", "", *jsonOut, err)
	}

	eng := &doctor.Engine{
		Runner:  a.Runner,
		FS:      a.FS,
		EnvFS:   a.ProfileFS,
		GetEUID: a.GetEUID,
		S3Store: a.S3Store,
	}
	res := eng.Run(ctx, prof, doctor.Options{
		ProbeWrite:        *probeWrite,
		S3EnvFile:         *s3EnvFile,
		S3EnvFileExplicit: strings.TrimSpace(*s3EnvFile) != "",
		ProbeNameFunc:     a.ProbeNameFunc,
	})
	return a.emitReport(res.Report, *jsonOut, res.ExitCode)
}

func (a *App) runBackup(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	filePath := fs.String("file", "", "path to profile YAML (required)")
	outPath := fs.String("output", "", "local path to write encrypted backup bundle")
	keyFile := fs.String("key-file", "", "path to 0600 backup encryption key file (required)")
	upload := fs.Bool("upload", false, "upload encrypted backup directly to profile backup.s3 target")
	keepLocal := fs.Bool("keep-local", false, "retain local encrypted archive after uploading to S3")
	s3EnvFile := fs.String("s3-env-file", "", "path to 0600 S3 credentials env file (default /etc/aura-deploy/s3.env)")
	jsonOut := fs.Bool("json", false, "emit versioned JSON to stdout")
	if err := fs.Parse(args); err != nil {
		return a.emitError("backup", "", *jsonOut, err)
	}
	if strings.TrimSpace(*filePath) == "" {
		return a.emitError("backup", "", *jsonOut, fmt.Errorf("--file is required"))
	}
	prof, err := profile.LoadFile(*filePath)
	if err != nil {
		return a.emitError("backup", "", *jsonOut, err)
	}
	eng := &backup.Engine{
		Runner:  a.Runner,
		FS:      a.FS,
		EnvFS:   a.ProfileFS,
		GetEUID: a.GetEUID,
		S3Store: a.S3Store,
	}
	res := eng.Backup(ctx, prof, backup.BackupOptions{
		OutputPath:        *outPath,
		KeyFile:           *keyFile,
		Upload:            *upload,
		KeepLocal:         *keepLocal,
		S3EnvFile:         *s3EnvFile,
		S3EnvFileExplicit: strings.TrimSpace(*s3EnvFile) != "",
	})
	return a.emitReport(res.Report, *jsonOut, res.ExitCode)
}

func (a *App) runListBackups(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("list-backups", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	filePath := fs.String("file", "", "path to profile YAML (required)")
	s3EnvFile := fs.String("s3-env-file", "", "path to 0600 S3 credentials env file (default /etc/aura-deploy/s3.env)")
	jsonOut := fs.Bool("json", false, "emit versioned JSON to stdout")
	if err := fs.Parse(args); err != nil {
		return a.emitError("list-backups", "", *jsonOut, err)
	}
	if strings.TrimSpace(*filePath) == "" {
		return a.emitError("list-backups", "", *jsonOut, fmt.Errorf("--file is required"))
	}
	prof, err := profile.LoadFile(*filePath)
	if err != nil {
		return a.emitError("list-backups", "", *jsonOut, err)
	}
	eng := &backup.Engine{
		Runner:  a.Runner,
		FS:      a.FS,
		EnvFS:   a.ProfileFS,
		GetEUID: a.GetEUID,
		S3Store: a.S3Store,
	}
	res := eng.ListBackups(ctx, prof, backup.ListOptions{
		S3EnvFile:         *s3EnvFile,
		S3EnvFileExplicit: strings.TrimSpace(*s3EnvFile) != "",
	})
	return a.emitReport(res.Report, *jsonOut, res.ExitCode)
}

func (a *App) runVerifyBackup(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("verify-backup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	filePath := fs.String("file", "", "path to profile YAML (required)")
	archivePath := fs.String("archive", "", "local path or s3:// URI of encrypted backup bundle")
	latest := fs.Bool("latest", false, "verify the newest remote backup in profile backup.s3")
	keyFile := fs.String("key-file", "", "path to 0600 backup encryption key file (required)")
	s3EnvFile := fs.String("s3-env-file", "", "path to 0600 S3 credentials env file (default /etc/aura-deploy/s3.env)")
	jsonOut := fs.Bool("json", false, "emit versioned JSON to stdout")
	if err := fs.Parse(args); err != nil {
		return a.emitError("verify-backup", "", *jsonOut, err)
	}
	if strings.TrimSpace(*filePath) == "" {
		return a.emitError("verify-backup", "", *jsonOut, fmt.Errorf("--file is required"))
	}
	prof, err := profile.LoadFile(*filePath)
	if err != nil {
		return a.emitError("verify-backup", "", *jsonOut, err)
	}
	eng := &backup.Engine{
		Runner:  a.Runner,
		FS:      a.FS,
		EnvFS:   a.ProfileFS,
		GetEUID: a.GetEUID,
		S3Store: a.S3Store,
	}
	res := eng.Verify(ctx, prof, backup.VerifyOptions{
		ArchivePath:       *archivePath,
		Latest:            *latest,
		KeyFile:           *keyFile,
		S3EnvFile:         *s3EnvFile,
		S3EnvFileExplicit: strings.TrimSpace(*s3EnvFile) != "",
	})
	return a.emitReport(res.Report, *jsonOut, res.ExitCode)
}

func (a *App) runRestore(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	filePath := fs.String("file", "", "path to profile YAML (required)")
	archivePath := fs.String("archive", "", "local path or s3:// URI of encrypted backup bundle")
	latest := fs.Bool("latest", false, "restore from the newest remote backup in profile backup.s3")
	keyFile := fs.String("key-file", "", "path to 0600 backup encryption key file (required)")
	s3EnvFile := fs.String("s3-env-file", "", "path to 0600 S3 credentials env file (default /etc/aura-deploy/s3.env)")
	execute := fs.Bool("execute", false, "execute restore (defaults to read-only preview)")
	jsonOut := fs.Bool("json", false, "emit versioned JSON to stdout")
	if err := fs.Parse(args); err != nil {
		return a.emitError("restore", "", *jsonOut, err)
	}
	if strings.TrimSpace(*filePath) == "" {
		return a.emitError("restore", "", *jsonOut, fmt.Errorf("--file is required"))
	}
	prof, err := profile.LoadFile(*filePath)
	if err != nil {
		return a.emitError("restore", "", *jsonOut, err)
	}
	eng := &backup.Engine{
		Runner:  a.Runner,
		FS:      a.FS,
		EnvFS:   a.ProfileFS,
		GetEUID: a.GetEUID,
		S3Store: a.S3Store,
	}
	res := eng.Restore(ctx, prof, backup.RestoreOptions{
		ArchivePath:       *archivePath,
		Latest:            *latest,
		KeyFile:           *keyFile,
		S3EnvFile:         *s3EnvFile,
		S3EnvFileExplicit: strings.TrimSpace(*s3EnvFile) != "",
		Execute:           *execute,
	})
	return a.emitReport(res.Report, *jsonOut, res.ExitCode)
}

func (a *App) emitReport(rep output.Report, jsonOut bool, exitCode int) int {
	if jsonOut {
		if err := output.WriteJSON(a.Stdout, rep); err != nil {
			fmt.Fprintf(a.Stderr, "aura-deploy: encode json: %v\n", err)
			return output.ExitError
		}
		return exitCode
	}
	output.WriteHuman(a.Stdout, rep)
	return exitCode
}

func (a *App) emitError(cmd, app string, jsonOut bool, err error) int {
	rep := output.NewReport(cmd, app)
	rep.Status = "error"
	rep.Error = err.Error()
	if jsonOut {
		_ = output.WriteJSON(a.Stdout, rep)
		return output.ExitError
	}
	fmt.Fprintf(a.Stderr, "aura-deploy %s: %s\n", cmd, rep.Error)
	return output.ExitError
}

func (a *App) printUsage() {
	fmt.Fprintln(a.Stderr, `usage: aura-deploy <command> [flags]

Commands:
  inspect        --app <name> [--file <profile.yaml>] [--json]                Read-only host and app discovery
  plan           --file <profile.yaml> [--json]                               Compute ordered changes and blockers
  apply          --file <profile.yaml> [--allow-restart] [--json]             Apply planned host changes under lock
  doctor         --file <profile.yaml> [--probe-write] [--json]               Verify host, mounts, S3, and runtime access
  backup         --file <profile.yaml> --key-file <key> [--upload]            Create encrypted backup (local or S3)
  list-backups   --file <profile.yaml> [--s3-env-file <path>] [--json]        List remote S3 encrypted backups
  verify-backup  --file <profile.yaml> (--archive <p> | --latest) --key-file  Verify backup authenticity & freshness
  restore        --file <profile.yaml> (--archive <p> | --latest) --key-file  Preview or --execute restore into empty target
  version                                                                     Print CLI version`)
}
