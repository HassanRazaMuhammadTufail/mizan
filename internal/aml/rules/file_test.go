package rules

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, s string) Config {
	t.Helper()
	c, err := LoadConfig(strings.NewReader(s))
	if err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return c
}

// TestSettingsCoverConfig: every field of Config is a setting of the file,
// once, so a field added later cannot be left out of the file, the log line
// or the fingerprint.
func TestSettingsCoverConfig(t *testing.T) {
	var c Config
	want := map[any]string{}
	var walk func(v reflect.Value, path string)
	walk = func(v reflect.Value, path string) {
		for i := range v.NumField() {
			f, p := v.Field(i), path+v.Type().Field(i).Name
			if f.Kind() == reflect.Struct {
				walk(f, p+".")
				continue
			}
			want[f.Addr().Interface()] = p
		}
	}
	walk(reflect.ValueOf(&c).Elem(), "")
	names := map[string]bool{}
	for _, s := range settings(&c) {
		if _, ok := want[s.ptr]; !ok {
			t.Errorf("%s points at no field, or at one another setting has", s.name)
		}
		if names[s.name] {
			t.Errorf("%s is listed twice", s.name)
		}
		names[s.name] = true
		delete(want, s.ptr)
	}
	for _, p := range want {
		t.Errorf("Config.%s has no setting", p)
	}
}

func TestLoadConfigOverridesOnlyWhatItNames(t *testing.T) {
	if got := load(t, `{}`); got != DefaultConfig() {
		t.Errorf("an empty object changed the defaults: %v", got.Changes())
	}
	got := load(t, `{
		"structuring": {"threshold_minor": 2000000, "window": "10d"},
		"rapid_in_out": {"window": "90m", "include_payroll": true},
		"velocity": {"multiple": 7.5},
		"round_amount_ring": {"enabled": false},
		"max_evidence": 20
	}`)
	want := DefaultConfig()
	want.Structuring.Threshold, want.Structuring.Window = 2000000, 10*day
	want.RapidInOut.Window, want.RapidInOut.IncludePayroll = 90*time.Minute, true
	want.Velocity.Multiple, want.Ring.Enabled, want.MaxEvidence = 7.5, false, 20
	if got != want {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

// TestLoadConfigRefuses: anything the file gets wrong is an error that names
// the field; nothing falls back to the default.
func TestLoadConfigRefuses(t *testing.T) {
	for _, tc := range []struct{ name, file, want string }{
		{"empty file", ``, "empty"},
		{"not JSON", `structuring: 5`, "JSON"},
		{"not an object", `[]`, "object"},
		{"cut short", `{"structuring": {"min_count": 4}`, "JSON"},
		{"trailing data", `{"max_evidence": 20} {"max_evidence": 30}`, "after"},
		{"trailing word", `{} x`, "after"},
		{"unknown section", `{"smurfing": {}}`, "smurfing"},
		{"unknown field", `{"structuring": {"treshold_minor": 1}}`, "structuring.treshold_minor"},
		{"wrong case", `{"structuring": {"Min_Count": 4}}`, "structuring.Min_Count"},
		{"field at the wrong level", `{"min_count": 4}`, "min_count"},
		{"repeated field", `{"structuring": {"min_count": 4, "min_count": 6}}`, "structuring.min_count"},
		{"repeated section", `{"structuring": {}, "structuring": {}}`, "structuring"},
		{"null field", `{"structuring": {"min_count": null}}`, "structuring.min_count"},
		{"null section", `{"structuring": null}`, "structuring"},
		{"section is a number", `{"structuring": 5}`, "structuring"},
		{"object for a field", `{"structuring": {"min_count": {"a": 1}}}`, "structuring.min_count"},
		{"duration without a unit", `{"structuring": {"window": 7}}`, "structuring.window"},
		{"duration as a bare string", `{"structuring": {"window": "7"}}`, "structuring.window"},
		{"unknown duration unit", `{"structuring": {"window": "1w"}}`, "structuring.window"},
		{"mixed days", `{"structuring": {"window": "1d12h"}}`, "structuring.window"},
		{"days overflow", `{"dormant_reactivation": {"quiet": "999999999d"}}`, "dormant_reactivation.quiet"},
		{"amount with a currency", `{"structuring": {"threshold_minor": "AED 10000"}}`, "structuring.threshold_minor"},
		{"amount with decimals", `{"structuring": {"threshold_minor": 10000.50}}`, "structuring.threshold_minor"},
		{"count as a string", `{"velocity": {"floor": "30"}}`, "velocity.floor"},
		{"switch as a string", `{"velocity": {"enabled": "yes"}}`, "velocity.enabled"},
		{"negative amount", `{"rapid_in_out": {"min_inbound_minor": -1}}`, "rapid_in_out.min_inbound_minor"},
		{"amount too large", `{"structuring": {"threshold_minor": 9000000000000000000}}`, "structuring.threshold_minor"},
		{"percent of 100", `{"structuring": {"lower_percent": 100}}`, "structuring.lower_percent"},
		{"floor above the event cap", `{"velocity": {"floor": 5000}}`, "velocity.floor"},
		{"count above the event cap", `{"structuring": {"min_count": 5000}}`, "structuring.min_count"},
		{"retention below a window", `{"structuring": {"window": "40d"}}`, "structuring.window"},
		{"retention below the baseline", `{"velocity": {"baseline_days": 200000}}`, "velocity.baseline_days"},
		{"evidence above the schema's limit", `{"max_evidence": 20000}`, "max_evidence"},
	} {
		c, err := LoadConfig(strings.NewReader(tc.file))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", tc.name, err, tc.want)
		}
		if c != (Config{}) {
			t.Errorf("%s: a config came back with the error", tc.name)
		}
	}
}

func TestChangesAndFingerprint(t *testing.T) {
	d := DefaultConfig()
	if len(d.Changes()) != 0 {
		t.Errorf("the defaults differ from themselves: %v", d.Changes())
	}
	// Written as days or hours, the same value is the same config.
	a := load(t, `{"structuring": {"min_count": 4, "window": "10d"}}`)
	b := load(t, `{"structuring": {"window": "240h", "min_count": 4}}`)
	if a.Fingerprint() != b.Fingerprint() {
		t.Error("the same settings have two fingerprints")
	}
	if a.Fingerprint() == d.Fingerprint() || len(d.Fingerprint()) != 12 {
		t.Errorf("fingerprints %q and %q", a.Fingerprint(), d.Fingerprint())
	}
	if got := strings.Join(a.Changes(), "; "); got != "structuring.min_count=4 (default 5); structuring.window=10d (default 7d)" {
		t.Errorf("changes: %s", got)
	}
	// Naming a default changes nothing.
	if c := load(t, `{"structuring": {"min_count": 5}}`); c.Fingerprint() != d.Fingerprint() || len(c.Changes()) != 0 {
		t.Errorf("a named default counts as a change: %v", c.Changes())
	}
	// Every setting is part of the fingerprint.
	for i, s := range settings(&d) {
		c := DefaultConfig()
		switch p := settings(&c)[i].ptr.(type) {
		case *bool:
			*p = !*p
		case *int:
			*p++
		case *int64:
			*p++
		case *float64:
			*p++
		case *time.Duration:
			*p++
		}
		if c.Fingerprint() == d.Fingerprint() || len(c.Changes()) != 1 {
			t.Errorf("a change of %s does not show", s.name)
		}
	}
}

// TestLongRapidWindowStaysOneAlert: with a rapid_in_out window longer than
// the default two-day gap between rounds, hits whose windows overlap still
// extend one alert.
func TestLongRapidWindowStaysOneAlert(t *testing.T) {
	cfg := load(t, `{"rapid_in_out": {"window": "10d", "out_percent": 50, "new_payee_age": "20d"}}`)
	payee := t0.Add(-time.Hour)
	out := func(id string, at time.Duration, amt int64) Event {
		return Event{ID: id, CustomerID: "c1", TS: t0.Add(at), Direction: Out, AmountMinor: amt, Channel: ChannelTransfer,
			PayeeID: "p1", PayeeCreatedAt: payee}
	}
	a := run(t, cfg, []Event{
		{ID: "in1", CustomerID: "c1", TS: t0, Direction: In, AmountMinor: 20000 * aed, Channel: ChannelTransfer},
		out("o1", time.Hour, 12000*aed), out("o2", 5*day, 4000*aed),
	})
	if len(a) != 1 || a[0].Version != 2 {
		t.Fatalf("want one alert extended once, got %+v", a)
	}
}

// TestDocListsEverySetting: the table in docs/design/aml.md has every
// setting with its default.
func TestDocListsEverySetting(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/design/aml.md")
	if err != nil {
		t.Fatal(err)
	}
	c := DefaultConfig()
	for _, s := range settings(&c) {
		if row := "| `" + s.name + "` | " + format(s.ptr) + " |"; !strings.Contains(string(doc), row) {
			t.Errorf("docs/design/aml.md lacks the row %s", row)
		}
	}
}
