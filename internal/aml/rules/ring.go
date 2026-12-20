package rules

import (
	"fmt"
	"sort"
	"time"
)

type edgeKey struct {
	from, to string
	amt      int64
}

type edge struct {
	ts       time.Time
	eventID  string
	customer string // customer owning the receiving account
}

type node struct {
	iban string
	amt  int64
}

// ringGraph holds recent round-amount hops between accounts, keyed by amount
// so that a cycle only ever joins hops of the same amount.
type ringGraph struct {
	edges map[edgeKey]edge
	adj   map[node]map[string]struct{}
	queue []edgeKey
	qts   []time.Time
	head  int
	owner map[string]string // account IBAN -> customer id
}

func newRingGraph() ringGraph {
	return ringGraph{edges: map[edgeKey]edge{}, adj: map[node]map[string]struct{}{}, owner: map[string]string{}}
}

func (g *ringGraph) size() int { return len(g.edges) }

func (g *ringGraph) add(k edgeKey, ed edge) {
	if _, ok := g.edges[k]; !ok {
		n := node{k.from, k.amt}
		if g.adj[n] == nil {
			g.adj[n] = map[string]struct{}{}
		}
		g.adj[n][k.to] = struct{}{}
	}
	g.edges[k] = ed
	g.queue, g.qts = append(g.queue, k), append(g.qts, ed.ts)
}

func (g *ringGraph) remove(k edgeKey) {
	delete(g.edges, k)
	n := node{k.from, k.amt}
	delete(g.adj[n], k.to)
	if len(g.adj[n]) == 0 {
		delete(g.adj, n)
	}
}

// evict drops hops older than cut.
func (g *ringGraph) evict(cut time.Time) {
	for g.head < len(g.queue) && g.qts[g.head].Before(cut) {
		k := g.queue[g.head]
		if ed, ok := g.edges[k]; ok && ed.ts.Equal(g.qts[g.head]) { // not refreshed since
			g.remove(k)
		}
		g.head++
	}
	if g.head > 1024 && g.head*2 > len(g.queue) {
		g.queue = append([]edgeKey(nil), g.queue[g.head:]...)
		g.qts = append([]time.Time(nil), g.qts[g.head:]...)
		g.head = 0
	}
}

// cap enforces the edge limit by dropping the oldest hops.
func (g *ringGraph) capTo(limit int) {
	for len(g.edges) > limit && g.head < len(g.queue) {
		k := g.queue[g.head]
		if ed, ok := g.edges[k]; ok && ed.ts.Equal(g.qts[g.head]) {
			g.remove(k)
		}
		g.head++
	}
}

// path finds a path from src to dst of at most maxLen hops using hops no older
// than cut, preferring the lexicographically smallest next account so the
// result is deterministic. It returns the edge keys in order.
func (g *ringGraph) path(src, dst string, amt int64, cut time.Time, maxLen int) []edgeKey {
	visited := map[string]bool{src: true}
	var out []edgeKey
	var dfs func(cur string, left int) bool
	dfs = func(cur string, left int) bool {
		nexts := make([]string, 0, len(g.adj[node{cur, amt}]))
		for to := range g.adj[node{cur, amt}] {
			nexts = append(nexts, to)
		}
		sort.Strings(nexts)
		for _, to := range nexts {
			k := edgeKey{cur, to, amt}
			if g.edges[k].ts.Before(cut) {
				continue
			}
			if to == dst {
				out = append(out, k)
				return true
			}
			if left > 1 && !visited[to] {
				visited[to] = true
				out = append(out, k)
				if dfs(to, left-1) {
					return true
				}
				out = out[:len(out)-1]
			}
		}
		return false
	}
	if dfs(src, maxLen) {
		return out
	}
	return nil
}

// ringRule feeds an inbound round transfer into the hop graph and looks for a
// cycle it closes.
func (e *Engine) ringRule(ev *Event) *hit {
	c := e.cfg.Ring
	if !c.Enabled {
		return nil
	}
	g := &e.ring
	if ev.AccountIBAN != "" {
		g.owner[ev.AccountIBAN] = ev.CustomerID
	}
	if ev.Direction != In || ev.Channel != ChannelTransfer || ev.AccountIBAN == "" || ev.CounterpartyIBAN == "" ||
		ev.CounterpartyIBAN == ev.AccountIBAN || ev.AmountMinor < c.MinAmount || ev.AmountMinor%c.RoundUnit != 0 {
		return nil
	}
	cut := ev.TS.Add(-c.Window)
	g.evict(cut)
	k := edgeKey{ev.CounterpartyIBAN, ev.AccountIBAN, ev.AmountMinor}
	g.add(k, edge{ev.TS, ev.ID, ev.CustomerID})
	g.capTo(c.MaxEdges)
	back := g.path(ev.AccountIBAN, ev.CounterpartyIBAN, ev.AmountMinor, cut, c.MaxCycle-1)
	if back == nil || len(back)+1 < c.MinCycle {
		return nil
	}
	cycle := append([]edgeKey{k}, back...)
	members := map[string]struct{}{}
	var evidence []string
	start := ev.TS
	for _, ck := range cycle {
		ed := g.edges[ck]
		members[ed.customer] = struct{}{}
		if o, ok := g.owner[ck.from]; ok {
			members[o] = struct{}{}
		} else {
			return nil // a cycle through an account we do not hold
		}
		evidence = append(evidence, ed.eventID)
		if ed.ts.Before(start) {
			start = ed.ts
		}
	}
	cust := make([]string, 0, len(members))
	for m := range members {
		cust = append(cust, m)
	}
	sort.Strings(cust)
	return &hit{rule: RuleRing, customers: cust, start: start, end: ev.TS, events: evidence,
		reason: fmt.Sprintf("%s cycled through %d accounts and back to the origin within %s",
			fmtAED(ev.AmountMinor), len(cycle), fmtDur(ev.TS.Sub(start)))}
}
