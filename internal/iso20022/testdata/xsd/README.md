Official ISO 20022 XSDs go here (not committed; see .gitignore):
pacs.008.001.08.xsd, pacs.002.001.10.xsd, pacs.004.001.09.xsd, camt.053.001.08.xsd.
Download them from the ISO 20022 message archive at iso20022.org (browser
download; automated requests are refused), then run
`go test -run TestXSDValidation -v ./internal/iso20022/`.
