// Package inbox is the consumer side of ADR-003: a Kafka group consumer that
// applies each event effectively once, in order per stream, on top of the
// outbox's at-least-once delivery.
//
// A service migration includes the SQL rendered by SQL, between the markers
// that CheckBlock looks for. A Consumer then reads the service's topics in a
// consumer group, decodes each record's mizan.events.v1.Envelope and calls
// the service's Handler inside a database transaction that also records the
// event in the inbox, so applying an event and recording it commit or roll
// back together.
//
// # Ordering and duplicates
//
// A stream is one producer's aggregate: the envelope's producer,
// aggregate_type and aggregate_id. The outbox gives each stream gap-free
// sequences 1, 2, 3 ... The inbox keeps, per consumer group and stream, the
// last sequence applied, n, and for an event with sequence s:
//
//   - s = n+1: applied (the handler runs, the event is recorded, n becomes s);
//   - s <= n: a duplicate, skipped and counted; nothing runs;
//   - s > n+1: a gap. Not applied; the Kafka offset is not committed past it.
//
// "Skip anything older than what was seen" is not enough. The publisher's
// partial-batch retry can deliver 1 2 4 3 4 (outbox package doc): a consumer
// that applied 4 on first sight would then drop 3 as old, and the stream
// would be missing an event forever. Waiting for n+1 applies 1 2 3 4.
//
// # Gaps
//
// The event that fills a gap comes later in the same partition, never
// earlier: an earlier copy would have been read, and applied, before the
// record above it. The publisher marks an aggregate's events only up to its
// first unacknowledged one and re-sends from there, in order and with the
// same key, so the missing event arrives followed by fresh copies of the
// ones the consumer had to pass over. So on a gap the consumer does not stop
// the partition (the redelivery is behind the gap, and other streams on the
// partition carry on): it keeps reading, but holds the partition's
// committed offset at the first gap record until the stream has applied
// every sequence up to the highest one seen in the gap. A restart then
// re-reads from the gap, never past it.
//
// The wait is bounded by Config.GapTimeout. A gap still open after it is
// surfaced, and again every GapTimeout while it stays open: an error log
// naming the stream, the sequence awaited and the Kafka position, and the
// gaps_stuck metric. The offset stays held; nothing is ever skipped
// automatically. Operator action, in this order:
//
//  1. Check the producer's publisher: is it leading, is its lag growing,
//     does its outbox still hold the missing sequence unpublished? If so,
//     fix the publisher; the event arrives and the gap closes by itself.
//  2. Check whether the topic's partition count changed (an aggregate's
//     events can then be on two partitions in either order; the outbox
//     package doc forbids it). Restoring the order means re-publishing.
//  3. Only if the producer's outbox shows the sequence was never written
//     (which the outbox's gap-free counter rules out short of a bug or a
//     restore), run <schema>.inbox_skip(group, producer, aggregate_type,
//     aggregate_id, to_sequence, reason) as the schema owner, which records
//     who skipped what and why, then restart the group's consumers: they
//     re-read from the held offset and apply what follows.
//
// # Effectively once
//
// Kafka offsets are committed only after the database transaction that
// applied the records has committed. A consumer that dies in between has
// applied events whose offsets are uncommitted; whoever reads the partition
// next re-reads them, and inbox_apply reports each as a duplicate (s <= n),
// so the handler does not run again. A consumer that dies before its
// database commit leaves nothing applied, and the re-read applies it. The
// handler's effect therefore happens exactly once per group, though records
// may be read more than once; the offset only decides how much is re-read.
// This holds only if the handler's effects are all in the transaction it is
// given: anything it does outside (an HTTP call, a message) is at least once.
//
// # Rebalances
//
// The consumer blocks rebalances while it processes a poll
// (kgo.BlockRebalanceOnPoll), commits what is safe, and only then allows
// one, so it never commits for a partition it no longer owns. A revoked
// partition's in-memory state (held gaps) is dropped; its new owner starts
// at the committed offset, which is at or before anything not yet applied,
// and its own inbox_apply calls skip what the old owner applied. If a
// member is declared dead while still running (a long pause, a network
// split), two members can briefly process the same partition; inbox_apply
// locks the stream's position row, so one applies and the other sees a
// duplicate. Nothing is applied twice and, since an offset is never
// committed past an unapplied event, nothing is lost.
//
// # Poison records
//
// A record that cannot be decoded, or whose envelope is invalid, is written
// to the dead-letter table with its raw key and value, and the stream moves
// on. A handler that returns Permanent(err) has its transaction rolled back;
// the event is then recorded as dead_lettered (its sequence counts as
// consumed, so the stream continues) together with a dead-letter row, in one
// transaction. Any other handler or database error is treated as transient:
// the record is retried with back-off and the partition waits. Dead letters
// stay until an operator resolves them (<schema>.inbox_resolve_dead_letter).
//
// # Groups
//
// A group id must start with the service name and a dot, the prefix the
// broker's ACLs grant (docs/runbooks/kafka.md); New refuses anything else.
//
// # Metrics
//
// expvar "mizan_inbox", one map per group: applied, duplicates, gaps (gap
// records seen), gaps_open (streams waiting now), gaps_stuck (gaps that
// outlived GapTimeout, counted at each report), dead_lettered, errors, lag
// (records behind the partitions' high watermarks at the last poll).
package inbox

import (
	_ "embed"
	"fmt"
	"regexp"
	"strings"
	"text/template"
)

//go:embed inbox.sql.tmpl
var sqlTemplate string

var tmpl = template.Must(template.New("inbox").Parse(sqlTemplate))

var schemaRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,30}$`)

// ValidateSchema checks a schema name: a lower-case identifier, not
// "public" or a pg_ name. Validated names are safe to splice into SQL
// unquoted.
func ValidateSchema(schema string) error {
	if !schemaRE.MatchString(schema) {
		return fmt.Errorf("inbox: invalid schema name %q", schema)
	}
	if schema == "public" || strings.HasPrefix(schema, "pg_") {
		return fmt.Errorf("inbox: schema name %q is reserved", schema)
	}
	return nil
}

// SQL renders the migration fragment that creates the inbox in schema. It
// contains goose statement markers, so it can be pasted into a goose SQL
// migration as is. The schema must exist and the roles mizan_<schema>_app
// and mizan_<schema>_auditor must exist. It can sit in the same schema as
// outbox.SQL.
func SQL(schema string) (string, error) {
	if err := ValidateSchema(schema); err != nil {
		return "", err
	}
	var b strings.Builder
	if err := tmpl.Execute(&b, struct{ Schema string }{schema}); err != nil {
		return "", err
	}
	return b.String(), nil
}

// BlockMarkers returns the comment lines that enclose the rendered fragment
// in a service migration.
func BlockMarkers(schema string) (begin, end string) {
	return fmt.Sprintf("-- BEGIN inbox.SQL(%q)\n", schema), fmt.Sprintf("-- END inbox.SQL(%q)\n", schema)
}

// CheckBlock is the keep-in-step check for a service migration: migration
// must contain exactly one block between BlockMarkers(schema), made of
// comment lines followed by SQL(schema) verbatim. A service test reads its
// migration file and fails on the error, so the pasted fragment cannot drift
// from this package. A merged migration is never edited: if the fragment
// changes, the service adds a migration that brings its inbox in line and
// points the check at the combined result.
func CheckBlock(migration, schema string) error {
	want, err := SQL(schema)
	if err != nil {
		return err
	}
	begin, end := BlockMarkers(schema)
	start := strings.Index(migration, begin)
	stop := strings.Index(migration, end)
	if start < 0 || stop < start || strings.Count(migration, begin) != 1 || strings.Count(migration, end) != 1 {
		return fmt.Errorf("inbox: want exactly one %q ... %q block", strings.TrimSpace(begin), strings.TrimSpace(end))
	}
	block := migration[start+len(begin) : stop]
	if !strings.HasSuffix(block, want) {
		return fmt.Errorf("inbox: the block differs from inbox.SQL(%q); render it again", schema)
	}
	head := strings.TrimSuffix(block[:len(block)-len(want)], "\n")
	if head == "" {
		return nil
	}
	for _, line := range strings.Split(head, "\n") {
		if !strings.HasPrefix(line, "--") {
			return fmt.Errorf("inbox: non-comment line before the rendered fragment: %q", line)
		}
	}
	return nil
}
