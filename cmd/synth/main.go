// Command synth writes a deterministic synthetic bank population with
// ground-truth AML labels as JSON Lines plus a manifest. Synthetic data only.
//
//	synth --seed 42 --customers 2000 --days 90 --out dir
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "synth:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("synth", flag.ContinueOnError)
	seed := fs.Uint64("seed", 42, "random seed; same seed and parameters give identical files")
	customers := fs.Int("customers", 2000, fmt.Sprintf("number of customers (%d..%d)", synth.MinCustomers, synth.MaxCustomers))
	days := fs.Int("days", 90, fmt.Sprintf("days simulated (%d..%d)", synth.MinDays, synth.MaxDays))
	out := fs.String("out", "", "output directory (required; created if missing)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return fmt.Errorf("--out is required")
	}
	ds, err := synth.Generate(synth.Config{Seed: *seed, Customers: *customers, Days: *days})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o750); err != nil {
		return err
	}
	m, err := synth.Write(ds, func(name string) (io.WriteCloser, error) {
		return os.OpenFile(filepath.Join(*out, filepath.Base(name)), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- name is one of the fixed file names
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "wrote %d customers, %d transactions, %d labels to %s\n",
		m.Counts["customers"], m.Counts["transactions"], m.Counts["labels"], *out)
	return err
}
