package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/health"
)

// cmdHealth prints the aggregate health of the running gateway and exits
// 0 (ok), 1 (degraded) or 2 (failing; also when the gateway is unreachable).
func cmdHealth(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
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
	r, err := admin.NewClient(af.socket).Health(ctx)
	if err != nil {
		return &exitError{code: health.Failing.ExitCode(), err: err}
	}
	printHealth(out, r)
	if code := r.Level().ExitCode(); code != 0 {
		return &exitError{code: code}
	}
	return nil
}

func printHealth(out io.Writer, r health.Report) {
	fmt.Fprintf(out, "status: %s\n", r.Level())
	if r.MTLS != "" {
		fmt.Fprintf(out, "mtls: %s\n", r.MTLS)
	}
	for _, reason := range r.Reasons {
		fmt.Fprintf(out, "reason: %s\n", reason)
	}
	if len(r.Certificates) == 0 {
		return
	}
	fmt.Fprintln(out)
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CERTIFICATE\tNOT AFTER\tLEFT\tERROR")
	for _, c := range r.Certificates {
		left, notAfter := "-", "-"
		if !c.NotAfter.IsZero() {
			notAfter = c.NotAfter.UTC().Format(time.RFC3339)
			left = time.Until(c.NotAfter).Round(time.Second).String()
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", c.Name, notAfter, left, c.Error)
	}
	_ = tw.Flush()
}
