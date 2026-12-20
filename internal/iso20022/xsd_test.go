package iso20022

import "testing"

// TestXSDValidation documents that the golden files are not validated against
// the official ISO 20022 schemas. iso20022.org answered automated downloads
// with HTTP 403 and the XSD licence has not been reviewed, so nothing is
// fetched or committed. To validate by hand, download the schemas for
// pacs.008.001.08, pacs.002.001.10, pacs.004.001.09 and camt.053.001.08 from
// the ISO 20022 message definitions page into a temp directory and run, for
// each file in testdata:
//
//	xmllint --noout --schema <message>.xsd testdata/<message>.golden.xml
func TestXSDValidation(t *testing.T) {
	t.Skip("official XSDs not available: golden files are NOT XSD-validated (see package doc)")
}
