# goAML-style STR/SAR export

Status: P5.6 (issue #47). Package `internal/aml/goaml` builds the file; the
persisted workflow (draft, approve, reject, withdraw, export) is in the AML
service and its database (docs/design/aml.md, "STR cases"). The console
comes later.

## Honesty first

- The goAML XSD is **not vendored** and the output is **not validated against
  the UAE FIU's schema**. goAML schemas are versioned and each FIU publishes
  its own; the UAE one was not obtained.
- Nothing has been submitted to, or accepted by, the UAE FIU or any regulator.
  This is a "goAML-style" file, as the README says.
- Element names and order were taken from public FIU documentation of the
  goAML XML shape (below) and from the author's recall of the schema. Where a
  name could not be confirmed it is a best guess. The party elements in
  particular (see "Deviations") are simplified.
- Before any real use: obtain the FIU's current XSD and its report-type rules,
  then run `xmllint --noout --schema <xsd> testdata/*.golden.xml`, and expect
  to change element names and add mandatory elements this package omits.

## Public sources used for the shape

- Danish FIU goAML XML schema documents (v4.x): `report_code`,
  `submission_code`, `entity_reference` definitions, one reporting entity per
  report, several transactions per report.
  https://anklagemyndigheden.dk/sites/default/files/inline-files/goAML_Schema_v4_2020%20%28002%29.pdf
- Luxembourg CRF, "XML developments for STR and SAR" and its XML examples:
  general report information (`rentity_id`, `entity_reference`), transaction
  wrapping. https://crf.public.lu/dam-assets/faq/en-2022-10-31-developpements-xml-pour-str-et-sar-2.pdf
- Uganda FIA goAML XML Schema Documentation (Dec 2023), for node-level
  definitions. https://fia.go.ug/sites/default/files/downloads/goAML_XML_Schema_Documentation_Uganda_Dec_2023.pdf
- Swiss MROS goAML XML reporting standard (also notes that passing the XSD is
  only the first check; business rules follow).
  https://www.bj.admin.ch/dam/fedpol/de/data/kriminalitaet/geldwaescherei/aml/goaml-standard-xml-reporting.pdf.download.pdf/goaml-standard-xml-reporting.pdf

These were found through search result summaries; the PDFs were not read
end to end, so field-level detail is partly from memory.

## Document shape

```
report
  rentity_id, rentity_branch?, submission_code (E), report_code (STR|SAR),
  entity_reference, submission_date, currency_code_local (AED),
  reason, action?
  transaction+
    transactionnumber, internal_ref_number?, transaction_description?,
    date_transaction, transmode_code, amount_local
    t_from_my_client | t_from      (funds_code, account?, person?, country)
    t_to_my_client   | t_to
    comments?
  report_indicators / indicator+
```

At least one side of each transaction must be our client.

### Deviations from goAML as documented publicly

- Party children are named `funds_code`, `account`, `person`, `country`. In
  goAML they carry the direction as a prefix (`from_funds_code`,
  `from_account`, `from_person`, `from_country`) and the account and person
  have many more fields. Simplified here; to be corrected against the XSD.
- Omitted: `reporter_person`/`location` and the other mandatory reporting
  blocks, `fiu_ref_number`, `involved_parties`, `goods_services`,
  foreign-currency blocks, addresses, phones, identification documents.
- `report_indicators` values are our own codes (`STRUCTURING`,
  `RAPID_IN_OUT`, ...), not the FIU's indicator lookup.
- Codes for `funds_code` and `transmode_code` are free text (max 10); the FIU
  lookup tables were not available.

## Rules

- Deterministic: struct field order fixes element order, two-space indent, no
  clock reads. `submission_date` is passed in at export.
- Dates: `xs:dateTime` without zone suffix, Asia/Dubai wall clock (UTC+4).
- Amounts: int64 fils, positive, at most 18 digits, formatted with integer
  arithmetic to two decimals (`1` -> `0.01`). AED only; each transaction
  carries `amount_local`.
- Text: the standard library encoder escapes `& < > " '` and `]]>`, so a
  narrative cannot open elements or close a CDATA section. Control characters
  (except newline and tab), invalid UTF-8 and XML non-characters are refused,
  not stripped. Length limits apply.
- Privacy: IBANs are parsed and only the masked form (`AE07****3456`) is
  written; the `account` element carries `****` plus the last four digits.
  The person block carries first and last name, optional nationality and
  occupation only. Errors name the field path, never the value.
- An account may be given by reference (`Account.Ref`) instead of an IBAN,
  for a party not resolved yet: the reference is written as `account` and
  there is no `iban` element. The AML service exports this way, because
  its store holds no IBANs; the console is to resolve parties before
  filing. Exactly one of IBAN and reference is allowed.

## Workflow (in memory, and persisted)

`NewDraft(alert, evidence, drafter)` -> `Approve(by, at)` -> `Export(submitted)`.
The drafter (the read-only agent or an analyst) cannot approve; an empty
approver is refused; a second approval is refused; `Export` fails unless the
state is approved. The draft is validated at creation so bad evidence fails
early. `Draft` is the in-memory form. The AML service persists the same
lifecycle in `aml.strs`, enforced by triggers, with rejected and withdrawn
states, a compliance officer register, the audit trail and console-only
access (docs/design/aml.md). It builds the report with `Build` directly,
using the approval time as `submission_date`, so repeat exports are
identical. This package exposes no network surface.

## Tests

Golden files for three typologies (structuring, funnel, round-amount ring)
with invented names and fictional-bank IBANs; hostile narrative text; control
characters; determinism; required-field paths; amount edge cases; lifecycle
refusals. Rewrite goldens with `go test ./internal/aml/goaml -update`.
