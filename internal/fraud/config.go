package fraud

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Rule ids, in evaluation order.
const (
	RuleNewPayeeCap     = "new_payee_cap"
	RuleNewPayeeAmount  = "new_payee_amount"
	RuleCoolingOffFirst = "cooling_off_first_use"
	RuleVelocity        = "velocity"
	RuleNearLimit       = "near_limit_repeat"
	RuleNewDevice       = "new_device"
	RuleGeoJump         = "geo_jump"
	RuleDormantDrain    = "dormant_drain"
)

// RuleIDs lists every rule in evaluation order (the order of Decision.Reasons).
var RuleIDs = []string{
	RuleNewPayeeCap, RuleNewPayeeAmount, RuleCoolingOffFirst, RuleVelocity,
	RuleNearLimit, RuleNewDevice, RuleGeoJump, RuleDormantDrain,
}

// Reason codes.
const (
	CodeNewPayeeCap     = "FRAUD_NEW_PAYEE_CAP"
	CodeNewPayeeAmount  = "FRAUD_NEW_PAYEE_AMOUNT"
	CodeCoolingOffFirst = "FRAUD_COOLING_OFF_FIRST_USE"
	CodeVelocityStepUp  = "FRAUD_VELOCITY"
	CodeVelocityReview  = "FRAUD_VELOCITY_HIGH"
	CodeNearLimit       = "FRAUD_NEAR_LIMIT_REPEAT"
	CodeNewDevice       = "FRAUD_NEW_DEVICE"
	CodeGeoJump         = "FRAUD_GEO_JUMP"
	CodeDormantDrain    = "FRAUD_DORMANT_DRAIN"
)

const (
	day = 24 * time.Hour
	aed = int64(100) // minor units per dirham
)

// NewPayeeCapConfig configures the rule: the plan's "24h cap on new payees". The sum of outbound
// payments to payees younger than Age, this one included, may not exceed Cap.
// Rationale: authorised push payment scams and account takeover both pay a
// payee added minutes before; capping what can leave to fresh payees bounds
// the loss while the customer (or the bank) has time to notice. Block, not
// review: the customer can pay the rest once the payee is Age old.
type NewPayeeCapConfig struct {
	Enabled bool
	Age     time.Duration
	Cap     int64
}

// NewPayeeAmountConfig configures the rule: the first payment to a payee younger than Age is
// MinAmount or more. StepUp: a confirmed customer is a legitimate one far more
// often than not (rent to a new landlord), but a stolen session usually cannot
// pass the second factor.
type NewPayeeAmountConfig struct {
	Enabled   bool
	Age       time.Duration
	MinAmount int64
}

// CoolingOffFirstConfig configures the rule: the first payment to a payee comes within Within of
// the end of its cooling-off and is MinAmount or more. Rationale: a scammer
// coaching a victim, or a script, pays the moment the payee becomes payable;
// people paying a real new payee rarely sit watching the cooling-off end.
type CoolingOffFirstConfig struct {
	Enabled   bool
	Within    time.Duration
	MinAmount int64
}

// VelocityConfig configures the rule: the plan's "velocity rule". Outbound payments in Window,
// this one included: StepUpCount or more, totalling StepUpTotal or more, steps
// up; ReviewCount or more holds for review whatever the total. Rationale: a
// mule or a takeover empties an account in a burst; a customer paying bills
// does a handful of small ones, and stepping those up is friction with little
// loss to prevent (StepUpTotal was added after the tuning run, see the design doc).
type VelocityConfig struct {
	Enabled     bool
	Window      time.Duration
	StepUpCount int
	StepUpTotal int64
	ReviewCount int
}

// NearLimitConfig configures the rule: count or more outbound payments in Window, this one
// included, each at least Percent% of the single-payment limit. Rationale:
// probing or splitting just under the limit. Review.
type NearLimitConfig struct {
	Enabled bool
	Percent int
	Count   int
	Window  time.Duration
}

// NewDeviceConfig configures the rule: the device was first seen less than Age ago and the
// payment is MinAmount or more. StepUp.
type NewDeviceConfig struct {
	Enabled   bool
	Age       time.Duration
	MinAmount int64
}

// GeoJumpConfig configures the rule: the request's country differs from the previous session's,
// which was less than Within ago, and the payment is MinAmount or more.
// Rationale: no one travels between countries in under an hour; a session
// from abroad that close to one at home is a second party. Review.
type GeoJumpConfig struct {
	Enabled   bool
	Within    time.Duration
	MinAmount int64
}

// DormantDrainConfig configures the rule: the account had no activity for at least Quiet before
// the last Window (it woke up inside Window, now included), and this payment
// takes at least Percent% of the balance and MinAmount or more. Rationale:
// dormant accounts are taken over or sold and emptied once. Review.
type DormantDrainConfig struct {
	Enabled   bool
	Quiet     time.Duration
	Window    time.Duration
	Percent   int
	MinAmount int64
}

// Config holds every threshold. Zero is not a usable value: start from
// DefaultConfig.
type Config struct {
	NewPayeeCap     NewPayeeCapConfig
	NewPayeeAmount  NewPayeeAmountConfig
	CoolingOffFirst CoolingOffFirstConfig
	Velocity        VelocityConfig
	NearLimit       NearLimitConfig
	NewDevice       NewDeviceConfig
	GeoJump         GeoJumpConfig
	DormantDrain    DormantDrainConfig
	// EscalateStepUps: this many distinct StepUp reasons on one payment raise
	// the outcome to Review. 0 disables escalation.
	EscalateStepUps int
	// MaxHistory caps the activities read per decision; more is an error
	// (fail closed), never a silent truncation.
	MaxHistory int
}

// DefaultConfig returns thresholds chosen from the rationale above before the
// synthetic evaluation was run (see docs/design/fraud-rules.md). Amounts are
// AED minor units.
func DefaultConfig() Config {
	return Config{
		NewPayeeCap:     NewPayeeCapConfig{Enabled: true, Age: day, Cap: 10000 * aed},
		NewPayeeAmount:  NewPayeeAmountConfig{Enabled: true, Age: 7 * day, MinAmount: 3000 * aed},
		CoolingOffFirst: CoolingOffFirstConfig{Enabled: true, Within: 15 * time.Minute, MinAmount: 1000 * aed},
		Velocity:        VelocityConfig{Enabled: true, Window: time.Hour, StepUpCount: 5, StepUpTotal: 3000 * aed, ReviewCount: 8},
		NearLimit:       NearLimitConfig{Enabled: true, Percent: 90, Count: 3, Window: day},
		NewDevice:       NewDeviceConfig{Enabled: true, Age: day, MinAmount: 1000 * aed},
		GeoJump:         GeoJumpConfig{Enabled: true, Within: 2 * time.Hour, MinAmount: 500 * aed},
		DormantDrain:    DormantDrainConfig{Enabled: true, Quiet: 90 * day, Window: 7 * day, Percent: 70, MinAmount: 2000 * aed},
		EscalateStepUps: 2,
		MaxHistory:      2000,
	}
}

// Validate rejects thresholds that cannot work.
func (c Config) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.NewPayeeCap.Age <= 0 || c.NewPayeeCap.Cap <= 0 {
		bad("new_payee_cap: need age>0, cap>0")
	}
	if c.NewPayeeAmount.Age <= 0 || c.NewPayeeAmount.MinAmount <= 0 {
		bad("new_payee_amount: need age>0, min_amount>0")
	}
	if c.CoolingOffFirst.Within <= 0 || c.CoolingOffFirst.MinAmount <= 0 {
		bad("cooling_off_first_use: need within>0, min_amount>0")
	}
	v := c.Velocity
	if v.Window <= 0 || v.StepUpCount < 2 || v.ReviewCount <= v.StepUpCount || v.StepUpTotal < 0 {
		bad("velocity: need window>0, step_up_count>=2, review_count>step_up_count, step_up_total>=0")
	}
	n := c.NearLimit
	if n.Percent <= 0 || n.Percent > 100 || n.Count < 2 || n.Window <= 0 {
		bad("near_limit_repeat: need 0<percent<=100, count>=2, window>0")
	}
	if c.NewDevice.Age <= 0 || c.NewDevice.MinAmount <= 0 {
		bad("new_device: need age>0, min_amount>0")
	}
	if c.GeoJump.Within <= 0 || c.GeoJump.MinAmount <= 0 {
		bad("geo_jump: need within>0, min_amount>0")
	}
	d := c.DormantDrain
	if d.Quiet <= 0 || d.Window <= 0 || d.Window >= d.Quiet || d.Percent <= 0 || d.Percent > 100 || d.MinAmount <= 0 {
		bad("dormant_drain: need quiet>window>0, 0<percent<=100, min_amount>0")
	}
	if c.EscalateStepUps < 0 || c.EscalateStepUps == 1 {
		bad("escalate_step_ups: need 0 (off) or >=2")
	}
	if c.MaxHistory < c.Velocity.ReviewCount || c.MaxHistory < c.NearLimit.Count {
		bad("max_history must hold at least the velocity review count and the near-limit count")
	}
	return errors.Join(errs...)
}

// lookback is how far back the rules read Since (the dormant rule reads
// LastBefore separately).
func (c Config) lookback() time.Duration {
	lb := time.Duration(0)
	for _, w := range []time.Duration{c.NewPayeeCap.Age, c.Velocity.Window, c.NearLimit.Window, c.DormantDrain.Window} {
		if w > lb {
			lb = w
		}
	}
	return lb
}

// Version is a short stable fingerprint of the thresholds.
func (c Config) Version() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%+v", c))
	return hex.EncodeToString(sum[:6])
}
