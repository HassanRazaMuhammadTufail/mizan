package prove

import (
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
)

// The planted feed raises exactly its labels under the shipped rules, and
// both control variants (a disabled rule, a dropped event) fail the check.
func TestAMLFeedLabels(t *testing.T) {
	f := buildAMLFeed("t1")
	got, err := directRun(f, rules.DefaultConfig(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := &sc{}
	checkTypologies(s, f, got)
	if s.failed() {
		for _, c := range s.checks {
			if !c.OK {
				t.Errorf("%s: %s", c.Name, c.Detail)
			}
		}
	}
	off := rules.DefaultConfig()
	off.Structuring.Enabled = false
	for name, c := range map[string]struct {
		cfg  rules.Config
		drop string
	}{
		"structuring disabled":       {off, ""},
		"rapid in-out event dropped": {rules.DefaultConfig(), f.plantPayment(rules.RuleRapidInOut)},
	} {
		got, err := directRun(f, c.cfg, c.drop)
		if err != nil {
			t.Fatal(err)
		}
		s := &sc{}
		checkTypologies(s, f, got)
		if !s.failed() {
			t.Errorf("%s: the typology check passed", name)
		}
	}
}

func TestCheckFourEyes(t *testing.T) {
	s := &sc{}
	checkFourEyes(s, fourEyesObs{selfReason: "SEPARATION_OF_DUTIES", stateAfterSelf: "drafted", draftedBy: "user:a", approvedBy: "user:b"})
	if s.failed() {
		t.Fatalf("%+v", s.checks)
	}
	s = &sc{}
	checkFourEyes(s, fourEyesObs{stateAfterSelf: "approved", draftedBy: "user:a", approvedBy: "user:a"})
	if !s.failed() {
		t.Fatal("approval by the drafter passed")
	}
}

func TestCheckRoleMatrix(t *testing.T) {
	obs := map[string]map[string]bool{}
	for rpc, roles := range expectedStaffRoles {
		obs[rpc] = map[string]bool{}
		for _, r := range roles {
			obs[rpc][r] = true
		}
	}
	s := &sc{}
	checkRoleMatrix(s, obs)
	if s.failed() {
		t.Fatalf("%+v", s.checks)
	}
	obs["ApproveCustomerChange"]["analyst"] = true
	s = &sc{}
	checkRoleMatrix(s, obs)
	if !s.failed() {
		t.Fatal("analyst approving passed")
	}
}
