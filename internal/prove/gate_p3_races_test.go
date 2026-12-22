package prove

import (
	"testing"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
)

func TestP3RaceChecksCanFail(t *testing.T) {
	race := func() limitRaceObs {
		return limitRaceObs{sent: 10, internalOK: 4, outboundOK: 4, refused: 2, accepted: 950_00, smallestRefused: 90_00,
			perDay: map[string]int64{"2026-12-22": 950_00}, moved: 950_00}
	}
	for name, c := range map[string]struct {
		mod  func(o *limitRaceObs)
		fail bool
	}{
		"within the limit":      {func(*limitRaceObs) {}, false},
		"over the limit":        {func(o *limitRaceObs) { o.accepted, o.moved, o.perDay["2026-12-22"] = 1_100_00, 1_100_00, 1_100_00 }, true},
		"two days, each within": {func(o *limitRaceObs) { o.accepted, o.moved, o.perDay["2026-12-23"] = 1_050_00, 1_050_00, 100_00 }, false},
		"a hold left":           {func(o *limitRaceObs) { o.pending = 1 }, true},
		"moved more":            {func(o *limitRaceObs) { o.moved++ }, true},
		"another refusal":       {func(o *limitRaceObs) { o.wrongAnswers = []string{"x"} }, true},
		"a refusal that posted": {func(o *limitRaceObs) { o.refusedTxns = 1 }, true},
		"refused too early":     {func(o *limitRaceObs) { o.smallestRefused = 50_00 }, true},
	} {
		o := race()
		c.mod(&o)
		s := &sc{}
		checkLimitRace(s, o)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v: %+v", name, s.failed(), c.fail, s.checks)
		}
	}

	voided := &paymentsv1.Payment{State: paymentsv1.PaymentState_PAYMENT_STATE_VOIDED, RejectReason: "r"}
	ok := settledObs{holds: 1, voids: 1, posted: 1000}
	for name, c := range map[string]struct {
		p    *paymentsv1.Payment
		mod  func(o *settledObs)
		fail bool
	}{
		"not sent":  {voided, func(*settledObs) {}, false},
		"sent":      {voided, func(o *settledObs) { o.railRecords, o.positionMoved = 1, -100 }, true},
		"hold kept": {voided, func(o *settledObs) { o.voids, o.pending = 0, 100 }, true},
		"settled":   {&paymentsv1.Payment{State: paymentsv1.PaymentState_PAYMENT_STATE_SETTLED}, func(*settledObs) {}, true},
	} {
		o := ok
		c.mod(&o)
		s := &sc{}
		checkNotSent(s, "x", c.p, "r", o, 1000)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v: %+v", name, s.failed(), c.fail, s.checks)
		}
	}
}
