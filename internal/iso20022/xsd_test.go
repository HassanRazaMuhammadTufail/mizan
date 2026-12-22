package iso20022

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

// xsdCases maps each golden file to the official schema it must satisfy.
var xsdCases = []struct{ golden, xsd string }{
	{"pacs008.golden.xml", "pacs.008.001.08.xsd"},
	{"pacs002.golden.xml", "pacs.002.001.10.xsd"},
	{"pacs004.golden.xml", "pacs.004.001.09.xsd"},
	{"camt053.golden.xml", "camt.053.001.08.xsd"},
	{"camt053.participant.golden.xml", "camt.053.001.08.xsd"},
}

// xsdSums are the SHA-256 sums of the vendored schemas, as downloaded. The
// licence does not allow a modified schema under the same name, and a test
// against an edited one would prove nothing.
var xsdSums = map[string]string{
	"pacs.008.001.08.xsd": "cf048155f70cacd03f1f1dfadf66cba8752be93c249c267351782fd6adb023f7",
	"pacs.002.001.10.xsd": "d14da6304db5178b1afc7d8ed6cc6073e6e1a143fc79d9ba66d3246d4a654e90",
	"pacs.004.001.09.xsd": "e2b13023bed19429bd8347ed9e13d31e6dec33fa4a8ef07dd03138d5442826b9",
	"camt.053.001.08.xsd": "338e9cb0c9989b5181802a7b773eece070d6815fc9d6483ac0579117bc24ccba",
}

func TestXSDsAreUnmodified(t *testing.T) {
	for name, want := range xsdSums {
		b, err := os.ReadFile(filepath.Join("testdata", "xsd", name)) // #nosec G304 -- test path
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(b)); got != want {
			t.Errorf("%s has SHA-256 %s, want %s", name, got, want)
		}
	}
}

// findXmllint returns xmllint's path. Without it the test is skipped on a
// developer's machine and fails in CI, where a skip would look like a pass.
func findXmllint(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("xmllint")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("xmllint is not installed: CI must validate the golden files (apt package libxml2-utils)")
		}
		t.Skip("xmllint not installed: golden files NOT XSD-validated")
	}
	return path
}

// validate runs xmllint on file against the schema, with no network access.
func validate(t *testing.T, xmllint, xsd, file string) (string, error) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), xmllint, "--nonet", "--noout", "--schema",
		filepath.Join("testdata", "xsd", xsd), file).CombinedOutput() // #nosec G204 -- test inputs
	return string(out), err
}

// TestXSDValidation validates every golden file with xmllint against the
// official ISO 20022 schemas in testdata/xsd.
func TestXSDValidation(t *testing.T) {
	xmllint := findXmllint(t)
	for _, c := range xsdCases {
		t.Run(c.golden, func(t *testing.T) {
			if out, err := validate(t, xmllint, c.xsd, filepath.Join("testdata", c.golden)); err != nil {
				t.Fatalf("xmllint: %v\n%s", err, out)
			}
		})
	}
}

// TestXSDValidationCatches is the control: the same check must refuse a
// message with a required element missing (each has one <MsgId>).
func TestXSDValidationCatches(t *testing.T) {
	xmllint := findXmllint(t)
	msgID := regexp.MustCompile(`\s*<MsgId>[^<]*</MsgId>`)
	for _, c := range xsdCases {
		t.Run(c.golden, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", c.golden)) // #nosec G304 -- test path
			if err != nil {
				t.Fatal(err)
			}
			if n := len(msgID.FindAll(b, -1)); n != 1 {
				t.Fatalf("%d <MsgId> elements, want 1", n)
			}
			broken := filepath.Join(t.TempDir(), c.golden)
			if err := os.WriteFile(broken, msgID.ReplaceAll(b, nil), 0o600); err != nil { // #nosec G703 -- the test's own temporary directory
				t.Fatal(err)
			}
			out, err := validate(t, xmllint, c.xsd, broken)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 3 { // 3: validation error
				t.Fatalf("xmllint accepted a message without MsgId, or failed otherwise: %v\n%s", err, out)
			}
		})
	}
}
