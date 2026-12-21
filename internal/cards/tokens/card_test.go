package tokens

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
)

// testPAN returns a Luhn-valid 16-digit number: prefix, zero-padded n, and
// the check digit.
func testPAN(prefix string, n int) string {
	body := fmt.Sprintf("%s%0*d", prefix, 15-len(prefix), n)
	for d := 0; d <= 9; d++ {
		if s := body + string(rune('0'+d)); luhn(s) {
			return s
		}
	}
	panic("unreachable")
}

func TestCheckPAN(t *testing.T) {
	bins := []string{DefaultBIN}
	good := testPAN(DefaultBIN, 2)
	if err := checkPAN(good, bins); err != nil {
		t.Fatalf("%s: %v", iso8583.PAN(good), err)
	}
	badLuhn := good[:15] + string(rune('0'+(int(good[15]-'0')+1)%10))
	for name, c := range map[string]struct {
		pan  string
		want error
	}{
		"not Luhn":          {badLuhn, ErrPAN},
		"too short":         {"40000000000", ErrPAN},
		"too long":          {"40000000000000000000", ErrPAN},
		"letters":           {"4000000000000x02", ErrPAN},
		"spaces":            {"4000 0000 0000 0002", ErrPAN},
		"empty":             {"", ErrPAN},
		"other BIN (Luhn)":  {"4111111111111111", ErrBIN},
		"other BIN, 400001": {testPAN("400001", 7), ErrBIN},
	} {
		if err := checkPAN(c.pan, bins); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
	}
}

func TestErrorsNeverCarryTheNumber(t *testing.T) {
	pan := "4111111111111111"
	for _, err := range []error{checkPAN(pan, []string{DefaultBIN}), checkPAN(pan[:15]+"2", nil), checkExpiry("2813")} {
		if err == nil || strings.Contains(err.Error(), "111111") {
			t.Fatalf("error %v", err)
		}
	}
}

func TestCheckExpiry(t *testing.T) {
	for _, e := range []string{"2801", "2812", "3011"} {
		if err := checkExpiry(e); err != nil {
			t.Errorf("%s: %v", e, err)
		}
	}
	for _, e := range []string{"", "281", "28123", "2800", "2813", "28x1", "12/28"} {
		if err := checkExpiry(e); !errors.Is(err, ErrExpiry) {
			t.Errorf("%q accepted", e)
		}
	}
}

func TestValidBINs(t *testing.T) {
	if b, err := validBINs(nil); err != nil || len(b) != 1 || b[0] != DefaultBIN {
		t.Fatalf("default: %v %v", b, err)
	}
	for _, bad := range []string{"4000", "400000000", "40000a"} {
		if _, err := validBINs([]string{bad}); err == nil {
			t.Errorf("BIN %q accepted", bad)
		}
	}
}

func TestTokensAreRandomAndNotCardNumbers(t *testing.T) {
	seen := map[Token]bool{}
	for i := 0; i < 1000; i++ {
		tok, err := newToken()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseToken(string(tok)); err != nil {
			t.Fatalf("%s does not parse", tok)
		}
		if seen[tok] {
			t.Fatal("duplicate token")
		}
		seen[tok] = true
		if luhn(string(tok)) && digits(string(tok)) {
			t.Fatal("token looks like a card number")
		}
	}
	for _, bad := range []string{"", "ctk_", "ctk_ABCDEF00000000000000000000000000", "4000000000000002", "ctk_" + strings.Repeat("0", 31)} {
		if _, err := ParseToken(bad); !errors.Is(err, ErrToken) {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestPayloadRoundTrip(t *testing.T) {
	pan := testPAN(DefaultBIN, 99)
	c, err := parsePayload(payload(pan, "2811"))
	if err != nil || c.PAN.Reveal() != pan || c.Expiry.Reveal() != "2811" {
		t.Fatalf("%v %v", c, err)
	}
	for _, bad := range []string{"", "=", pan, pan + "=", pan + "=2813", "123=2811"} {
		if _, err := parsePayload([]byte(bad)); err == nil {
			t.Errorf("%d-byte payload accepted", len(bad))
		}
	}
}

// Every way a Card or Masked can be printed shows the masked number only.
func TestRedaction(t *testing.T) {
	pan := testPAN(DefaultBIN, 123456)
	middle := pan[6:12]
	c := Card{PAN: iso8583.PAN(pan), Expiry: iso8583.Expiry("2811")}
	m := Masked{Token: "ctk_00000000000000000000000000000001", First6: pan[:6], Last4: pan[12:], Length: 16}

	var outs []string
	for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		outs = append(outs, fmt.Sprintf(f, c), fmt.Sprintf(f, &c), fmt.Sprintf(f, c.PAN))
	}
	outs = append(outs, c.String(), m.String(), fmt.Sprint(m), fmt.Sprintf("%+v", []Card{c}))
	for _, v := range []any{c, &c, m, map[string]Card{"k": c}} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		outs = append(outs, string(b))
	}
	var buf bytes.Buffer
	for _, h := range []slog.Handler{slog.NewJSONHandler(&buf, nil), slog.NewTextHandler(&buf, nil)} {
		l := slog.New(h)
		l.Info("card", "card", c, "pan", c.PAN, "expiry", c.Expiry, "masked", m, "any", any(c))
		l.Info("group", slog.Group("g", slog.Any("card", c)))
	}
	outs = append(outs, buf.String())
	for _, o := range outs {
		if strings.Contains(o, pan) || strings.Contains(o, middle) || strings.Contains(o, "2811") {
			t.Fatalf("number or expiry printed: %s", o)
		}
	}
	if !strings.Contains(m.String(), "400000******") || c.PAN.Masked() != pan[:6]+"******"+pan[12:] {
		t.Fatalf("masked forms: %s %s", m, c.PAN.Masked())
	}
}

func TestSQLRenders(t *testing.T) {
	s, err := SQL("cards")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"CREATE TABLE cards.card_tokens", "mizan_cards_tokenizer", "mizan_cards_detokenizer", "mizan_cards_app"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{"", "Cards", "cards; DROP", "1cards"} {
		if _, err := SQL(bad); err == nil {
			t.Errorf("schema %q accepted", bad)
		}
	}
}
