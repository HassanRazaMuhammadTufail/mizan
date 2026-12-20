package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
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
