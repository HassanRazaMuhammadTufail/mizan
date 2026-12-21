package prove

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cardnet"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
)

func TestPANHits(t *testing.T) {
	pan, err := testPAN()
	if err != nil {
		t.Fatal(err)
	}
	if len(pan) != 16 || !strings.HasPrefix(pan, "400000") || !luhnValid(pan) {
		t.Fatalf("testPAN %s", maskPAN(pan))
	}
	other, _ := testPAN()
	for name, c := range map[string]struct {
		text string
		hit  bool
	}{
		"clean":             {`{"pan_masked":"400000******1234","token":"ctk_00ff"}`, false},
		"known":             {"card " + pan + " declined", true},
		"known as hex":      {`\x` + hex.EncodeToString([]byte("x"+pan)), true},
		"unknown card-like": {"ref " + other, true},
		"maybe Luhn":        {"ref 4000001234567890", luhnValid("4000001234567890")},
		"long digit run":    {"AE070331234567890123456", false},
	} {
		known := []string{pan}
		if got := len(panHits(c.text, known)) > 0; got != c.hit {
			t.Errorf("%s: hit=%v, want %v", name, got, c.hit)
		}
		for _, h := range panHits(c.text, known) {
			if strings.Contains(h, pan) || strings.Contains(h, other) {
				t.Errorf("%s: a hit prints the number", name)
			}
		}
	}
}

func TestCheckDuplicateAnsweredSame(t *testing.T) {
	st := cardnet.Stats{Counters: cardnet.Counters{Applied: map[cardnet.Mode]int{cardnet.ModeDuplicateAuth: 1}}}
	same := []cardnet.MessageRecord{
		{Direction: "from_issuer", MTI: iso8583.MTIAuthResponse, STAN: "1", RRN: "9", ResponseCode: "00", AuthCode: "A1"},
		{Direction: "from_issuer", MTI: iso8583.MTIAuthResponse, STAN: "1", RRN: "9", ResponseCode: "00", AuthCode: "A1"},
	}
	s := &sc{}
	checkDuplicateAnsweredSame(s, st, same)
	if s.failed() {
		t.Fatalf("identical answers failed: %+v", s.checks)
	}
	fresh := append([]cardnet.MessageRecord{}, same...)
	fresh[1].AuthCode = "A2"
	st.Counters.DuplicateMismatch = 1
	if g := control("x", func(cs *sc) { checkDuplicateAnsweredSame(cs, st, fresh) }); !g.Caught {
		t.Fatal("a fresh answer to a duplicate 0100 was not caught")
	}
}
