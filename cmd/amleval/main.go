// Command amleval replays a synth dataset through the AML rules and reports,
// per rule and overall, how many planted instances were found (recall), how
// many alerts were right (precision), and how many false alerts the hard
// negatives caused. Alerts are matched to labelled instances by customer,
// typology (rule) and window overlap.
//
//	synth --seed 7 --customers 2000 --days 90 --out dir
//	amleval --data dir
//
// With --rules it scores a settings file for the service (AML_RULES_FILE)
// before anyone uses it. With --report it generates the populations itself,
// in memory, and writes the markdown kept in docs/design/aml-rules-eval.md:
//
//	amleval --report
//	amleval --report --rules rules.json
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules/synthsrc"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "amleval:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("amleval", flag.ContinueOnError)
	data := fs.String("data", "", "directory written by cmd/synth (this or --report is required)")
	report := fs.Bool("report", false, "generate the populations in memory and write a markdown report")
	seeds := fs.String("seeds", "7,101,202,20261222", "with --report: comma-separated synth seeds")
	customers := fs.Int("customers", 2000, "with --report: synth customers")
	days := fs.Int("days", 90, "with --report: synth days")
	file := fs.String("rules", "", "rule settings file, as AML_RULES_FILE; empty for the defaults")
	payroll := fs.Bool("include-payroll", false, "ablation: let payroll inflows count towards rapid_in_out")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*data == "") == !*report {
		return errors.New("one of --data and --report is required")
	}
	cfg := rules.DefaultConfig()
	if *file != "" {
		f, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if cfg, err = rules.LoadConfig(f); err != nil {
			return fmt.Errorf("--rules: %w", err)
		}
	}
	if *payroll {
		cfg.RapidInOut.IncludePayroll = true
	}
	if *report {
		var ss []uint64
		for _, s := range strings.Split(*seeds, ",") {
			n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
			if err != nil {
				return fmt.Errorf("--seeds: %q is not a seed", s)
			}
			ss = append(ss, n)
		}
		return writeReport(stdout, cfg, ss, *customers, *days)
	}
	ds, err := loadDataset(*data)
	if err != nil {
		return err
	}
	start := time.Now()
	rep, st, err := score(cfg, ds)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "rules %s%s\nevents %d, alerts %d, customers %d, instances %d, took %s\n\n", cfg.Fingerprint(), changed(cfg),
		rep.Events, rep.Alerts, st.Customers+st.Quiet, rep.Instances, time.Since(start).Round(time.Millisecond))
	rep.Print(stdout)
	return nil
}

// changed lists the settings that differ from the defaults, for a heading.
func changed(cfg rules.Config) string {
	if c := cfg.Changes(); len(c) > 0 {
		return ": " + strings.Join(c, ", ")
	}
	return " (the defaults)"
}

// score replays the dataset through the rules and matches the alerts to its
// labels.
func score(cfg rules.Config, ds *synth.Dataset) (Report, rules.Stats, error) {
	insts, err := instances(ds.Labels)
	if err != nil {
		return Report{}, rules.Stats{}, err
	}
	events, err := synthsrc.Events(ds)
	if err != nil {
		return Report{}, rules.Stats{}, err
	}
	alerts, st, err := rules.Run(cfg, events)
	if err != nil {
		return Report{}, st, err
	}
	rep := Evaluate(alerts, insts, len(events))
	rep.Instances = len(insts)
	return rep, st, nil
}
