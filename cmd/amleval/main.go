// Command amleval replays a synth dataset through the AML rules and reports,
// per rule and overall, how many planted instances were found (recall), how
// many alerts were right (precision), and how many false alerts the hard
// negatives caused. Alerts are matched to labelled instances by customer,
// typology (rule) and window overlap.
//
//	synth --seed 7 --customers 2000 --days 90 --out dir
//	amleval --data dir
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules/synthsrc"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "amleval:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("amleval", flag.ContinueOnError)
	data := fs.String("data", "", "directory written by cmd/synth (required)")
	payroll := fs.Bool("include-payroll", false, "ablation: let payroll inflows count towards rapid_in_out")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *data == "" {
		return fmt.Errorf("--data is required")
	}
	ds, err := loadDataset(*data)
	if err != nil {
		return err
	}
	insts, err := instances(ds.Labels)
	if err != nil {
		return err
	}
	events, err := synthsrc.Events(ds)
	if err != nil {
		return err
	}
	cfg := rules.DefaultConfig()
	cfg.RapidInOut.IncludePayroll = *payroll
	start := time.Now()
	alerts, st, err := rules.Run(cfg, events)
	if err != nil {
		return err
	}
	el := time.Since(start)
	rep := Evaluate(alerts, insts, len(events))
	_, _ = fmt.Fprintf(stdout, "events %d, alerts %d, customers %d, instances %d, replay %.0f events/s\n\n",
		len(events), len(alerts), st.Customers+st.Quiet, len(insts), float64(len(events))/el.Seconds())
	rep.Print(stdout)
	return nil
}
