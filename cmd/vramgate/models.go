package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/store"
)

func cmdModelsPull(ctx context.Context, args []string, out io.Writer, log *slog.Logger) error {
	fs := flag.NewFlagSet("models pull", flag.ContinueOnError)
	var sf storeFlags
	sf.register(fs)
	all := fs.Bool("all", false, "pull every model in the catalog")
	hfEndpoint := fs.String("hf-endpoint", "https://huggingface.co", "Hugging Face Hub base URL (or a mirror)")
	tokenFile := fs.String("hf-token-file", "", "file holding a Hugging Face token (default: $HF_TOKEN)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	ids := fs.Args()
	for _, id := range ids {
		if strings.HasPrefix(id, "-") {
			return fmt.Errorf("%w: %q looks like a flag; flags must come before model names", errUsage, id)
		}
	}
	if *all && len(ids) > 0 {
		return fmt.Errorf("%w: --all cannot be combined with model names", errUsage)
	}
	cat, err := catalog.Load(sf.catalog)
	if err != nil {
		return err
	}
	if *all {
		ids = nil
		for _, m := range cat.Models {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return errors.New("name the models to pull, or pass --all")
	}
	token, err := hfToken(*tokenFile)
	if err != nil {
		return err
	}
	hub := store.NewHFClient(*hfEndpoint, token)
	storeDir, err := sf.storeDir()
	if err != nil {
		return err
	}
	st := store.New(storeDir)
	for _, id := range ids {
		m, ok := cat.Get(id)
		if !ok {
			return fmt.Errorf("model %q is not in the catalog", id)
		}
		if m.InImage() {
			fmt.Fprintf(out, "%s@%s: weights are in the image\n", id, shortRevision(m.Revision()))
			continue
		}
		man, err := st.Pull(ctx, hub, m, log)
		if errors.Is(err, context.Canceled) {
			return errors.New("interrupted; rerun to resume")
		}
		if errors.Is(err, store.ErrPullInProgress) {
			return err // already names the model
		}
		if err != nil {
			return fmt.Errorf("pull %s: %w", id, err)
		}
		fmt.Fprintf(out, "%s@%s: %d files verified\n", id, man.Revision[:12], len(man.Files))
	}
	return nil
}

// shortRevision abbreviates a commit or an image digest (sha256:<hex>) to
// 12 hex digits.
func shortRevision(rev string) string {
	prefix, hex, ok := strings.Cut(rev, ":")
	if !ok {
		prefix, hex = "", rev
	} else {
		prefix += ":"
	}
	return prefix + hex[:min(12, len(hex))]
}

func hfToken(file string) (string, error) {
	if file == "" {
		return os.Getenv("HF_TOKEN"), nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

func cmdModelsList(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("models list", flag.ContinueOnError)
	var sf storeFlags
	sf.register(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	cat, err := catalog.Load(sf.catalog)
	if err != nil {
		return err
	}
	storeDir, err := sf.storeDir()
	if err != nil {
		return err
	}
	st := store.New(storeDir)
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tMODALITY\tRUNTIME\tREVISION\tSTATUS\tSIZE")
	for _, m := range cat.Models {
		status, size := "not pulled", "-"
		if m.InImage() {
			status = "in image"
		} else if man, err := st.Manifest(m); err == nil {
			var total int64
			for _, f := range man.Files {
				total += f.Size
			}
			status, size = "pulled", humanBytes(total)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", m.ID, m.Modality, m.Runtime, shortRevision(m.Revision()), status, size)
	}
	return tw.Flush()
}

// cmdModelsGC removes the store entries that no model of the catalog
// references (store.GC). It needs --catalog: with the default, it would
// remove the models of the catalog the gateway actually serves.
func cmdModelsGC(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("models gc", flag.ContinueOnError)
	var sf storeFlags
	sf.register(fs)
	dryRun := fs.Bool("dry-run", false, "only list what would be removed")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	named := false
	fs.Visit(func(f *flag.Flag) { named = named || f.Name == "catalog" })
	if !named {
		return fmt.Errorf("%w: models gc needs --catalog, the catalog the gateway serves: it removes every model that catalog does not reference", errUsage)
	}
	cat, err := catalog.Load(sf.catalog)
	if err != nil {
		return err
	}
	if len(cat.Models) == 0 {
		return fmt.Errorf("catalog %s has no models: gc would empty the store", sf.catalog)
	}
	storeDir, err := sf.storeDir()
	if err != nil {
		return err
	}
	found, err := store.New(storeDir).GC(cat.Models, *dryRun)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		fmt.Fprintln(out, "nothing to remove")
		return nil
	}
	done := "removed"
	if *dryRun {
		done = "would remove"
	}
	var freed int64
	kept := 0
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, g := range found {
		if g.Err != nil {
			kept++
			fmt.Fprintf(tw, "kept\t%s\t%s\t%s\t%v\n", g.Path, g.Kind, humanBytes(g.Bytes), g.Err)
			continue
		}
		freed += g.Bytes
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", done, g.Path, g.Kind, humanBytes(g.Bytes))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if *dryRun {
		fmt.Fprintf(out, "would free %s; run without --dry-run to remove\n", humanBytes(freed))
	} else {
		fmt.Fprintf(out, "freed %s\n", humanBytes(freed))
	}
	switch kept {
	case 0:
		return nil
	case 1:
		return errors.New("1 entry not removed")
	}
	return fmt.Errorf("%d entries not removed", kept)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
