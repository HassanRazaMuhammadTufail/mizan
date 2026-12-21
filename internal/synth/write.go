package synth

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
)

// File names written by Write.
const (
	FileCustomers    = "customers.jsonl"
	FileAccounts     = "accounts.jsonl"
	FilePayees       = "payees.jsonl"
	FileTransactions = "transactions.jsonl"
	FileLabels       = "labels.jsonl"
	FileManifest     = "manifest.json"
)

// TypologyCount is the per-typology part of the manifest.
type TypologyCount struct {
	Suspicious   bool `json:"suspicious"`
	Instances    int  `json:"instances"`
	Customers    int  `json:"customer_labels"`
	Transactions int  `json:"transaction_labels"`
}

// Manifest describes a generated dataset. It holds no wall-clock time, so it
// is reproducible.
type Manifest struct {
	GeneratorVersion string                   `json:"generator_version"`
	Seed             uint64                   `json:"seed"`
	Parameters       map[string]any           `json:"parameters"`
	Counts           map[string]int           `json:"counts"`
	Typologies       map[string]TypologyCount `json:"typologies"`
	SHA256           map[string]string        `json:"sha256"`
	Notes            []string                 `json:"notes"`
}

// Write encodes the dataset as JSON Lines plus a manifest. create opens each
// named output.
func Write(ds *Dataset, create func(name string) (io.WriteCloser, error)) (*Manifest, error) {
	m := &Manifest{
		GeneratorVersion: GeneratorVersion, Seed: ds.Config.Seed,
		Parameters: map[string]any{
			"customers": ds.Config.Customers, "days": ds.Config.Days,
			"start_date": ds.Config.Start.Format("2006-01-02"), "threshold_minor": ds.Config.ThresholdMinor,
			"prevalence": ds.Config.Prevalence, "currency": "AED", "timezone_of_customers": "UTC+4",
		},
		Counts: map[string]int{
			"customers": len(ds.Customers), "accounts": len(ds.Accounts), "payees": len(ds.Payees),
			"transactions": len(ds.Transactions), "labels": len(ds.Labels), "dropped_for_balance": ds.DroppedForBalance,
		},
		Typologies: map[string]TypologyCount{}, SHA256: map[string]string{},
		Notes: []string{
			"All data is synthetic. Names are syllable-generated, not drawn from real people; IBANs use fictional bank codes 990-999.",
			"Entities with no label are normal. Labels with suspicious=false are hard negatives.",
			"Amounts are AED minor units (fils).",
		},
	}
	seen := map[string]bool{}
	for _, l := range ds.Labels {
		tc := m.Typologies[l.Typology]
		tc.Suspicious = l.Suspicious
		if !seen[l.InstanceID] {
			seen[l.InstanceID] = true
			tc.Instances++
		}
		if l.Entity == "customer" {
			tc.Customers++
		} else {
			tc.Transactions++
		}
		m.Typologies[l.Typology] = tc
	}
	files := []struct {
		name string
		n    int
		at   func(i int) any
	}{
		{FileCustomers, len(ds.Customers), func(i int) any { return ds.Customers[i] }},
		{FileAccounts, len(ds.Accounts), func(i int) any { return ds.Accounts[i] }},
		{FilePayees, len(ds.Payees), func(i int) any { return ds.Payees[i] }},
		{FileTransactions, len(ds.Transactions), func(i int) any { return ds.Transactions[i] }},
		{FileLabels, len(ds.Labels), func(i int) any { return ds.Labels[i] }},
	}
	for _, f := range files {
		sum, err := writeFile(create, f.name, func(w io.Writer) error {
			enc := json.NewEncoder(w)
			for i := 0; i < f.n; i++ {
				if err := enc.Encode(f.at(i)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		m.SHA256[f.name] = sum
	}
	if _, err := writeFile(create, FileManifest, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(m)
	}); err != nil {
		return nil, err
	}
	return m, nil
}

func writeFile(create func(string) (io.WriteCloser, error), name string, fill func(io.Writer) error) (string, error) {
	f, err := create(name)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	bw := bufio.NewWriter(io.MultiWriter(f, h))
	if err := fill(bw); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
