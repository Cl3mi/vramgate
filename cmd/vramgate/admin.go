package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/state"
)

// adminFlags are the flags of commands that talk to a running server.
type adminFlags struct {
	socket  string
	timeout time.Duration
}

func (f *adminFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.socket, "admin-socket", "/run/vramgate/admin.sock", "admin API Unix socket")
}

func (f *adminFlags) registerTimeout(fs *flag.FlagSet) {
	fs.DurationVar(&f.timeout, "timeout", 15*time.Minute, "how long to wait for the server")
}

// validate rejects a timeout that would expire immediately.
func (f *adminFlags) validate() error {
	if f.timeout <= 0 {
		return fmt.Errorf("%w: --timeout must be positive", errUsage)
	}
	return nil
}

// modelArgs returns the positional model ids, rejecting flags placed after them.
func modelArgs(fs *flag.FlagSet) ([]string, error) {
	for _, a := range fs.Args() {
		if strings.HasPrefix(a, "-") {
			return nil, fmt.Errorf("%w: %q looks like a flag; flags must come before model names", errUsage, a)
		}
	}
	return fs.Args(), nil
}

func cmdModelsActivate(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("models activate", flag.ContinueOnError)
	var af adminFlags
	af.register(fs)
	af.registerTimeout(fs)
	onDemand := fs.Bool("on-demand", false, "load on first request and allow eviction, instead of pinning")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := af.validate(); err != nil {
		return err
	}
	ids, err := modelArgs(fs)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return fmt.Errorf("%w: name the models to activate", errUsage)
	}
	mode := state.Pinned
	if *onDemand {
		mode = state.OnDemand
	}
	ctx, cancel := context.WithTimeout(ctx, af.timeout)
	defer cancel()
	cl := admin.NewClient(af.socket)
	var errs []error
	for _, id := range ids {
		if err := cl.Activate(ctx, id, mode); err != nil {
			errs = append(errs, fmt.Errorf("activate %s: %w", id, err))
			continue
		}
		fmt.Fprintf(out, "%s: %s\n", id, mode)
	}
	return errors.Join(errs...)
}

func cmdModelsDeactivate(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("models deactivate", flag.ContinueOnError)
	var af adminFlags
	af.register(fs)
	af.registerTimeout(fs)
	all := fs.Bool("all", false, "deactivate every model (a full stop of all runtimes)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := af.validate(); err != nil {
		return err
	}
	ids, err := modelArgs(fs)
	if err != nil {
		return err
	}
	if *all == (len(ids) > 0) {
		return fmt.Errorf("%w: name the models to deactivate, or pass --all", errUsage)
	}
	ctx, cancel := context.WithTimeout(ctx, af.timeout)
	defer cancel()
	cl := admin.NewClient(af.socket)
	if *all {
		st, err := cl.Status(ctx)
		if err != nil {
			return err
		}
		for _, m := range st.Models {
			ids = append(ids, m.ID)
		}
	}
	var errs []error
	for _, id := range ids {
		if err := cl.Deactivate(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("deactivate %s: %w", id, err))
			continue
		}
		fmt.Fprintf(out, "%s: disabled\n", id)
	}
	return errors.Join(errs...)
}

func cmdModelsStandby(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("models standby", flag.ContinueOnError)
	var af adminFlags
	af.register(fs)
	af.registerTimeout(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := af.validate(); err != nil {
		return err
	}
	ids, err := modelArgs(fs)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return fmt.Errorf("%w: name the models to put to sleep", errUsage)
	}
	ctx, cancel := context.WithTimeout(ctx, af.timeout)
	defer cancel()
	cl := admin.NewClient(af.socket)
	var errs []error
	for _, id := range ids {
		if err := cl.Standby(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("standby %s: %w", id, err))
			continue
		}
		fmt.Fprintf(out, "%s: sleeping\n", id)
	}
	return errors.Join(errs...)
}

func cmdModelsSwap(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("models swap", flag.ContinueOnError)
	var af adminFlags
	af.register(fs)
	af.registerTimeout(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := af.validate(); err != nil {
		return err
	}
	ids, err := modelArgs(fs)
	if err != nil {
		return err
	}
	if len(ids) != 3 {
		return fmt.Errorf("%w: usage: vramgate models swap [flags] <alias> <from-id> <to-id>", errUsage)
	}
	ctx, cancel := context.WithTimeout(ctx, af.timeout)
	defer cancel()
	began := time.Now()
	if err := admin.NewClient(af.socket).Swap(ctx, ids[0], ids[1], ids[2]); err != nil {
		return fmt.Errorf("swap: %w", err)
	}
	fmt.Fprintf(out, "%s: %s -> %s (%s)\n", ids[0], ids[1], ids[2], time.Since(began).Round(time.Millisecond))
	return nil
}

func cmdModelsStatus(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("models status", flag.ContinueOnError)
	var af adminFlags
	af.register(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	st, err := admin.NewClient(af.socket).Status(ctx)
	if err != nil {
		return err
	}
	reserved := 0
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tMODE\tPHASE\tRESERVED\tNEED\tLEARNED\tSTANDBY\tIN-FLIGHT\tQUEUED\tREASON")
	for _, m := range st.Models {
		reserved += m.ReservedMiB
		standby := "-"
		if m.StandbyMiB > 0 {
			standby = strconv.Itoa(m.StandbyMiB)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%s\t%d\t%d\t%s\n", m.ID, m.Mode, m.Phase,
			m.ReservedMiB, m.NeedMiB, m.LearnedMiB, standby, m.InFlight, m.Queued, m.Reason)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(out, "\nVRAM reserved %d of %d MiB\n", reserved, st.BudgetMiB)
	for _, a := range slices.Sorted(maps.Keys(st.Aliases)) {
		fmt.Fprintf(out, "alias %s -> %s\n", a, st.Aliases[a])
	}
	if st.Swapping != "" {
		fmt.Fprintf(out, "swap in progress: %s\n", st.Swapping)
	}
	return nil
}
