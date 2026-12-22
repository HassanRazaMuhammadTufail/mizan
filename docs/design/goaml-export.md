# goAML-style STR/SAR export

Status: P5.6 (issue #47). Package `internal/aml/goaml` builds the file; the
persisted workflow (draft, approve, reject, withdraw, export) is in the AML
service and its database (docs/design/aml.md, "STR cases"). The console
comes later.

## Honesty first

- **Not checked against the UAE FIU's schema.** goAML schemas are versioned
  and each FIU changes the base one. A search on 2026-12-22 found no public
  copy of the UAE's. ADGM's Notice 15 of 2019 lists the XSD in a guidance
  pack annexed for reporting firms, with no link. No login or registration
  was tried.
- **Checked against Luxembourg's, and it does not validate.** Luxembourg's
  FIU publishes its schema openly, so the shape was compared with that one
  (next section). Names, order and nesting now follow it. Mandatory data
  that Mizan does not hold is missing, and codes differ by country.
- Nothing has been submitted to, or accepted by, the UAE FIU or any regulator.
  This is a "goAML-style" file, as the README says.
- Before any real use: obtain the UAE FIU's current XSD and its report-type
  rules, validate against them, and expect to add mandatory elements this
  package omits.

## Checked against a public schema

| | |
|---|---|
| Schema | `xsd-goaml-2026-10-19.xsd`, goAML schema version 5.0.2 (application version 5.2), with Luxembourg's own changes |
| Publisher | Cellule de renseignement financier (CRF), Luxembourg: https://crf.public.lu/en/comment/faq/tech/sujets-it.html |
| SHA-256 | `906e834a09882d456275cb63c72bdea02eeb06c43ae778ee58ff2035349397a5` |
| When, with what | 2026-12-22, `xmllint` (libxml2 2.9.13) |
| Files | `internal/aml/goaml/testdata/*.golden.xml` and `internal/aml/store/testdata/str-export.golden.xml`, which is what the service itself writes |
| **Not** checked | The schema's 26 `xs:assert` rules (business rules in XSD 1.1, which `xmllint` cannot read; they were taken out of a local copy to run it); the CRF's rules outside the schema; anything about the UAE |

The schema is not in this repository. The CRF site's terms allow viewing,
downloading and printing for personal, private use, and forbid changing or
redistributing its documents without consent, so do not commit it. No test
repeats this check; it was made once, by hand.

Fixed after the first run, because the schema is clear and no new data was
needed:

- A party's children carry the direction: `from_funds_code`, `from_account`,
  `from_person`, `from_country`, and `to_...`. They had no prefix.
- A side holds an account or a person, not both. The person of an account is
  now inside it, as `signatory/t_person`.

Still wrong against that schema. None is filled with an invented value:

| Finding | In | Why it stays |
|---|---|---|
| `swift` or `institution_code` missing | the service's export, both sides; two accounts in the funnel example | The AML store has no bank code for either side. Ours is known elsewhere in Mizan (`RAIL_BIC`) and could be configured; the other bank's could not |
| `account_name` missing | the service's export, both sides | The AML store holds no names; the console is to resolve them |
| `signatory` (or `related_persons`) missing on our client's account | the service's export | As above |
| `client_number` longer than 30 | the service's export | It is the customer id, a 36-character UUID. Cutting it would make it ambiguous |
| `birthdate` missing on our client's person | the three examples | Not in the input model |
| `role` missing on `signatory` | the three examples | Not in the input model |
| `transmode_code` `O` not in the list | all | Code lists are each FIU's own. The UAE's was not available |
| indicators not in the list | all | As above; ours are our own codes |
| `currency_code_local` must be `EUR` | all | Luxembourg's rule; AED is right for the UAE |

`xmllint` stops at the first problem inside an element, so `account_name`,
`signatory` and `client_number` showed only after a scratch copy was given
the elements before them. Other problems may be hidden the same way.

Two more things a reader should know. `country` is written as `AE` for the
other side too, although the store does not record it. And an STR exported
before this change cannot be exported again after it: the bytes differ, and
the database refuses a second export that differs from the first (MA010).
No real STR exists, so nothing was built for that.

## Other public sources

The first version was written from search result summaries of these and from
memory, not from reading them end to end:

- Danish FIU goAML XML schema documents (v4.x):
  https://anklagemyndigheden.dk/sites/default/files/inline-files/goAML_Schema_v4_2020%20%28002%29.pdf
- Luxembourg CRF, "XML developments for STR and SAR":
  https://crf.public.lu/dam-assets/faq/en-2022-10-31-developpements-xml-pour-str-et-sar-2.pdf
- Uganda FIA goAML XML Schema Documentation (Dec 2023):
  https://fia.go.ug/sites/default/files/downloads/goAML_XML_Schema_Documentation_Uganda_Dec_2023.pdf
- Swiss MROS goAML XML reporting standard (also notes that passing the XSD is
  only the first check; business rules follow).
  https://www.bj.admin.ch/dam/fedpol/de/data/kriminalitaet/geldwaescherei/aml/goaml-standard-xml-reporting.pdf.download.pdf/goaml-standard-xml-reporting.pdf

## Document shape

```
report
  rentity_id, rentity_branch?, submission_code (E), report_code (STR|SAR),
  entity_reference, submission_date, currency_code_local (AED),
  reason, action?
  transaction+
    transactionnumber, internal_ref_number?, transaction_description?,
    date_transaction, transmode_code, amount_local
    t_from_my_client | t_from      (from_funds_code, from_account | from_person, from_country)
    t_to_my_client   | t_to        (to_funds_code, to_account | to_person, to_country)
    comments?
  report_indicators / indicator+
```

At least one side of each transaction must be our client. An account's
person, when given, is its `signatory/t_person`.

### Left out

- The mandatory data listed above that Mizan does not hold.
- Also omitted: `reporting_person` and `location` (optional and not allowed in
  Luxembourg's schema; the UAE's rule is unknown), `fiu_ref_number`, `involved_parties`, `goods_services`,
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

`TestPartyShape` pins the names and nesting taken from the schema above;
`TestStrXMLGolden` (`internal/aml/store`) pins what the service writes. Both
compare with files in this repository, not with a schema.

Golden files for three typologies (structuring, funnel, round-amount ring)
with invented names and fictional-bank IBANs; hostile narrative text; control
characters; determinism; required-field paths; amount edge cases; lifecycle
refusals. Rewrite goldens with `go test ./internal/aml/goaml -update`.
