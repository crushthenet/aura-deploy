package main

import (
	"context"
	"os"

	"github.com/crushthenet/aura-deploy/internal/cli"
	"github.com/crushthenet/aura-deploy/internal/execx"
	"github.com/crushthenet/aura-deploy/internal/fsx"
)

func main() {
	app := &cli.App{
		Runner:  execx.NewOSRunner(),
		FS:      fsx.OSFS{},
		Locker:  fsx.FileLocker{},
		GetEUID: os.Geteuid,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
	}
	os.Exit(app.Run(context.Background(), os.Args[1:]))
}
