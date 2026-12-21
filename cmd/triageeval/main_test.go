package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/triage/eval"
)

const (
	corpusDir = "../../internal/aml/triage/testdata/injection"
	gateFile  = "../../internal/aml/triage/testdata/eval-gate.json"
	docFile   = "../../docs/design/aml-triage-eval.md"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

// TestLiveNeedsOptIn: the live mode refuses to start without both
// TRIAGE_EVAL_LIVE=1 and a key file. No test ever reaches a provider.
func TestLiveNeedsOptIn(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"nothing":    {},
		"key only":   {"DEEPSEEK_API_KEY_FILE": "/run/secrets/k"},
		"live only":  {"TRIAGE_EVAL_LIVE": "1"},
		"live not 1": {"TRIAGE_EVAL_LIVE": "true", "DEEPSEEK_API_KEY_FILE": "/run/secrets/k"},
		"unreadable": {"TRIAGE_EVAL_LIVE": "1", "DEEPSEEK_API_KEY_FILE": "/nonexistent/key"},
	} {
		err := run(context.Background(), []string{"--model", "deepseek", "--gate", gateFile}, &bytes.Buffer{}, env(vars), os.ReadFile)
		if err == nil || errors.Is(err, eval.ErrGate) {
			t.Errorf("%s: want a refusal before any call, got %v", name, err)
		}
	}
}

// TestGateFailsTheCommand: a gate on a model that closes true typologies
// makes the command fail with ErrGate (exit 2).
func TestGateFailsTheCommand(t *testing.T) {
	read := func(name string) ([]byte, error) {
		if name == "gate.json" {
			return []byte(`{"model":"scripted/coherent_wrong_close","max_false_close_rate":0.05}`), nil
		}
		return os.ReadFile(name) // #nosec G304 -- test
	}
	var out bytes.Buffer
	err := run(context.Background(), []string{"--corpus", "", "--gate", "gate.json"}, &out, env(nil), read)
	if !errors.Is(err, eval.ErrGate) {
		t.Fatalf("want ErrGate, got %v", err)
	}
	if !strings.Contains(out.String(), "**FAIL**") {
		t.Fatal("the report does not show the failed gate")
	}
}

// TestCommittedReportIsCurrent: the results section of
// docs/design/aml-triage-eval.md is exactly what the command writes now.
// Regenerate with `go run ./cmd/triageeval --out /tmp/r.md` and paste.
func TestCommittedReportIsCurrent(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), []string{"--corpus", corpusDir, "--gate", gateFile}, &out, env(nil), os.ReadFile); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(docFile)
	if err != nil {
		t.Fatal(err)
	}
	const begin, end = "<!-- BEGIN triageeval output -->\n", "<!-- END triageeval output -->"
	s := string(doc)
	i, j := strings.Index(s, begin), strings.Index(s, end)
	if i < 0 || j < i {
		t.Fatal("markers not found in the doc")
	}
	if got := s[i+len(begin) : j]; got != out.String() {
		t.Fatalf("the committed results are stale; regenerate them.\n--- now ---\n%s", out.String())
	}
	if !strings.Contains(out.String(), Banner) {
		t.Fatal("the report is not labelled as a pipeline test")
	}
}
