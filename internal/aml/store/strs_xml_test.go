package store_test

import (
	"bytes"
	"flag"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/goaml"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store/sqlcgen"
)

var update = flag.Bool("update", false, "rewrite golden files")

// TestStrXMLGolden pins what the service exports: parties by reference, no
// names or IBANs. The goaml package's own golden files are richer than
// anything the service can write, so this is the file that was checked
// against a public goAML schema (docs/design/goaml-export.md).
func TestStrXMLGolden(t *testing.T) {
	customer := uuid.MustParse("5b1f0c9e-3c4d-4e8a-9a53-0f2d7c1b6a01").String()
	row := func(payment string, dir store.Direction, at time.Time, counterparty string) sqlcgen.StrMovementsRow {
		return sqlcgen.StrMovementsRow{ID: payment + ":" + string(dir), PaymentID: payment, CustomerID: customer,
			AccountRef: "7d3e2a10-8f4b-4c57-b1de-52a9c0e4f702", Direction: dir, AmountMinor: 950000, Currency: "AED",
			OccurredAt: at, CounterpartyRef: pgtype.Text{String: counterparty, Valid: counterparty != ""}}
	}
	ms := []sqlcgen.StrMovementsRow{
		row("0a6c1f52-1b7e-4b0c-8d1f-6f3f0a9b2c03", store.In, t0, "ext-9f2c"),
		row("1c8e4d73-2d9f-4c1e-9e20-7a4b1bac3d04", store.Out, t0.Add(time.Hour), ""),
	}
	c := store.Str{ID: uuid.MustParse("c2b7a9d4-6e35-4f18-a0c9-1d5e8f7a3b05"), Typology: "STRUCTURING",
		AlertReason: "Rule text.", Narrative: "Analyst narrative.", EvidenceIds: []string{ms[0].ID, ms[1].ID},
		ApprovedAt: pgtype.Timestamptz{Time: t0.Add(24 * time.Hour), Valid: true}}
	got, err := store.StrXML(goaml.Entity{RentityID: 1001}, c, ms)
	if err != nil {
		t.Fatal(err)
	}
	const file = "testdata/str-export.golden.xml"
	if *update {
		if err := os.WriteFile(file, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("output differs from %s (run with -update to rewrite)\n%s", file, got)
	}
}
