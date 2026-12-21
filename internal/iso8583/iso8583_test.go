package iso8583

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files")

// Synthetic, Luhn-valid test numbers in an obviously non-issued range.
const (
	testPAN    = "4000001234567899"
	testPAN2   = "4000000000000002"
	testExpiry = "2912"
)

func base(mti string) Message {
	return Message{
		MTI: mti, PAN: testPAN, ProcessingCode: "000000", Amount: 12345,
		TransmissionDateTime: "1220101530", STAN: "000123", LocalTime: "141530",
		LocalDate: "1220", Expiry: testExpiry, MCC: "5411", POSEntryMode: "051",
		AcquirerID: "123456", RRN: "435412345678", TerminalID: "TERM0001",
		MerchantID: "MERCHANT0000001", MerchantNameLocation: "TEST SHOP  DUBAI        AE",
		Currency: "784",
	}
}

func fixtures() map[string]Message {
	orig := base(MTIAuthRequest)
	origData := NewOriginalData(&orig)
	resp := func(mti string) Message {
		m := base(mti)
		m.PAN, m.Expiry, m.MCC, m.POSEntryMode, m.LocalTime, m.LocalDate = "", "", "", "", "", ""
		m.MerchantID, m.MerchantNameLocation = "", ""
		m.ResponseCode = RespApproved
		m.AuthCode = "A1B2C3"
		return m
	}
	advice := base(MTIAuthAdvice)
	advice.AuthCode = "A1B2C3"
	capt := base(MTIFinancialAdvice)
	capt.AuthCode, capt.Amount, capt.OriginalData = "A1B2C3", 10000, origData
	rev := base(MTIReversalRequest)
	rev.OriginalData = origData
	rev.ResponseCode = "17"
	return map[string]Message{
		"0100": base(MTIAuthRequest), "0110": resp(MTIAuthResponse), "0120": advice,
		"0200": base(MTIFinancialReq), "0210": resp(MTIFinancialResp), "0220": capt,
		"0400": rev, "0410": resp(MTIReversalResp),
	}
}

func parseDump(t *testing.T, s string) []byte {
	t.Helper()
	var out []byte
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if len(line) < 10 {
			t.Fatalf("bad dump line %q", line)
		}
		line = line[10:]
		if i := strings.Index(line, "  |"); i >= 0 {
			line = line[:i]
		}
		b, err := hex.DecodeString(strings.ReplaceAll(line, " ", ""))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b...)
	}
	return out
}

func TestGolden(t *testing.T) {
	for name, m := range fixtures() {
		m := m
		t.Run(name, func(t *testing.T) {
			wire, err := Encode(&m)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", name+".golden.hex")
			if *update {
				if err := os.WriteFile(path, []byte(hex.Dump(wire)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := os.ReadFile(path) //nolint:gosec // fixed test path
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != hex.Dump(wire) {
				t.Fatalf("golden mismatch for %s", name)
			}
			got, err := Decode(parseDump(t, string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(*got, m) {
				t.Fatalf("decoded message differs from fixture")
			}
		})
	}
}

func TestRoundTripSecondaryBitmap(t *testing.T) {
	m := base(MTIReversalRequest)
	orig := base(MTIAuthRequest)
	m.OriginalData = NewOriginalData(&orig)
	wire, _ := Encode(&m)
	if wire[4] < '8' { // bit 1 set => first hex digit >= 8
		t.Fatalf("secondary bitmap bit not set: %s", wire[:36])
	}
	if !bytes.HasPrefix(wire, []byte("0400")) || len(wire) < 36 {
		t.Fatal("unexpected wire")
	}
	m2 := base(MTIAuthRequest)
	w2, _ := Encode(&m2)
	if w2[4] >= '8' {
		t.Fatal("secondary bit set without secondary fields")
	}
}

func TestAmounts(t *testing.T) {
	for _, c := range []struct {
		minor int64
		cur   string
		want  string
	}{{12345, "784", "123.45"}, {5, "784", "0.05"}, {1234, "414", "1.234"}, {7, "392", "7"}, {0, "048", "0.000"}} {
		got, ok := FormatAmount(c.minor, c.cur)
		if !ok || got != c.want {
			t.Errorf("FormatAmount(%d,%s)=%q,%v want %q", c.minor, c.cur, got, ok, c.want)
		}
	}
	if _, ok := FormatAmount(1, "999"); ok {
		t.Error("unknown currency accepted")
	}
	if _, ok := FormatAmount(-1, "784"); ok {
		t.Error("negative accepted")
	}
	for _, a := range []int64{-1, 1000000000000} {
		m := base(MTIAuthRequest)
		m.Amount = a
		if _, err := Encode(&m); !isField(err, 4) {
			t.Errorf("amount %d: %v", a, err)
		}
	}
	m := base(MTIAuthRequest)
	m.Amount = 999999999999
	w, err := Encode(&m)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Decode(w)
	if err != nil || d.Amount != m.Amount {
		t.Fatal("max amount round trip", err)
	}
	m.Amount = 0
	if w, err = Encode(&m); err != nil {
		t.Fatal(err)
	}
	if d, err = Decode(w); err != nil || d.Amount != 0 {
		t.Fatal("zero amount round trip", err)
	}
}

func TestLuhn(t *testing.T) {
	for _, p := range []string{testPAN, testPAN2, "4000000000000010"[:15] + "8"} {
		_ = p
	}
	if !luhn(testPAN) || !luhn(testPAN2) {
		t.Fatal("test PANs must be Luhn valid")
	}
	if luhn("4000001234567890") {
		t.Fatal("bad check digit accepted")
	}
}

func isField(err error, no int) bool {
	var fe *FieldError
	return errors.As(err, &fe) && fe.Field == no
}

func TestEncodeValidation(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Message)
		no   int
	}{
		{"bad MTI", func(m *Message) { m.MTI = "0800" }, 0},
		{"missing PAN", func(m *Message) { m.PAN = "" }, 2},
		{"luhn", func(m *Message) { m.PAN = "4000001234567890" }, 2},
		{"short PAN", func(m *Message) { m.PAN = "4000000000" }, 2},
		{"alpha PAN", func(m *Message) { m.PAN = "40000012345678AB" }, 2},
		{"processing code length", func(m *Message) { m.ProcessingCode = "00" }, 3},
		{"missing currency", func(m *Message) { m.Currency = "" }, 49},
		{"unknown currency", func(m *Message) { m.Currency = "999" }, 49},
		{"bad date", func(m *Message) { m.LocalDate = "1320" }, 13},
		{"feb 30", func(m *Message) { m.LocalDate = "0230" }, 13},
		{"bad time", func(m *Message) { m.LocalTime = "246000" }, 12},
		{"bad expiry month", func(m *Message) { m.Expiry = "2913" }, 14},
		{"terminal trailing space", func(m *Message) { m.TerminalID = "T1 " }, 41},
		{"terminal control char", func(m *Message) { m.TerminalID = "T\x001" }, 41},
		{"terminal too long", func(m *Message) { m.TerminalID = "TERM00001" }, 41},
		{"rrn length", func(m *Message) { m.RRN = "123" }, 37},
		{"acquirer too long", func(m *Message) { m.AcquirerID = "123456789012" }, 32},
		{"reversal needs field 90", func(m *Message) { m.MTI = MTIReversalRequest }, 90},
		{"response needs 39", func(m *Message) { m.MTI = MTIAuthResponse }, 39},
	}
	for _, c := range cases {
		m := base(MTIAuthRequest)
		c.mut(&m)
		_, err := Encode(&m)
		if !isField(err, c.no) {
			t.Errorf("%s: got %v want field %d", c.name, err, c.no)
		}
		if err != nil {
			for _, secret := range []string{testPAN, "4000001234567890", testExpiry} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%s: error leaks value: %v", c.name, err)
				}
			}
		}
	}
}

func TestDecodeMalformed(t *testing.T) {
	valid, _ := Encode(ptr(base(MTIAuthRequest)))
	w := string(valid)
	if !strings.Contains(w, "164000001234567899") {
		t.Fatalf("unexpected wire %q", w)
	}
	rep := func(from, to string) []byte { return []byte(strings.Replace(w, from, to, 1)) }
	bm := w[4:20]
	cases := []struct {
		name string
		in   []byte
		no   int // -1: ErrTrailingData, -2: ErrTooLarge
	}{
		{"empty", nil, 0},
		{"short MTI", []byte("01"), 0},
		{"non digit MTI", rep("0100", "01X0"), 0},
		{"unsupported MTI", rep("0100", "0800"), 0},
		{"truncated bitmap", []byte(w[:12]), 1},
		{"lower case bitmap", []byte(strings.Replace(w, bm, strings.ToLower(bm), 1)), 1},
		{"non hex bitmap", rep(bm[:2], "ZZ"), 1},
		{"secondary bit set, no secondary", []byte("01008000000000000000" + "0000000000000000"), 1},
		{"unsupported field bit", []byte("01000800000000000000"), -1},
		{"PAN length not digits", rep("164000", "XX4000"), 2},
		{"PAN length zero", rep("164000", "004000"), 2},
		{"PAN length too long", rep("164000", "204000"), 2},
		{"PAN truncated", []byte(w[:24]), 2},
		{"PAN bad luhn", rep("4000001234567899", "4000001234567890"), 2},
		{"PAN not digits", rep("4000001234567899", "40000012345678AB"), 2},
		{"amount non digit", rep("000000012345", "00000001234X"), 4},
		{"bad transmission date", rep("1220101530", "1320101530"), 7},
		{"bad expiry", rep(testExpiry, "2913"), 14},
		{"terminal all spaces", rep("TERM0001", "        "), 41},
		{"currency unknown", []byte(w[:len(w)-3] + "999"), 49},
		{"trailing data", []byte(w + "0"), -1},
		{"truncated tail", []byte(w[:len(w)-1]), 49},
		{"too large", bytes.Repeat([]byte("0"), MaxMessageSize+1), -2},
	}
	for _, c := range cases {
		_, err := Decode(c.in)
		if err == nil {
			t.Errorf("%s: decoded", c.name)
			continue
		}
		switch c.no {
		case -2:
			if !errors.Is(err, ErrTooLarge) {
				t.Errorf("%s: %v", c.name, err)
			}
		case -1:
			if !errors.Is(err, ErrTrailingData) && !isUnsupported(err) {
				t.Errorf("%s: %v", c.name, err)
			}
		default:
			if !isField(err, c.no) {
				t.Errorf("%s: got %v want field %d", c.name, err, c.no)
			}
		}
		if strings.Contains(err.Error(), "4000001234567") {
			t.Errorf("%s: error leaks PAN", c.name)
		}
	}
	// A required field missing from the bitmap.
	m := base(MTIAuthRequest)
	m.TerminalID = ""
	if _, err := Encode(&m); !isField(err, 41) {
		t.Errorf("missing terminal: %v", err)
	}
}

func isUnsupported(err error) bool {
	var fe *FieldError
	return errors.As(err, &fe) && fe.Reason == "not supported"
}

func ptr(m Message) *Message { return &m }

// A message shaped as the leak tests need: distinctive values.
func leakMessage() Message {
	m := base(MTIAuthRequest)
	m.PAN = testPAN
	m.Expiry = "3011"
	return m
}

func TestNeverPrintsPAN(t *testing.T) {
	m := leakMessage()
	pm := &m
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("auth", "msg", m, "ptr", pm, "pan", m.PAN, "exp", m.Expiry)
	logger.Info("auth", slog.Any("msg", m))
	jb, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	type wrap struct {
		M  Message
		P  *Message
		PN PAN
	}
	w := wrap{m, pm, m.PAN}
	outs := []string{
		buf.String(), string(jb),
		fmt.Sprintf("%v", m), fmt.Sprintf("%+v", m), fmt.Sprintf("%#v", m), fmt.Sprintf("%s", m),
		fmt.Sprintf("%v", pm), fmt.Sprintf("%+v", pm), fmt.Sprintf("%#v", pm), fmt.Sprintf("%s", pm),
		fmt.Sprintf("%q", m), fmt.Sprintf("%x", m), fmt.Sprintf("%d", m), fmt.Sprint(m), m.String(), m.Redacted(),
		fmt.Sprintf("%v", w), fmt.Sprintf("%+v", w), fmt.Sprintf("%#v", w),
		fmt.Sprintf("%v %s %+v %#v %x", m.PAN, m.PAN, m.PAN, m.PAN, m.PAN),
		fmt.Sprintf("%v %s %+v %#v", m.Expiry, m.Expiry, m.Expiry, m.Expiry),
		fmt.Sprintf("%v", []Message{m}), fmt.Sprintf("%v", map[string]Message{"a": m}),
	}
	for i, o := range outs {
		if strings.Contains(o, testPAN) || strings.Contains(o, "3011") {
			t.Errorf("output %d leaks card data: %s", i, o)
		}
		if strings.Contains(o, "40000012") || strings.Contains(o, "34567899") {
			t.Errorf("output %d leaks more than first6/last4: %s", i, o)
		}
	}
	if !strings.Contains(m.String(), "400000******7899") {
		t.Errorf("mask format: %s", m.String())
	}
	if !strings.Contains(buf.String(), `"pan":"400000******7899"`) {
		t.Errorf("slog group missing masked pan: %s", buf.String())
	}
	if m.PAN.Reveal() != testPAN {
		t.Error("Reveal")
	}
}

func TestAllRoundTrip(t *testing.T) {
	for name, m := range fixtures() {
		m := m
		w, err := Encode(&m)
		if err != nil {
			t.Fatal(name, err)
		}
		d, err := Decode(w)
		if err != nil {
			t.Fatal(name, err)
		}
		w2, err := Encode(d)
		if err != nil || !bytes.Equal(w, w2) {
			t.Fatal(name, "re-encode differs")
		}
	}
}

func FuzzDecode(f *testing.F) {
	for name := range fixtures() {
		m := fixtures()[name]
		w, _ := Encode(&m)
		f.Add(w)
	}
	f.Add([]byte{})
	f.Add([]byte("0100"))
	f.Add([]byte("0100FFFFFFFFFFFFFFFF"))
	f.Fuzz(func(t *testing.T, in []byte) {
		m, err := Decode(in)
		if err != nil {
			return
		}
		out, err := Encode(m)
		if err != nil {
			t.Fatalf("decoded message does not encode: %v", err)
		}
		if !bytes.Equal(in, out) {
			t.Fatalf("re-encode differs")
		}
		_ = m.String()
	})
}
