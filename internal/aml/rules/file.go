package rules

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// setting is one threshold as the settings file, the start-up log and the
// fingerprint name it. ptr points into a Config.
type setting struct {
	name string
	ptr  any // *bool, *int, *int64, *float64 or *time.Duration
}

// settings lists every field of c. A name is "section.field", or "field" for
// the limits that belong to no rule; sections are the rule ids. A new Config
// field must be added here (TestSettingsCoverConfig).
func settings(c *Config) []setting {
	s, r, v, g, d := &c.Structuring, &c.RapidInOut, &c.Velocity, &c.Ring, &c.Dormant
	return []setting{
		{RuleStructuring + ".enabled", &s.Enabled},
		{RuleStructuring + ".threshold_minor", &s.Threshold},
		{RuleStructuring + ".lower_percent", &s.LowerPercent},
		{RuleStructuring + ".min_count", &s.MinCount},
		{RuleStructuring + ".window", &s.Window},
		{RuleRapidInOut + ".enabled", &r.Enabled},
		{RuleRapidInOut + ".min_inbound_minor", &r.MinInbound},
		{RuleRapidInOut + ".window", &r.Window},
		{RuleRapidInOut + ".out_percent", &r.OutPercent},
		{RuleRapidInOut + ".new_payee_age", &r.NewPayeeAge},
		{RuleRapidInOut + ".include_payroll", &r.IncludePayroll},
		{RuleVelocity + ".enabled", &v.Enabled},
		{RuleVelocity + ".window", &v.Window},
		{RuleVelocity + ".floor", &v.Floor},
		{RuleVelocity + ".multiple", &v.Multiple},
		{RuleVelocity + ".baseline_days", &v.BaselineDays},
		{RuleVelocity + ".min_history_days", &v.MinHistoryDays},
		{RuleVelocity + ".min_baseline", &v.MinBaseline},
		{RuleRing + ".enabled", &g.Enabled},
		{RuleRing + ".min_amount_minor", &g.MinAmount},
		{RuleRing + ".round_unit_minor", &g.RoundUnit},
		{RuleRing + ".min_cycle", &g.MinCycle},
		{RuleRing + ".max_cycle", &g.MaxCycle},
		{RuleRing + ".window", &g.Window},
		{RuleRing + ".max_edges", &g.MaxEdges},
		{RuleDormant + ".enabled", &d.Enabled},
		{RuleDormant + ".quiet", &d.Quiet},
		{RuleDormant + ".window", &d.Window},
		{RuleDormant + ".min_inbound_minor", &d.MinInbound},
		{RuleDormant + ".out_percent", &d.OutPercent},
		{"max_evidence", &c.MaxEvidence},
		{"max_window_events", &c.MaxWindowEvents},
		{"retention", &c.Retention},
		{"sweep_every", &c.SweepEvery},
	}
}

// LoadConfig reads a settings file: a JSON object that overrides the values
// it names and leaves the rest of DefaultConfig as it is.
//
//	{"structuring": {"min_count": 4, "window": "10d"}, "max_evidence": 20}
//
// Amounts (_minor) are whole fils. Durations are strings with a unit: whole
// days ("7d"), or Go's form ("90m", "4h"). An unknown, repeated or null
// name, a value of the wrong type, anything after the object, and a result
// Config.Validate refuses are errors that name the field; the defaults never
// stand in for a value the file got wrong. Names match exactly.
func LoadConfig(r io.Reader) (Config, error) {
	c := DefaultConfig()
	p := fileParser{dec: json.NewDecoder(r), fields: map[string]any{}, sections: map[string]bool{}, seen: map[string]bool{}}
	p.dec.UseNumber()
	for _, s := range settings(&c) {
		p.fields[s.name] = s.ptr
		if sec, _, ok := strings.Cut(s.name, "."); ok {
			p.sections[sec] = true
		}
	}
	if err := p.file(); err != nil {
		return Config{}, fmt.Errorf("rules: settings: %w", err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, fmt.Errorf("rules: settings: %w", err)
	}
	return c, nil
}

// fileParser walks the file's tokens. encoding/json's own decoding into a
// struct would match names in any letter case, take the last of a repeated
// name and skip a null, each of which could leave a value the author did not
// mean.
type fileParser struct {
	dec      *json.Decoder
	fields   map[string]any
	sections map[string]bool
	seen     map[string]bool
}

func (p *fileParser) file() error {
	t, err := p.dec.Token()
	if errors.Is(err, io.EOF) {
		return errors.New("the file is empty; {} means the defaults")
	}
	if err != nil {
		return fmt.Errorf("not valid JSON: %w", err)
	}
	if t != json.Delim('{') {
		return errors.New("want a JSON object")
	}
	if err := p.object(""); err != nil {
		return err
	}
	if _, err := p.dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the object")
	}
	return nil
}

// object reads the members of an object whose opening brace was read.
func (p *fileParser) object(prefix string) error {
	for {
		t, err := p.dec.Token()
		if err != nil {
			return p.syntax(err)
		}
		key, ok := t.(string)
		if !ok { // the closing brace
			return nil
		}
		name := prefix + key
		section := prefix == "" && p.sections[key]
		ptr, known := p.fields[name]
		if !section && !known {
			return fmt.Errorf("%s: unknown name", name)
		}
		if p.seen[name] {
			return fmt.Errorf("%s: given twice", name)
		}
		p.seen[name] = true
		v, err := p.dec.Token()
		if err != nil {
			return p.syntax(err)
		}
		if section {
			if v != json.Delim('{') {
				return fmt.Errorf("%s: want an object", name)
			}
			if err := p.object(name + "."); err != nil {
				return err
			}
			continue
		}
		if err := set(ptr, v); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
}

func (p *fileParser) syntax(err error) error {
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("not valid JSON: %w", err)
}

// set stores one JSON value in the field ptr points to.
func set(ptr any, v json.Token) error {
	num, isNum := v.(json.Number)
	switch p := ptr.(type) {
	case *bool:
		b, ok := v.(bool)
		if !ok {
			return errors.New("want true or false")
		}
		*p = b
	case *int:
		n, err := strconv.Atoi(num.String())
		if !isNum || err != nil {
			return errors.New("want a whole number")
		}
		*p = n
	case *int64:
		n, err := strconv.ParseInt(num.String(), 10, 64)
		if !isNum || err != nil {
			return errors.New("want a whole number of fils (AED 1 is 100)")
		}
		*p = n
	case *float64:
		f, err := num.Float64()
		if !isNum || err != nil {
			return errors.New("want a number")
		}
		*p = f
	case *time.Duration:
		s, _ := v.(string)
		d, ok := parseDuration(s)
		if !ok {
			return errors.New(`want a duration in quotes with a unit, such as "7d", "4h" or "90m"`)
		}
		*p = d
	default:
		return fmt.Errorf("no way to read a %T", ptr)
	}
	return nil
}

func parseDuration(s string) (time.Duration, bool) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.ParseInt(n, 10, 64)
		if err != nil || days < 0 || days > math.MaxInt64/int64(day) {
			return 0, false
		}
		return time.Duration(days) * day, true
	}
	if s == "0" { // time.ParseDuration takes a bare zero
		return 0, false
	}
	d, err := time.ParseDuration(s)
	return d, err == nil
}

// format writes a value one way only, so equal settings read the same
// however the file spelled them.
func format(ptr any) string {
	switch p := ptr.(type) {
	case *time.Duration:
		if *p != 0 && *p%day == 0 {
			return strconv.FormatInt(int64(*p/day), 10) + "d"
		}
		return p.String()
	case *bool:
		return strconv.FormatBool(*p)
	case *int:
		return strconv.Itoa(*p)
	case *int64:
		return strconv.FormatInt(*p, 10)
	case *float64:
		return strconv.FormatFloat(*p, 'g', -1, 64)
	}
	return fmt.Sprintf("%T", ptr)
}

// Changes lists the settings that differ from DefaultConfig, as
// "structuring.min_count=4 (default 5)".
func (c Config) Changes() []string {
	def := DefaultConfig()
	ds := settings(&def)
	var out []string
	for i, s := range settings(&c) {
		if v, d := format(s.ptr), format(ds[i].ptr); v != d {
			out = append(out, s.name+"="+v+" (default "+d+")")
		}
	}
	return out
}

// Fingerprint identifies the settings: the first 12 hex digits of the
// SHA-256 of every setting's name and value. It covers the thresholds only,
// not the rules' code, so two builds can share one and still differ.
func (c Config) Fingerprint() string {
	h := sha256.New()
	for _, s := range settings(&c) {
		_, _ = fmt.Fprintf(h, "%s=%s\n", s.name, format(s.ptr))
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}
