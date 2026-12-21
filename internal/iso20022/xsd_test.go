package iso20022

import (
	"os"
	"os/exec"
	"path/filepath"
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

// TestXSDValidation validates every golden file with xmllint against the
// official ISO 20022 XSDs. The schemas are NOT committed (redistribution
// terms not confirmed). Place them in testdata/xsd (gitignored, see
// testdata/xsd/README.md) or set MIZAN_XSD_DIR. When a schema or xmllint is
// missing the subtest is skipped with a message, so skipped does not mean
// valid.
func TestXSDValidation(t *testing.T) {
	dir := os.Getenv("MIZAN_XSD_DIR")
	if dir == "" {
		dir = filepath.Join("testdata", "xsd")
	}
	xmllint, err := exec.LookPath("xmllint")
	for _, c := range xsdCases {
		t.Run(c.golden, func(t *testing.T) {
			xsd := filepath.Join(dir, c.xsd)
			if _, statErr := os.Stat(xsd); statErr != nil { // #nosec G703 -- test path
				t.Skipf("official XSD %s not present in %s: golden file NOT XSD-validated", c.xsd, dir)
			}
			if err != nil {
				t.Skip("xmllint not installed: golden file NOT XSD-validated")
			}
			out, runErr := exec.CommandContext(t.Context(), xmllint, "--noout", "--schema", xsd, filepath.Join("testdata", c.golden)).CombinedOutput() // #nosec G204 G702 -- test inputs
			if runErr != nil {
				t.Fatalf("xmllint: %v\n%s", runErr, out)
			}
		})
	}
}
