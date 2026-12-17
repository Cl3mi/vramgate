// Command vramgate serves local models from GPU memory behind an
// OpenAI-compatible API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

var version = "dev"

const usage = `usage: vramgate <command> [flags]

commands:
  serve          run the gateway
  models pull    download and verify model weights into the local store
  models list    show catalog models and whether they are pulled
  version        print the version

Run "vramgate <command> -h" for the flags of a command.
`

var errUsage = errors.New("usage")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	err := run(ctx, os.Args[1:], os.Stdout, log)
	stop()
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
	case errors.Is(err, errUsage):
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "vramgate:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer, log *slog.Logger) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "serve":
		return cmdServe(ctx, args[1:], log)
	case "models":
		if len(args) < 2 {
			return errUsage
		}
		switch args[1] {
		case "pull":
			return cmdModelsPull(ctx, args[2:], out, log)
		case "list":
			return cmdModelsList(args[2:], out)
		}
	case "version":
		fmt.Fprintln(out, version)
		return nil
	}
	return errUsage
}

// storeFlags are the flags shared by every command that reads the catalog.
type storeFlags struct {
	catalog string
	store   string
}

func (f *storeFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.catalog, "catalog", "catalog/dev.yaml", "model catalog file")
	fs.StringVar(&f.store, "store", "/var/lib/vramgate/models", "model store directory")
}
