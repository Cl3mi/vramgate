package main

import (
	"context"
	"crypto/x509"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/Cl3mi/vramgate/internal/pki"
)

// caWarning is how much life the intermediate must have left for
// `ca status` to exit 0 (matches the health warning).
const caWarning = 30 * 24 * time.Hour

// caFlags are the flags of the ca commands.
type caFlags struct {
	dir, rootDir, dataDir, passFile, rootPassFile string
}

func (f *caFlags) register(fs *flag.FlagSet, passphrase bool) {
	fs.StringVar(&f.dir, "pki-dir", "/var/lib/vramgate/pki", "CA directory the orchestrator reads (serve's default is <dir of --state>/pki)")
	if !passphrase {
		fs.StringVar(&f.rootDir, "root-dir", "", "the root key directory, to report whether the root key is there")
		return
	}
	fs.StringVar(&f.rootDir, "root-dir", "", "the root key directory (required): outside --pki-dir, never mounted into the orchestrator")
	fs.StringVar(&f.dataDir, "data-dir", "", "the orchestrator's data directory, which holds --pki-dir: --root-dir must lie outside it")
	fs.StringVar(&f.passFile, "passphrase-file", "", "file holding the CA passphrase of the intermediate key, the one serve gets (required; never pass it on the command line)")
	fs.StringVar(&f.rootPassFile, "root-passphrase-file", "", "file holding the root key passphrase (required; a different one, kept off the box)")
}

func cmdCA(_ context.Context, sub string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("ca "+sub, flag.ContinueOnError)
	var f caFlags
	switch sub {
	case "init", "renew-intermediate":
		f.register(fs, true)
	case "status":
		f.register(fs, false)
	default:
		return fmt.Errorf("%w: unknown ca subcommand %q", errUsage, sub)
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if sub == "status" {
		return caStatus(f.dir, f.rootDir, out)
	}
	for _, req := range []struct{ name, value string }{{"root-dir", f.rootDir}, {"passphrase-file", f.passFile}, {"root-passphrase-file", f.rootPassFile}} {
		if req.value == "" {
			return fmt.Errorf("%w: --%s is required", errUsage, req.name)
		}
	}
	pass, err := pki.ReadPassphraseFile(f.passFile)
	if err != nil {
		return err
	}
	rootPass, err := pki.ReadPassphraseFile(f.rootPassFile)
	if err != nil {
		return err
	}
	now := time.Now()
	if sub == "init" {
		if err := pki.InitCA(f.dir, f.rootDir, f.dataDir, rootPass, pass, now); err != nil {
			return err
		}
		fmt.Fprintf(out, "CA created: the intermediate in %s, the root key in %s.\n"+
			"The root key and its passphrase are needed only to renew the intermediate (yearly); keep both off this machine.\n", f.dir, f.rootDir)
		return caStatus(f.dir, f.rootDir, out)
	}
	if err := pki.RenewIntermediate(f.dir, f.rootDir, f.dataDir, rootPass, pass, now); err != nil {
		return err
	}
	fmt.Fprintln(out, "Intermediate CA renewed. Restart vramgate serve: it loads the CA at start, and leaves issued from now on chain to the new intermediate.")
	return caStatus(f.dir, f.rootDir, out)
}

// caStatus prints the CA certificates and where the root key is, and fails
// (exit 1) if the chain does not verify, the intermediate has less than 30
// days left, or the root key is in the pki directory.
func caStatus(dir, rootDir string, out io.Writer) error {
	now := time.Now()
	st, err := pki.InspectCA(dir, rootDir, now)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CERTIFICATE\tSUBJECT\tNOT AFTER\tDAYS LEFT")
	for _, c := range []struct {
		name string
		cert *x509.Certificate
	}{{"root", st.Root}, {"intermediate", st.Intermediate}} {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n", c.name, c.cert.Subject.CommonName, c.cert.NotAfter.UTC().Format(time.RFC3339), int(c.cert.NotAfter.Sub(now).Hours()/24))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	switch {
	case st.RootKeyInPKIDir:
		fmt.Fprintf(out, "root key: %s (in the pki dir, where the orchestrator can read it)\n", st.RootKey)
	case st.RootKey != "":
		fmt.Fprintf(out, "root key: %s\n", st.RootKey)
	case rootDir != "":
		fmt.Fprintf(out, "root key: not on this box (not in %s or %s)\n", dir, rootDir)
	default:
		fmt.Fprintf(out, "root key: not in %s (--root-dir looks in the root key directory too)\n", dir)
	}
	if st.ChainErr != nil {
		fmt.Fprintf(out, "chain: %v\n", st.ChainErr)
		return fmt.Errorf("CA chain does not verify: %w", st.ChainErr)
	}
	fmt.Fprintln(out, "chain: ok")
	if st.RootKeyInPKIDir {
		return fmt.Errorf("the root key %s is in the pki dir: move it to the root key directory, off this machine", st.RootKey)
	}
	if left := st.Intermediate.NotAfter.Sub(now); left < caWarning {
		return fmt.Errorf("intermediate CA expires in %d days: run vramgate ca renew-intermediate", int(left.Hours()/24))
	}
	return nil
}
