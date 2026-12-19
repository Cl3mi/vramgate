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
	dir, passFile string
}

func (f *caFlags) register(fs *flag.FlagSet, passphrase bool) {
	fs.StringVar(&f.dir, "pki-dir", "/var/lib/vramgate/pki", "CA directory (serve's default is <dir of --state>/pki)")
	if passphrase {
		fs.StringVar(&f.passFile, "passphrase-file", "", "file holding the CA key passphrase (required; never pass it on the command line)")
	}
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
		return caStatus(f.dir, out)
	}
	if f.passFile == "" {
		return fmt.Errorf("%w: --passphrase-file is required", errUsage)
	}
	pass, err := pki.ReadPassphraseFile(f.passFile)
	if err != nil {
		return err
	}
	now := time.Now()
	if sub == "init" {
		if err := pki.InitCA(f.dir, pass, now); err != nil {
			return err
		}
		fmt.Fprintf(out, "CA created in %s.\n%s is needed only to renew the intermediate (yearly); you may move it off this machine.\n", f.dir, pki.RootKeyFile)
		return caStatus(f.dir, out)
	}
	if err := pki.RenewIntermediate(f.dir, pass, now); err != nil {
		return err
	}
	fmt.Fprintln(out, "Intermediate CA renewed. Restart vramgate serve: it loads the CA at start, and leaves issued from now on chain to the new intermediate.")
	return caStatus(f.dir, out)
}

// caStatus prints the CA certificates and fails (exit 1) if the chain does
// not verify or the intermediate has less than 30 days left.
func caStatus(dir string, out io.Writer) error {
	now := time.Now()
	st, err := pki.InspectCA(dir, now)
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
	key := "absent (renew-intermediate needs it back)"
	if st.RootKeyPresent {
		key = "present"
	}
	fmt.Fprintf(out, "root key: %s\n", key)
	if st.ChainErr != nil {
		fmt.Fprintf(out, "chain: %v\n", st.ChainErr)
		return fmt.Errorf("CA chain does not verify: %w", st.ChainErr)
	}
	fmt.Fprintln(out, "chain: ok")
	if left := st.Intermediate.NotAfter.Sub(now); left < caWarning {
		return fmt.Errorf("intermediate CA expires in %d days: run vramgate ca renew-intermediate", int(left.Hours()/24))
	}
	return nil
}
