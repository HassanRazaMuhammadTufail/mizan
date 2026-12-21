package sanctions_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/sanctions"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// The synthetic UN list the customers service's tests use.
func testList(t *testing.T) *sanctions.List {
	t.Helper()
	l, err := sanctions.LoadUNFile(filepath.Join("..", "..", "screening", "testdata", "un_list.xml"),
		screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestScreenName(t *testing.T) {
	l := testList(t)
	if !strings.HasPrefix(l.Version(), "un-") || len(l.Version()) != 15 {
		t.Fatalf("version %q", l.Version())
	}
	for _, c := range []struct {
		name string
		want sanctions.Outcome
	}{
		{"Mohammed Tarvekh Belqadir", sanctions.Match},  // listed, every token
		{"Mohamed Tarvekh Belqadir", sanctions.Match},   // a spelling variant
		{"Mohammed Belqadir", sanctions.Potential},      // one of three tokens missing
		{"Omar Payeename Sample", sanctions.Clear},      // shares only a first name
		{"Fatima Rahmani Customer", sanctions.Clear},
	} {
		r, err := l.ScreenName(c.name)
		if err != nil || r.Outcome != c.want || r.ListVersion != l.Version() {
			t.Errorf("%s: %v %v, want %v", c.name, r.Outcome, err, c.want)
		}
	}
	if _, err := l.ScreenName("!!! --- ..."); !errors.Is(err, sanctions.ErrUnscreenable) {
		t.Fatalf("unscreenable name: %v", err)
	}
}

func TestLoadRefusesBadLists(t *testing.T) {
	if _, err := sanctions.LoadUN([]byte("<CONSOLIDATED_LIST></CONSOLIDATED_LIST>"), screening.DefaultConfig(),
		screening.DefaultLimits()); err == nil {
		t.Fatal("an empty list was loaded")
	}
	if _, err := sanctions.LoadUNFile(filepath.Join(t.TempDir(), "missing.xml"), screening.DefaultConfig(),
		screening.DefaultLimits()); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
}
