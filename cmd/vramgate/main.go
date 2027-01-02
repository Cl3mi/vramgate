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
	"path/filepath"
	"syscall"
)

var version = "dev"

const usage = `usage: vramgate <command> [flags]

commands:
  serve              run the gateway
  models pull        download and verify model weights into the local store
  models list        show catalog models and whether they are pulled
  models gc          remove store entries the catalog does not reference (needs --catalog;
                     --dry-run lists them)
  models status      show what the running gateway has loaded (admin socket)
  models activate    pin models, or make them on-demand with --on-demand
  models deactivate  stop serving models and unload them (--all: every model)
  models swap        point an alias at another model: swap <alias> <from> <to>
  models standby     put idle models to sleep (vLLM sleep mode); a request wakes them
  ca init            create the mTLS root CA (key in --root-dir) and intermediate CA (in --pki-dir)
  ca status          show the CA certificates and where the root key is; exit 1 if the
                     intermediate has < 30 days left or the root key is in --pki-dir
  ca renew-intermediate  issue a new intermediate CA (needs the root key from --root-dir)
  catalog check      check a catalog against the GPU it declares, or this host's (--host): compute
                     capability, fit with the pinned models (--state), pickle weights, the
                     runtimes' dry run; exit 0 ok, 1 warning, 2 failure
  bench              measure a running gateway: TTFT, tokens/s, latency per model; --disruptive also
                     cold loads, sleep and wake, swaps; restores modes and aliases; report as JSON
                     and Markdown
  bench report       render a bench report, or update the generated tables in docs (--update)
  litellm-config     print LiteLLM's config for the catalog (aliases and ids, all routed here)
  health             show the gateway's aggregate health; exit 0 ok, 1 degraded, 2 failing
  doctor             check the host: GPU driver, CUDA, CDI, Docker, disk, clock, certificates,
                     catalog, runtime images, the running gateway; exit 0 ok, 1 warning, 2 failure
  sidecar            mTLS proxy for a component that cannot do mTLS (Caddy, LiteLLM)
  healthcheck        exit 0 if /healthz answers 200 (container healthcheck; default: the health listener)
  version            print the version

Run "vramgate <command> -h" for the flags of a command.
`

var errUsage = errors.New("usage")

// errReported marks an error that was already printed (by the flag package).
var errReported = errors.New("flag error already reported")

// parseFlags parses args; any failure other than -h is reported once by the
// flag package itself and returned as errReported.
func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errReported
	}
	return nil
}

// noArgs rejects stray positional arguments.
func noArgs(fs *flag.FlagSet) error {
	if fs.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q (flags must come before arguments)", errUsage, fs.Arg(0))
	}
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	err := run(ctx, stop, os.Args[1:], os.Stdout, log)
	stop()
	var ee *exitError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp), errors.Is(err, errReported):
	case errors.As(err, &ee):
		if ee.err != nil {
			fmt.Fprintln(os.Stderr, "vramgate:", ee.err)
		}
	case err == errUsage: //nolint:errorlint // bare sentinel: no message of its own
		fmt.Fprint(os.Stderr, usage)
	default:
		fmt.Fprintln(os.Stderr, "vramgate:", err)
	}
	os.Exit(exitCode(err))
}

// exitError ends the process with a specific status (`vramgate health`),
// printing err if there is one.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit status %d", e.code)
}

func (e *exitError) Unwrap() error { return e.err }

// exitCode maps the result of run to the process exit status: 2 for usage
// errors, 1 for other failures, or an exitError's own code.
func exitCode(err error) int {
	var ee *exitError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &ee):
		return ee.code
	case errors.Is(err, errReported), errors.Is(err, errUsage):
		return 2
	}
	return 1
}

// run executes one command. stop releases the signal handler so that a second
// interrupt terminates the process instead of being swallowed.
func run(ctx context.Context, stop func(), args []string, out io.Writer, log *slog.Logger) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(out, usage)
		return nil
	case "serve":
		return cmdServe(ctx, stop, args[1:], log)
	case "models":
		if len(args) < 2 {
			return errUsage
		}
		switch args[1] {
		case "pull":
			return cmdModelsPull(ctx, args[2:], out, log)
		case "list":
			return cmdModelsList(args[2:], out)
		case "gc":
			return cmdModelsGC(args[2:], out)
		case "status":
			return cmdModelsStatus(ctx, args[2:], out)
		case "activate":
			return cmdModelsActivate(ctx, args[2:], out)
		case "deactivate":
			return cmdModelsDeactivate(ctx, args[2:], out)
		case "swap":
			return cmdModelsSwap(ctx, args[2:], out)
		case "standby":
			return cmdModelsStandby(ctx, args[2:], out)
		}
	case "ca":
		if len(args) < 2 {
			return fmt.Errorf("%w: ca needs a subcommand: init, status or renew-intermediate", errUsage)
		}
		return cmdCA(ctx, args[1], args[2:], out)
	case "catalog":
		return cmdCatalog(ctx, args[1:], out)
	case "bench":
		return cmdBench(ctx, args[1:], os.Stdin, out, os.Stderr)
	case "litellm-config":
		return cmdLiteLLMConfig(args[1:], out)
	case "sidecar":
		return cmdSidecar(ctx, stop, args[1:], log)
	case "health":
		return cmdHealth(ctx, args[1:], out)
	case "doctor":
		return cmdDoctor(ctx, args[1:], out)
	case "healthcheck":
		return cmdHealthcheck(ctx, args[1:])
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

// storeDir returns the model store as an absolute path: it becomes a Docker
// bind-mount source, which Docker requires to be absolute.
func (f *storeFlags) storeDir() (string, error) {
	dir, err := filepath.Abs(f.store)
	if err != nil {
		return "", fmt.Errorf("resolve --store %q: %w", f.store, err)
	}
	return dir, nil
}
