package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

func TestSQLRendersForItsSchemaOnly(t *testing.T) {
	s, err := inbox.SQL("aml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s, "{{") || !strings.Contains(s, "aml.inbox_apply(") || strings.Contains(s, "payments") {
		t.Fatal("fragment not rendered for aml")
	}
	for _, bad := range []string{"", "Aml", "a-b", "public", "pg_catalog", "1a", "a;drop", strings.Repeat("a", 32)} {
		if _, err := inbox.SQL(bad); err == nil {
			t.Errorf("SQL(%q) accepted", bad)
		}
	}
	// Both fragments can share a schema: no object of one is named in the
	// other.
	o, _ := outbox.SQL("aml")
	for _, name := range []string{"inbox", "inbox_position", "inbox_dead_letter", "inbox_skip", "inbox_guard"} {
		if strings.Contains(o, "aml."+name+" ") || strings.Contains(o, "aml."+name+"(") {
			t.Errorf("outbox fragment also defines %s", name)
		}
	}
}

func TestCheckBlock(t *testing.T) {
	frag, _ := inbox.SQL("aml")
	begin, end := inbox.BlockMarkers("aml")
	good := "-- +goose Up\nCREATE SCHEMA aml;\n" + begin + "-- rendered by inbox.SQL\n" + frag + end + "-- +goose Down\n"
	if err := inbox.CheckBlock(good, "aml"); err != nil {
		t.Fatalf("good block: %v", err)
	}
	for name, m := range map[string]string{
		"missing":         "-- +goose Up\n",
		"edited":          strings.Replace(good, "inbox_position", "inbox_pos", 1),
		"twice":           good + begin + frag + end,
		"sql before frag": strings.Replace(good, "-- rendered by inbox.SQL\n", "SELECT 1;\n", 1),
		"other schema":    strings.ReplaceAll(good, "aml", "cards"),
	} {
		if err := inbox.CheckBlock(m, "aml"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNewRefusesBadConfig(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	h := func(context.Context, pgx.Tx, inbox.Event) error { return nil }
	ok := inbox.Config{Service: "aml", Group: "aml.alerts", Topics: []string{"payments.events.v1"}, Schema: "aml", Pool: pool, Handler: h}
	if _, err := inbox.New(ok); err != nil {
		t.Fatalf("good config refused: %v", err)
	}
	for name, mod := range map[string]func(*inbox.Config){
		"group without service prefix": func(c *inbox.Config) { c.Group = "alerts" },
		"other service's group":        func(c *inbox.Config) { c.Group = "payments.alerts" },
		"prefix without dot":           func(c *inbox.Config) { c.Group = "amlx.alerts" },
		"bare service":                 func(c *inbox.Config) { c.Group = "aml" },
		"service and dot only":         func(c *inbox.Config) { c.Group = "aml." },
		"group with a space":           func(c *inbox.Config) { c.Group = "aml.a b" },
		"bad service":                  func(c *inbox.Config) { c.Service, c.Group = "AML", "AML.alerts" },
		"no topics":                    func(c *inbox.Config) { c.Topics = nil },
		"bad topic":                    func(c *inbox.Config) { c.Topics = []string{"a/b"} },
		"bad schema":                   func(c *inbox.Config) { c.Schema = "public" },
		"no pool":                      func(c *inbox.Config) { c.Pool = nil },
		"no handler":                   func(c *inbox.Config) { c.Handler = nil },
		"poll records too large":       func(c *inbox.Config) { c.PollRecords = inbox.MaxPollRecords + 1 },
	} {
		c := ok
		mod(&c)
		if _, err := inbox.New(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPermanent(t *testing.T) {
	base := errors.New("bad")
	if inbox.IsPermanent(base) || inbox.Permanent(nil) != nil {
		t.Fatal("plain error or nil marked permanent")
	}
	wrapped := fmt.Errorf("handler: %w", inbox.Permanent(base))
	if !inbox.IsPermanent(wrapped) || !errors.Is(wrapped, base) {
		t.Fatal("Permanent lost through wrapping")
	}
}
