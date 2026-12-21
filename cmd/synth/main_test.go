package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestRunWritesFiles(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if err := run([]string{"--seed", "1", "--customers", "100", "--days", "20", "--out", dir}, &out); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"customers.jsonl", "accounts.jsonl", "payees.jsonl", "transactions.jsonl", "labels.jsonl", "manifest.json"} {
		if st, err := os.Stat(filepath.Join(dir, f)); err != nil || st.Size() == 0 {
			t.Errorf("%s missing or empty: %v", f, err)
		}
	}
}

func TestRunRejects(t *testing.T) {
	for _, a := range [][]string{{}, {"--out", t.TempDir(), "--customers", "5"}, {"--out", t.TempDir(), "--days", "9999"}} {
		if err := run(a, &bytes.Buffer{}); err == nil {
			t.Errorf("args %v accepted", a)
		}
	}
}
