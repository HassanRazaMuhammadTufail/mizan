package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
)

func samplePost() *ledgerv1.PostRequest {
	return &ledgerv1.PostRequest{
		IdempotencyKey: "key-1",
		Code:           "transfer",
		Entries: []*ledgerv1.Entry{
			{AccountId: "0190d7a2-0000-7000-8000-000000000001", Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: 500, Currency: "AED"},
			{AccountId: "0190d7a2-0000-7000-8000-000000000002", Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: 500, Currency: "AED"},
		},
		Description:     "rent",
		ExternalRef:     "e2e-1",
		CounterpartyRef: "AE12****3456",
	}
}

func mustHash(t *testing.T, m proto.Message) []byte {
	t.Helper()
	h, err := requestHash(m)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRequestHashIgnoresOnlyTheKey(t *testing.T) {
	base := samplePost()
	h := mustHash(t, base)
	if len(h) != 32 {
		t.Fatalf("hash length %d, want 32", len(h))
	}

	otherKey := samplePost()
	otherKey.IdempotencyKey = "key-2"
	if !bytes.Equal(h, mustHash(t, otherKey)) {
		t.Error("same request with a different key hashed differently")
	}
	if base.GetIdempotencyKey() != "key-1" {
		t.Error("hashing changed the caller's request")
	}

	changes := map[string]func(r *ledgerv1.PostRequest){
		"code":             func(r *ledgerv1.PostRequest) { r.Code = "payment_in" },
		"description":      func(r *ledgerv1.PostRequest) { r.Description = "rent!" },
		"external_ref":     func(r *ledgerv1.PostRequest) { r.ExternalRef = "e2e-2" },
		"counterparty_ref": func(r *ledgerv1.PostRequest) { r.CounterpartyRef = "AE12****3457" },
		"amount":           func(r *ledgerv1.PostRequest) { r.Entries[0].AmountMinor = 501 },
		"side":             func(r *ledgerv1.PostRequest) { r.Entries[0].Side = ledgerv1.EntrySide_ENTRY_SIDE_CREDIT },
		"currency":         func(r *ledgerv1.PostRequest) { r.Entries[1].Currency = "USD" },
		"account":          func(r *ledgerv1.PostRequest) { r.Entries[1].AccountId = "0190d7a2-0000-7000-8000-000000000003" },
		"entry order":      func(r *ledgerv1.PostRequest) { r.Entries[0], r.Entries[1] = r.Entries[1], r.Entries[0] },
		"extra entry":      func(r *ledgerv1.PostRequest) { r.Entries = append(r.Entries, r.Entries[0]) },
	}
	for name, change := range changes {
		r := samplePost()
		change(r)
		if bytes.Equal(h, mustHash(t, r)) {
			t.Errorf("changing %s did not change the hash", name)
		}
	}
}

func TestRequestHashCoversEveryRequestType(t *testing.T) {
	ts := timestamppb.New(timestamppb.Now().AsTime())
	for _, pair := range []struct{ a, b proto.Message }{
		{&ledgerv1.CreateHoldRequest{IdempotencyKey: "a", Code: "card_auth", ExpiresAt: ts},
			&ledgerv1.CreateHoldRequest{IdempotencyKey: "b", Code: "card_auth", ExpiresAt: ts}},
		{&ledgerv1.SettleHoldRequest{IdempotencyKey: "a", PendingId: "x", AmountMinor: 3},
			&ledgerv1.SettleHoldRequest{IdempotencyKey: "b", PendingId: "x", AmountMinor: 3}},
		{&ledgerv1.VoidHoldRequest{IdempotencyKey: "a", PendingId: "x"},
			&ledgerv1.VoidHoldRequest{IdempotencyKey: "b", PendingId: "x"}},
		{&ledgerv1.ReverseRequest{IdempotencyKey: "a", ReversesId: "x"},
			&ledgerv1.ReverseRequest{IdempotencyKey: "b", ReversesId: "x"}},
	} {
		if !bytes.Equal(mustHash(t, pair.a), mustHash(t, pair.b)) {
			t.Errorf("%T: key changed the hash", pair.a)
		}
	}
	a := mustHash(t, &ledgerv1.SettleHoldRequest{IdempotencyKey: "a", PendingId: "x", AmountMinor: 3})
	b := mustHash(t, &ledgerv1.SettleHoldRequest{IdempotencyKey: "a", PendingId: "x", AmountMinor: 4})
	if bytes.Equal(a, b) {
		t.Error("settle amount did not change the hash")
	}
}

// field returns the INVALID_REQUEST field named by err, or fails.
func field(t *testing.T, err error) string {
	t.Helper()
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument (err %v)", status.Code(err), err)
	}
	if r := ledgererr.Reason(err); r != "INVALID_REQUEST" {
		t.Fatalf("reason = %q, want INVALID_REQUEST", r)
	}
	st, _ := status.FromError(err)
	var info, bad string
	for _, d := range st.Details() {
		switch d := d.(type) {
		case *errdetails.ErrorInfo:
			info = d.GetMetadata()["field"]
		case *errdetails.BadRequest:
			bad = d.GetFieldViolations()[0].GetField()
		}
	}
	if info != bad {
		t.Fatalf("ErrorInfo field %q differs from BadRequest field %q", info, bad)
	}
	return info
}

func TestMoneyFieldValidation(t *testing.T) {
	ok := moneyFields{key: "k", code: "transfer"}
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]moneyFields{
		"idempotency_key": {code: "transfer"},
		"code":            {key: "k", code: "Transfer!"},
		"description":     {key: "k", code: "transfer", description: strings.Repeat("x", 141)},
		"external_ref":    {key: "k", code: "transfer", externalRef: strings.Repeat("x", 65)},
	}
	long := ok
	long.key = strings.Repeat("k", 201)
	cases["idempotency_key "] = long
	for want, m := range cases {
		if got := field(t, m.validate()); got != strings.TrimSpace(want) {
			t.Errorf("field = %q, want %q", got, want)
		}
	}
	// 140 characters of Arabic is within the limit even though it is more
	// than 140 bytes.
	ar := ok
	ar.description = strings.Repeat("ر", 140)
	if err := ar.validate(); err != nil {
		t.Errorf("140 runes refused: %v", err)
	}
}

func TestEntryValidation(t *testing.T) {
	good := samplePost().GetEntries()
	if legs, err := validateEntries(good); err != nil || len(legs) != 2 || legs[0].Side != sqlcgen.LedgerEntrySideDebit {
		t.Fatalf("legs=%v err=%v", legs, err)
	}
	cases := map[string]func(e *ledgerv1.Entry){
		"entries[1].account_id":   func(e *ledgerv1.Entry) { e.AccountId = "nope" },
		"entries[1].side":         func(e *ledgerv1.Entry) { e.Side = ledgerv1.EntrySide_ENTRY_SIDE_UNSPECIFIED },
		"entries[1].amount_minor": func(e *ledgerv1.Entry) { e.AmountMinor = 0 },
		"entries[1].currency":     func(e *ledgerv1.Entry) { e.Currency = "aed" },
	}
	for want, change := range cases {
		es := samplePost().GetEntries()
		change(es[1])
		_, err := validateEntries(es)
		if got := field(t, err); got != want {
			t.Errorf("field = %q, want %q", got, want)
		}
	}
	many := make([]*ledgerv1.Entry, maxEntries+1)
	for i := range many {
		many[i] = good[0]
	}
	if _, err := validateEntries(many); field(t, err) != "entries" {
		t.Error("too many entries accepted")
	}
}

func TestOpenAccountValidation(t *testing.T) {
	cust := uuid.NewString()
	base := func() *ledgerv1.OpenAccountRequest {
		return &ledgerv1.OpenAccountRequest{
			Code: "cust:" + cust + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: "AED", CustomerId: cust,
		}
	}
	p, err := validateOpenAccount(base())
	if err != nil {
		t.Fatal(err)
	}
	if p.BalanceLimit != sqlcgen.LedgerBalanceLimitNone {
		t.Errorf("balance limit defaulted to %q, want none", p.BalanceLimit)
	}
	cases := map[string]func(r *ledgerv1.OpenAccountRequest){
		"code":                  func(r *ledgerv1.OpenAccountRequest) { r.Code = "has space" },
		"type":                  func(r *ledgerv1.OpenAccountRequest) { r.Type = 0 },
		"account_class":         func(r *ledgerv1.OpenAccountRequest) { r.AccountClass = 0 },
		"currency":              func(r *ledgerv1.OpenAccountRequest) { r.Currency = "AE" },
		"customer_id":           func(r *ledgerv1.OpenAccountRequest) { r.CustomerId = "" },
		"overdraft_limit_minor": func(r *ledgerv1.OpenAccountRequest) { r.OverdraftLimitMinor = -1 },
		"is_hot":                func(r *ledgerv1.OpenAccountRequest) { r.IsHot = true },
		"balance_limit":         func(r *ledgerv1.OpenAccountRequest) { r.BalanceLimit = 99 },
	}
	for want, change := range cases {
		r := base()
		change(r)
		_, err := validateOpenAccount(r)
		if got := field(t, err); got != want {
			t.Errorf("field = %q, want %q", got, want)
		}
	}
	internal := base()
	internal.AccountClass = ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT
	if _, err := validateOpenAccount(internal); field(t, err) != "customer_id" {
		t.Error("customer_id accepted on an internal account")
	}
}

func TestAccountChangeValidation(t *testing.T) {
	acct := uuid.NewString()
	zero := int64(0)
	freeze := &ledgerv1.RequestAccountChangeRequest{AccountId: acct,
		NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_SANCTIONS}
	if _, err := validateAccountChange(freeze); err != nil {
		t.Fatal(err)
	}
	if p, err := validateAccountChange(&ledgerv1.RequestAccountChangeRequest{AccountId: acct, NewOverdraftLimitMinor: &zero}); err != nil || !p.OverdraftLimit.Valid {
		t.Fatalf("overdraft of zero: %v %v", p, err)
	}
	cases := map[string]*ledgerv1.RequestAccountChangeRequest{
		"account_id":        {NewStatus: 1, NewStatusReason: 1},
		"new_status":        {AccountId: acct},
		"new_status_reason": {AccountId: acct, NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN},
	}
	cases["new_status_reason "] = &ledgerv1.RequestAccountChangeRequest{AccountId: acct,
		NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_FRAUD}
	neg := int64(-1)
	cases["new_overdraft_limit_minor"] = &ledgerv1.RequestAccountChangeRequest{AccountId: acct, NewOverdraftLimitMinor: &neg}
	for want, r := range cases {
		_, err := validateAccountChange(r)
		if got := field(t, err); got != strings.TrimSpace(want) {
			t.Errorf("field = %q, want %q", got, want)
		}
	}
}

func TestPageTokens(t *testing.T) {
	acct := uuid.New()
	tok := encodePageToken(acct, 12345)
	got, err := decodePageToken(tok, acct)
	if err != nil || got != 12345 {
		t.Fatalf("round trip = %d, %v", got, err)
	}
	for name, tok := range map[string]string{
		"other account": encodePageToken(uuid.New(), 12345),
		"garbage":       "not-a-token!",
		"truncated":     tok[:10],
		"zero cursor":   encodePageToken(acct, 0),
	} {
		if _, err := decodePageToken(tok, acct); field(t, err) != "page_token" {
			t.Errorf("%s: accepted", name)
		}
	}
	for in, want := range map[int32]int32{0: 50, 7: 7, 500: 500, 501: 500} {
		if got, err := pageSize(in); err != nil || got != want {
			t.Errorf("pageSize(%d) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := pageSize(-1); field(t, err) != "page_size" {
		t.Error("negative page size accepted")
	}
}

func TestSettleLegs(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	row := func(id uuid.UUID, side sqlcgen.LedgerEntrySide, amt int64) sqlcgen.ListTransactionEntriesRow {
		return sqlcgen.ListTransactionEntriesRow{AccountID: id, Currency: "AED", Side: side, Amount: amt}
	}
	two := []sqlcgen.ListTransactionEntriesRow{row(a, "debit", 1000), row(b, "credit", 1000)}
	full, err := settleLegs(two, 0)
	if err != nil || len(full) != 2 || full[0].Amount != 1000 || full[1].Amount != 1000 {
		t.Fatalf("full = %v, %v", full, err)
	}
	part, err := settleLegs(two, 400)
	if err != nil || part[0].Amount != 400 || part[1].Amount != 400 || part[0].Side != "debit" || part[1].AccountID != b {
		t.Fatalf("partial = %v, %v", part, err)
	}
	three := []sqlcgen.ListTransactionEntriesRow{row(a, "debit", 1000), row(b, "credit", 900), row(c, "credit", 100)}
	if _, err := settleLegs(three, 0); err != nil {
		t.Errorf("full settle of a three-leg hold: %v", err)
	}
	if _, err := settleLegs(three, 400); field(t, err) != "amount_minor" {
		t.Error("partial settle of a three-leg hold accepted")
	}
}

func TestMetadataIdentity(t *testing.T) {
	ctx := func(kv ...string) context.Context {
		return metadata.NewIncomingContext(context.Background(), metadata.Pairs(kv...))
	}
	id, err := MetadataIdentity{}.Identity(ctx(ServiceHeader, "payments", ActorHeader, "customer:42"))
	if err != nil || id.Service != "payments" || id.Actor != "customer:42" {
		t.Fatalf("id = %+v, err = %v", id, err)
	}
	for name, c := range map[string]context.Context{
		"no metadata":     context.Background(),
		"no actor":        ctx(ServiceHeader, "payments"),
		"no service":      ctx(ActorHeader, "customer:42"),
		"bad service":     ctx(ServiceHeader, "Payments!", ActorHeader, "customer:42"),
		"bad actor":       ctx(ServiceHeader, "payments", ActorHeader, "bob"),
		"service twice":   ctx(ServiceHeader, "payments", ServiceHeader, "ledger", ActorHeader, "customer:42"),
		"empty actor tag": ctx(ServiceHeader, "payments", ActorHeader, "user:"),
	} {
		_, err := MetadataIdentity{}.Identity(c)
		if status.Code(err) != codes.Unauthenticated || ledgererr.Reason(err) != "IDENTITY_MISSING" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestRecoveryAndLogging(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	info := &grpc.UnaryServerInfo{FullMethod: "/mizan.ledger.v1.LedgerService/Post"}
	panicky := func(context.Context, any) (any, error) { panic("boom") }
	recovering := func(ctx context.Context, req any) (any, error) {
		return RecoveryInterceptor(log)(ctx, req, info, panicky)
	}
	_, err := LoggingInterceptor(log, nil)(context.Background(), samplePost(), info, recovering)
	if status.Code(err) != codes.Internal || ledgererr.Reason(err) != "INTERNAL" {
		t.Fatalf("err = %v", err)
	}
	out := buf.String()
	for _, want := range []string{`"panic":"boom"`, `"code":"Internal"`, `"method":"/mizan.ledger.v1.LedgerService/Post"`, `"duration"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s:\n%s", want, out)
		}
	}
	for _, secret := range []string{"AE12****3456", "rent", "e2e-1"} {
		if strings.Contains(out, secret) {
			t.Errorf("log contains request field %q", secret)
		}
	}
}

func TestToStatusHidesInternalDetail(t *testing.T) {
	s := New(nil, MetadataIdentity{}, slog.New(slog.DiscardHandler))
	err := s.toStatus(context.Background(), errors.New("dial tcp 10.0.0.5: secret detail"), nil)
	if status.Code(err) != codes.Internal || strings.Contains(err.Error(), "10.0.0.5") {
		t.Errorf("err = %v", err)
	}
	day := ledgererr.New(codes.Unavailable, ledgerv1.ErrorReason_ERROR_REASON_DAY_CLOSING, "no open business day")
	st, _ := status.FromError(s.toStatus(context.Background(), day, nil))
	var retry bool
	for _, d := range st.Details() {
		if _, ok := d.(*errdetails.RetryInfo); ok {
			retry = true
		}
	}
	if st.Code() != codes.Unavailable || !retry {
		t.Errorf("DAY_CLOSING = %v, retry info %v", st, retry)
	}
}

func TestLoggingInterceptorLogsCaller(t *testing.T) {
	info := &grpc.UnaryServerInfo{FullMethod: "/mizan.ledger.v1.LedgerService/Post"}
	ok := func(context.Context, any) (any, error) { return nil, nil }
	run := func(caller CallerFunc, ctx context.Context) string {
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, nil))
		if _, err := LoggingInterceptor(log, caller)(ctx, samplePost(), info, ok); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(ServiceHeader, "product"))
	if out := run(MetadataService, ctx); !strings.Contains(out, `"caller":"product"`) {
		t.Errorf("log lacks caller:\n%s", out)
	}
	// Not identified (no header) or no CallerFunc: the call is logged, without a caller.
	if out := run(MetadataService, context.Background()); strings.Contains(out, `"caller"`) || !strings.Contains(out, `"method"`) {
		t.Errorf("unidentified caller:\n%s", out)
	}
	if out := run(nil, ctx); strings.Contains(out, `"caller"`) {
		t.Errorf("nil CallerFunc:\n%s", out)
	}
}

func TestParseDate(t *testing.T) {
	got, err := parseDate("d", &date.Date{Year: 2028, Month: 2, Day: 29})
	if err != nil || got != time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("leap day = %v, %v", got, err)
	}
	for name, d := range map[string]*date.Date{
		"no day":       {Year: 2026, Month: 2},
		"no year":      {Month: 2, Day: 1},
		"not leap":     {Year: 2026, Month: 2, Day: 29},
		"month 13":     {Year: 2026, Month: 13, Day: 1},
		"negative day": {Year: 2026, Month: 1, Day: -1},
		"empty":        {},
	} {
		if _, err := parseDate("d", d); field(t, err) != "d" {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAccountsPageTokens(t *testing.T) {
	cust := store.AccountFilter{Class: sqlcgen.NullLedgerAccountClass{LedgerAccountClass: sqlcgen.LedgerAccountClassCustomer, Valid: true}}
	through := store.AccountFilter{ActiveThrough: pgtype.Date{Time: time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC), Valid: true}}
	id := uuid.New()
	for _, f := range []store.AccountFilter{{}, cust, through} {
		got, err := decodeAccountsToken(encodeAccountsToken(f, id), f)
		if err != nil || got != id {
			t.Fatalf("round trip %+v = %v, %v", f, got, err)
		}
	}
	tok := encodeAccountsToken(cust, id)
	for name, c := range map[string]struct {
		tok string
		f   store.AccountFilter
	}{
		"other class":   {tok, store.AccountFilter{}},
		"other date":    {encodeAccountsToken(through, id), store.AccountFilter{ActiveThrough: pgtype.Date{Time: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), Valid: true}}},
		"garbage":       {"not-a-token!", cust},
		"truncated":     {tok[:10], cust},
		"entries token": {encodePageToken(id, 5), store.AccountFilter{}},
	} {
		if _, err := decodeAccountsToken(c.tok, c.f); field(t, err) != "page_token" {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAccountChangeState(t *testing.T) {
	base := func() store.AccountChange {
		return store.AccountChange{ExpiresAt: time.Now().Add(time.Hour)}
	}
	pending := base()
	applied := base()
	applied.AppliedAtRequest = true
	approved := base()
	approved.ApprovedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	approved.Expired = true // approved before it expired: still applied
	cancelled := base()
	cancelled.CancelledAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	cancelled.CancelledService = pgtype.Text{String: "customers", Valid: true}
	cancelled.CancelledBy = pgtype.Text{String: "system:screening", Valid: true}
	cancelled.CancelReason = pgtype.Text{String: "rejected", Valid: true}
	cancelled.Expired = true // cancelled wins over expired
	expired := base()
	expired.Expired = true
	for name, c := range map[string]struct {
		in   store.AccountChange
		want ledgerv1.AccountChangeState
	}{
		"pending":   {pending, ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_PENDING},
		"applied":   {applied, ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_APPLIED},
		"approved":  {approved, ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_APPLIED},
		"cancelled": {cancelled, ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_CANCELLED},
		"expired":   {expired, ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_EXPIRED},
	} {
		got := toAccountChange(c.in)
		if got.GetState() != c.want || got.GetExpiresAt() == nil {
			t.Errorf("%s: state %v", name, got.GetState())
		}
	}
	if got := toAccountChange(cancelled); got.GetCancelledBy() != "customers/system:screening" || got.GetCancelReason() != "rejected" {
		t.Errorf("cancelled = %v", got)
	}
}

func TestCloseBusinessDayAheadOfTheCalendar(t *testing.T) {
	// A ledger whose days are not tied to the wall clock (no cut-off) lets
	// CloseBusinessDay close a date after today in Dubai: validation passes
	// and the call goes on to ask for an identity, which this context lacks.
	s := New(nil, MetadataIdentity{}, nil)
	s.now = func() time.Time { return time.Date(2026, 3, 10, 21, 30, 0, 0, time.UTC) } // 11 March 01:30 in Dubai
	s.AllowCloseAhead()
	_, err := s.CloseBusinessDay(context.Background(), &ledgerv1.CloseBusinessDayRequest{BusinessDate: &date.Date{Year: 2026, Month: 4, Day: 2}})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("after today, closing ahead allowed: %v", err)
	}
	if _, err := s.CloseBusinessDay(context.Background(), &ledgerv1.CloseBusinessDayRequest{}); field(t, err) != "business_date" {
		t.Errorf("no date, closing ahead allowed: %v", err)
	}
}

func TestCloseBusinessDayRefusesWithoutTheStore(t *testing.T) {
	// Validation happens before identity and the store: a nil store is never
	// reached.
	s := New(nil, MetadataIdentity{}, nil)
	s.now = func() time.Time { return time.Date(2026, 3, 10, 21, 30, 0, 0, time.UTC) } // 11 March 01:30 in Dubai
	ctx := context.Background()
	for name, req := range map[string]*ledgerv1.CloseBusinessDayRequest{
		"no date":      {},
		"invalid date": {BusinessDate: &date.Date{Year: 2026, Month: 3}},
		"after today":  {BusinessDate: &date.Date{Year: 2026, Month: 3, Day: 12}},
	} {
		if _, err := s.CloseBusinessDay(ctx, req); field(t, err) != "business_date" {
			t.Errorf("%s: %v", name, err)
		}
	}
	// 11 March is today in Dubai although it is still 10 March in UTC: it gets
	// past validation and asks for an identity, which this context lacks.
	_, err := s.CloseBusinessDay(ctx, &ledgerv1.CloseBusinessDayRequest{BusinessDate: &date.Date{Year: 2026, Month: 3, Day: 11}})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("today in Dubai: %v", err)
	}
	if _, err := s.CancelAccountChange(ctx, &ledgerv1.CancelAccountChangeRequest{ChangeId: uuid.NewString()}); field(t, err) != "reason" {
		t.Errorf("cancel without reason: %v", err)
	}
	if _, err := s.CancelAccountChange(ctx, &ledgerv1.CancelAccountChangeRequest{ChangeId: "nope", Reason: "x"}); field(t, err) != "change_id" {
		t.Errorf("cancel with bad id: %v", err)
	}
}
