package prove

import "testing"

// The effectively-once check must pass on a clean apply and fail on a
// double apply, a missing event, a foreign event and an order break.
func TestCheckAppliedOnce(t *testing.T) {
	committed := []committedEvent{{"e1", "a", 1}, {"e2", "a", 2}, {"e3", "b", 1}}
	ok := []appliedEvent{{"e1", "a", 1}, {"e3", "b", 1}, {"e2", "a", 2}}
	for name, c := range map[string]struct {
		applied []appliedEvent
		fail    bool
	}{
		"clean":          {ok, false},
		"applied twice":  {append(append([]appliedEvent{}, ok...), appliedEvent{"e2", "a", 2}), true},
		"missing":        {ok[:2], true},
		"foreign":        {append(append([]appliedEvent{}, ok...), appliedEvent{"e9", "a", 3}), true},
		"wrong sequence": {[]appliedEvent{{"e1", "a", 1}, {"e3", "b", 1}, {"e2", "a", 5}}, true},
		"out of order":   {[]appliedEvent{{"e2", "a", 2}, {"e1", "a", 1}, {"e3", "b", 1}}, true},
	} {
		s := &sc{}
		checkAppliedOnce(s, "x", committed, c.applied)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v: %+v", name, s.failed(), c.fail, s.checks)
		}
	}
}
