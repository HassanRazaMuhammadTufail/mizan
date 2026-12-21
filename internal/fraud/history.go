package fraud

import (
	"context"
	"sort"
	"sync"
	"time"
)

// MemoryHistory is an in-memory History for tests, the simulator and the
// synthetic evaluation. Production reads payments' tables instead.
type MemoryHistory struct {
	mu sync.RWMutex
	m  map[string][]Activity // per customer, sorted by At
}

var _ History = (*MemoryHistory)(nil)

// NewMemoryHistory returns an empty history.
func NewMemoryHistory() *MemoryHistory { return &MemoryHistory{m: map[string][]Activity{}} }

// Add records one activity.
func (h *MemoryHistory) Add(customerID string, a Activity) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.m[customerID]
	i := sort.Search(len(s), func(i int) bool { return s[i].At.After(a.At) })
	s = append(s, Activity{})
	copy(s[i+1:], s[i:])
	s[i] = a
	h.m[customerID] = s
}

// Since implements History.
func (h *MemoryHistory) Since(_ context.Context, customerID string, since, before time.Time) ([]Activity, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s := h.m[customerID]
	lo := sort.Search(len(s), func(i int) bool { return !s[i].At.Before(since) })
	hi := sort.Search(len(s), func(i int) bool { return !s[i].At.Before(before) })
	if lo >= hi {
		return nil, nil
	}
	return append([]Activity(nil), s[lo:hi]...), nil
}

// LastBefore implements History.
func (h *MemoryHistory) LastBefore(_ context.Context, customerID string, t time.Time) (time.Time, bool, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s := h.m[customerID]
	i := sort.Search(len(s), func(i int) bool { return !s[i].At.Before(t) })
	if i == 0 {
		return time.Time{}, false, nil
	}
	return s[i-1].At, true, nil
}
