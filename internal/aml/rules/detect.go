package rules

import (
	"fmt"
	"strings"
	"time"
)

// fmtAED renders minor units as "AED 9,500.00".
func fmtAED(minor int64) string {
	whole, frac := minor/aed, minor%aed
	s := fmt.Sprintf("%d", whole)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return fmt.Sprintf("AED %s.%02d", b.String(), frac)
}

func fmtDur(d time.Duration) string {
	if d >= day {
		return fmt.Sprintf("%.1fd", d.Hours()/24)
	}
	return fmt.Sprintf("%.0fmin", d.Minutes())
}

// dropBefore removes entries older than cut, in place.
func dropBefore(s []ref, cut time.Time) []ref {
	k := 0
	for k < len(s) && s[k].ts.Before(cut) {
		k++
	}
	if k == 0 {
		return s
	}
	n := copy(s, s[k:])
	return s[:n]
}

func appendCapped(s []ref, r ref, limit int) []ref {
	if len(s) >= limit {
		copy(s, s[1:])
		s = s[:len(s)-1]
	}
	return append(s, r)
}

func ids(s []ref) []string {
	out := make([]string, len(s))
	for i, r := range s {
		out[i] = r.id
	}
	return out
}

// structuring: MinCount inbound transfers in [lower%*T, T) within Window.
func (e *Engine) structuring(cs *custState, ev *Event) *hit {
	c := e.cfg.Structuring
	if !c.Enabled || ev.Direction != In || ev.Channel != ChannelTransfer {
		return nil
	}
	lower := c.Threshold * int64(c.LowerPercent) / 100
	if ev.AmountMinor < lower || ev.AmountMinor >= c.Threshold {
		return nil
	}
	cs.struc = dropBefore(cs.struc, ev.TS.Add(-c.Window))
	cs.struc = appendCapped(cs.struc, ref{ev.TS, ev.ID, ev.AmountMinor}, e.cfg.MaxWindowEvents)
	if len(cs.struc) < c.MinCount {
		return nil
	}
	return &hit{rule: RuleStructuring, customers: []string{ev.CustomerID}, start: cs.struc[0].ts, end: ev.TS,
		events: ids(cs.struc), reason: fmt.Sprintf("%d inbound transfers between %s and %s (threshold %s) within %s",
			len(cs.struc), fmtAED(lower), fmtAED(c.Threshold-1), fmtAED(c.Threshold), fmtDur(ev.TS.Sub(cs.struc[0].ts)))}
}

// rapidInOut: inbound transfers >= MinInbound, then within Window at least
// OutPercent% of it to one payee created less than NewPayeeAge earlier.
func (e *Engine) rapidInOut(cs *custState, ev *Event) *hit {
	c := e.cfg.RapidInOut
	if !c.Enabled || ev.Channel == ChannelCard {
		return nil
	}
	cut := ev.TS.Add(-c.Window)
	cs.ins = dropBefore(cs.ins, cut)
	k := 0
	for k < len(cs.outs) && cs.outs[k].ts.Before(cut) {
		k++
	}
	cs.outs = cs.outs[:copy(cs.outs, cs.outs[k:])]
	if ev.Direction == In {
		if ev.Channel == ChannelTransfer || (c.IncludePayroll && ev.Channel == ChannelPayroll) {
			cs.ins = appendCapped(cs.ins, ref{ev.TS, ev.ID, ev.AmountMinor}, e.cfg.MaxWindowEvents)
		}
		return nil
	}
	if ev.PayeeID == "" || ev.PayeeCreatedAt.IsZero() {
		return nil
	}
	if age := ev.TS.Sub(ev.PayeeCreatedAt); age < 0 || age >= c.NewPayeeAge {
		return nil
	}
	if len(cs.outs) >= e.cfg.MaxWindowEvents {
		cs.outs = cs.outs[:copy(cs.outs, cs.outs[1:])]
	}
	cs.outs = append(cs.outs, outRef{ref{ev.TS, ev.ID, ev.AmountMinor}, ev.PayeeID})
	var in, out int64
	for _, r := range cs.ins {
		in += r.amt
	}
	evidence := ids(cs.ins)
	start := ev.TS
	if len(cs.ins) > 0 {
		start = cs.ins[0].ts
	}
	for _, o := range cs.outs {
		if o.payee == ev.PayeeID {
			out += o.amt
			evidence = append(evidence, o.id)
		}
	}
	if in < c.MinInbound || out*100 < int64(c.OutPercent)*in {
		return nil
	}
	return &hit{rule: RuleRapidInOut, customers: []string{ev.CustomerID}, start: start, end: ev.TS, events: evidence,
		reason: fmt.Sprintf("%s in, %s (%d%%) out within %s to payee %s created %s earlier",
			fmtAED(in), fmtAED(out), out*100/in, fmtDur(ev.TS.Sub(start)), ev.PayeeID, fmtDur(ev.TS.Sub(ev.PayeeCreatedAt)))}
}

func dayOf(t time.Time) int64 {
	u := t.Unix()
	if u < 0 {
		return -((-u + 86399) / 86400)
	}
	return u / 86400
}

// velocity: events in the rolling Window >= Floor and >= Multiple x the
// customer's own daily baseline over the preceding BaselineDays.
func (e *Engine) velocity(cs *custState, ev *Event) *hit {
	c := e.cfg.Velocity
	if !c.Enabled {
		return nil
	}
	today := dayOf(ev.TS)
	if len(cs.days) == 0 && cs.first == 0 {
		cs.first = today
	}
	if n := len(cs.days); n > 0 && cs.days[n-1].day == today {
		cs.days[n-1].n++
	} else {
		cs.days = append(cs.days, dayCount{today, 1})
	}
	k := 0
	for k < len(cs.days) && cs.days[k].day < today-int64(c.BaselineDays) {
		k++
	}
	cs.days = cs.days[:copy(cs.days, cs.days[k:])]
	cs.recent = dropBefore(cs.recent, ev.TS.Add(-c.Window))
	cs.recent = appendCapped(cs.recent, ref{ev.TS, ev.ID, ev.AmountMinor}, e.cfg.MaxWindowEvents)
	n := len(cs.recent)
	if n < c.Floor {
		return nil
	}
	winDay := dayOf(ev.TS.Add(-c.Window))
	lo := today - int64(c.BaselineDays)
	if cs.first > lo {
		lo = cs.first
	}
	baseline := c.MinBaseline
	if span := winDay - lo; span >= int64(c.MinHistoryDays) {
		var sum int
		for _, d := range cs.days {
			if d.day < winDay {
				sum += d.n
			}
		}
		if b := float64(sum) / float64(span); b > baseline {
			baseline = b
		}
	}
	if float64(n) < c.Multiple*baseline {
		return nil
	}
	return &hit{rule: RuleVelocity, customers: []string{ev.CustomerID}, start: cs.recent[0].ts, end: ev.TS,
		events: ids(cs.recent), reason: fmt.Sprintf("%d events in %s against a baseline of %.1f per day (floor %d, multiple %.0fx)",
			n, fmtDur(c.Window), baseline, c.Floor, c.Multiple)}
}

// dormant: first event after >= Quiet of silence opens an episode; within
// Window, transfers in >= MinInbound and OutPercent% of that out.
func (e *Engine) dormant(cs *custState, ev *Event, prev time.Time) *hit {
	c := e.cfg.Dormant
	if !c.Enabled {
		return nil
	}
	if !prev.IsZero() && ev.TS.Sub(prev) >= c.Quiet {
		cs.ep = &episode{start: ev.TS, end: ev.TS.Add(c.Window)}
	}
	ep := cs.ep
	if ep == nil {
		return nil
	}
	if ev.TS.After(ep.end) {
		cs.ep = nil
		return nil
	}
	if ev.Channel != ChannelTransfer {
		return nil
	}
	if ev.Direction == In {
		ep.in += ev.AmountMinor
	} else {
		ep.out += ev.AmountMinor
	}
	if len(ep.ids) < e.cfg.MaxEvidence {
		ep.ids = append(ep.ids, ev.ID)
	}
	if ev.Direction != Out || ep.in < c.MinInbound || ep.out*100 < int64(c.OutPercent)*ep.in {
		return nil
	}
	return &hit{rule: RuleDormant, customers: []string{ev.CustomerID}, start: ep.start, end: ev.TS,
		events: append([]string(nil), ep.ids...), reason: fmt.Sprintf("reactivated after >= %s quiet: %s in, %s (%d%%) out within %s",
			fmtDur(c.Quiet), fmtAED(ep.in), fmtAED(ep.out), ep.out*100/ep.in, fmtDur(ev.TS.Sub(ep.start)))}
}
