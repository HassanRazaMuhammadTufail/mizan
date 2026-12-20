// Command statements produces a customer's monthly account statement from
// the ledger, and checks one it produced earlier. It is a batch job, not a
// server: run it after the month's last business day has been closed.
//
//	statements generate -account <ledger account id> -month 2026-02 \
//	    [-iban "AE07 ..."] [-holder "Name"] [-format both|json|text] [-out DIR]
//	statements verify FILE.json
//
// generate reads the ledger over gRPC with mutual TLS (GetAccount and
// ListEntries only) and refuses to write anything unless the statement ties
// out to the ledger's own balance. With -out it writes
// <month>-<account id>.json and .txt; without it, one format goes to stdout.
// verify checks a JSON statement's arithmetic and content hash offline.
//
// Configuration (environment):
//
//	LEDGER_ADDR          the ledger's gRPC address, host:port (required)
//	LEDGER_SERVER_NAME   the name the ledger's certificate must carry, default "ledger"
//	TLS_CERT_FILE, TLS_KEY_FILE, TLS_CA_FILE
//	                     this job's certificate; its name is the service the ledger
//	                     sees (see docs/design/statements.md for which one)
//	GRPC_INSECURE_FOR_TESTS  "true" dials plaintext; tests only, default false
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/statements"
)

type ledgerConfig struct {
	Addr       string
	ServerName string
	Insecure   bool
	TLS        mtls.Files
}

func loadConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (ledgerConfig, error) {
	l := config.NewLoader(lookup, readFile)
	c := ledgerConfig{Addr: l.Required("LEDGER_ADDR"), ServerName: l.Optional("LEDGER_SERVER_NAME", "ledger")}
	var errs []error
	insecure, err := strconv.ParseBool(l.Optional("GRPC_INSECURE_FOR_TESTS", "false"))
	if err != nil {
		errs = append(errs, errors.New("GRPC_INSECURE_FOR_TESTS (want true or false)"))
	}
	c.Insecure = insecure
	if !c.Insecure {
		c.TLS = mtls.LoadFiles(l)
	}
	if err := l.Err(); err != nil {
		errs = append(errs, err)
	}
	return c, errors.Join(errs...)
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.LookupEnv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "statements:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, lookup func(string) (string, bool), stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: statements generate|verify ... (see the package comment)")
	}
	switch args[0] {
	case "generate":
		return generate(ctx, args[1:], lookup, stdout)
	case "verify":
		return verify(args[1:], stdout)
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func verify(args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: statements verify FILE.json")
	}
	b, err := os.ReadFile(args[0]) //nolint:gosec // the operator names the file
	if err != nil {
		return err
	}
	s, err := statements.Decode(b)
	if err != nil {
		return err
	}
	if err := statements.Verify(s); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "ok: %s %s, %d entries, closing %s %s, %s\n", s.Account.ID, s.Period.Month, len(s.Entries),
		statements.FormatMinor(s.ClosingBalanceMinor, s.Account.Exponent), s.Account.Currency, s.ContentHash)
	return err
}

func generate(ctx context.Context, args []string, lookup func(string) (string, bool), stdout io.Writer) error {
	fs := flag.NewFlagSet("generate", flag.ContinueOnError)
	var r statements.Request
	var format, out string
	fs.StringVar(&r.AccountID, "account", "", "ledger account id (uuid)")
	fs.StringVar(&r.Month, "month", "", "month, YYYY-MM (Asia/Dubai business dates)")
	fs.StringVar(&r.IBAN, "iban", "", "the account's IBAN; only the masked form is printed")
	fs.StringVar(&r.Holder, "holder", "", "name to print on the statement")
	fs.StringVar(&format, "format", "both", "json, text or both")
	fs.StringVar(&out, "out", "", "directory for the files; without it one format goes to stdout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if format != "json" && format != "text" && format != "both" {
		return fmt.Errorf("-format %q: want json, text or both", format)
	}
	if out == "" && format == "both" {
		return errors.New("-format both needs -out")
	}
	cfg, err := loadConfig(lookup, os.ReadFile)
	if err != nil {
		return err
	}
	var creds credentials.TransportCredentials
	if !cfg.Insecure {
		tc, err := mtls.ClientConfig(cfg.TLS, cfg.ServerName)
		if err != nil {
			return err
		}
		creds = credentials.NewTLS(tc)
	}
	client, conn, err := statements.Dial(cfg.Addr, creds)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	st, err := (&statements.Generator{Ledger: client}).Generate(cctx, r)
	if err != nil {
		return err
	}
	j, err := st.JSON()
	if err != nil {
		return err
	}
	if out == "" {
		if format == "json" {
			_, err = stdout.Write(j)
		} else {
			_, err = stdout.Write(st.Text())
		}
		return err
	}
	base := filepath.Join(out, st.Period.Month+"-"+st.Account.ID)
	if err := os.MkdirAll(out, 0o750); err != nil {
		return err
	}
	for ext, b := range map[string][]byte{".json": j, ".txt": st.Text()} {
		if (ext == ".json" && format == "text") || (ext == ".txt" && format == "json") {
			continue
		}
		if err := os.WriteFile(base+ext, b, 0o640); err != nil { //nolint:gosec // statements are for the operator's archive
			return err
		}
		if _, err := fmt.Fprintln(stdout, "wrote", base+ext); err != nil {
			return err
		}
	}
	return nil
}
