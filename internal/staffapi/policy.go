package staffapi

import (
	"slices"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	staffv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/staff/v1"
)

// Realm roles of mizan-staff (deploy/keycloak/mizan-staff-realm.json).
const (
	Analyst    = "analyst"
	Compliance = "compliance-officer"
	Operations = "operations"
	Supervisor = "supervisor"
)

// RolePolicy maps a full gRPC method name to the realm roles that may call
// it. Deny by default: a method with no row, or a person with none of the
// row's roles, is refused with PERMISSION_DENIED before any backend is
// called.
type RolePolicy map[string][]string

// Granting returns the roles in held that the method's row allows, in the
// row's order. Empty means refused.
func (p RolePolicy) Granting(method string, held []string) []string {
	var out []string
	for _, r := range p[method] {
		if slices.Contains(held, r) {
			out = append(out, r)
		}
	}
	return out
}

// StaffPolicy is the role table (docs/design/staff-api.md, "Role table"):
//
//	RPC                        analyst  compliance  operations  supervisor
//	GetCustomer                   x         x           x           x
//	GetKycStatus                  x         x           x           x
//	GetCustomerLimits             x         x           x           x
//	ListScreeningCases            x         x           -           x
//	ResolveScreeningMatch         -         x           -           -
//	ApproveScreeningDismissal     -         x           -           x
//	RequestCustomerChange         -         x*          x*          -
//	ApproveCustomerChange         -         -           -           x
//	RejectCustomerChange          -         -           -           x
//	ListCustomerChanges           -         x           x           x
//	GetPayment                    x         x           x           x
//	ListPayments                  x         x           x           x
//	GetAccount                    x         x           x           x
//	ListEntries                   x         x           x           x
//	ListAlerts                    x         x           -           x
//	GetAlert                      x         x           -           x
//	AssignAlert                   x         x           -           x
//	CloseAlert                    x         x           -           x
//	EscalateAlert                 x         x           -           x
//	GetTriageDraft                x         x           -           x
//	DraftStr                      x         x           -           -
//	GetStr                        x+        x           -           -
//	ListStrs                      x+        x           -           -
//	ApproveStr                    -         x           -           -
//	RejectStr                     -         x           -           -
//	WithdrawStr                   x         x           -           -
//	ExportStr                     -         x           -           -
//
// * by kind, MakerRoles: operations makes limit, tier and contact changes;
// compliance makes freeze lifts and EDD clears. Approval is the
// supervisor's alone, so every change needs two people in two roles (the
// customers service separately refuses the maker as checker).
//
// + only the STRs the person drafted (StrReaders): ADR-007 keeps STRs to the
// compliance role; an analyst sees their own draft and nothing else.
//
// Operations has no AML row at all (tipping-off: it talks to customers and
// has no AML decision to make). STR decisions and the export are the
// compliance officer's alone; the AML service separately refuses the
// drafter (SEPARATION_OF_DUTIES) and anyone not in its compliance officer
// register (NOT_COMPLIANCE_OFFICER), so the check is made twice.
//
// Adding an RPC to the contract means adding a row here:
// TestPolicyCoversEveryRPC fails until it is there.
func StaffPolicy() RolePolicy {
	all := []string{Analyst, Compliance, Operations, Supervisor}
	return RolePolicy{
		staffv1.StaffService_GetCustomer_FullMethodName:       all,
		staffv1.StaffService_GetKycStatus_FullMethodName:      all,
		staffv1.StaffService_GetCustomerLimits_FullMethodName: all,

		// The sanctions queue: not operations (tipping-off risk; they have
		// no decision to make on it).
		staffv1.StaffService_ListScreeningCases_FullMethodName:        {Analyst, Compliance, Supervisor},
		staffv1.StaffService_ResolveScreeningMatch_FullMethodName:     {Compliance},
		staffv1.StaffService_ApproveScreeningDismissal_FullMethodName: {Compliance, Supervisor},

		staffv1.StaffService_RequestCustomerChange_FullMethodName: {Compliance, Operations},
		staffv1.StaffService_ApproveCustomerChange_FullMethodName: {Supervisor},
		staffv1.StaffService_RejectCustomerChange_FullMethodName:  {Supervisor},
		staffv1.StaffService_ListCustomerChanges_FullMethodName:   {Compliance, Operations, Supervisor},

		staffv1.StaffService_GetPayment_FullMethodName:   all,
		staffv1.StaffService_ListPayments_FullMethodName: all,
		staffv1.StaffService_GetAccount_FullMethodName:   all,
		staffv1.StaffService_ListEntries_FullMethodName:  all,

		// AML alerts: not operations (tipping-off).
		staffv1.StaffService_ListAlerts_FullMethodName:     {Analyst, Compliance, Supervisor},
		staffv1.StaffService_GetAlert_FullMethodName:       {Analyst, Compliance, Supervisor},
		staffv1.StaffService_GetTriageDraft_FullMethodName: {Analyst, Compliance, Supervisor},
		staffv1.StaffService_AssignAlert_FullMethodName:    {Analyst, Compliance, Supervisor},
		staffv1.StaffService_CloseAlert_FullMethodName:     {Analyst, Compliance, Supervisor},
		staffv1.StaffService_EscalateAlert_FullMethodName:  {Analyst, Compliance, Supervisor},

		// STRs: the compliance role, and analysts for their own drafts.
		staffv1.StaffService_DraftStr_FullMethodName:    {Analyst, Compliance},
		staffv1.StaffService_GetStr_FullMethodName:      {Analyst, Compliance},
		staffv1.StaffService_ListStrs_FullMethodName:    {Analyst, Compliance},
		staffv1.StaffService_ApproveStr_FullMethodName:  {Compliance},
		staffv1.StaffService_RejectStr_FullMethodName:   {Compliance},
		staffv1.StaffService_WithdrawStr_FullMethodName: {Analyst, Compliance},
		staffv1.StaffService_ExportStr_FullMethodName:   {Compliance},
	}
}

// StrReaders may read every STR case. Anyone else the role table lets call
// GetStr or ListStrs sees only the cases they drafted themselves.
func StrReaders() []string {
	return []string{Compliance}
}

// MakerRoles is who may request each kind of customer change. A kind with
// no row (UNSPECIFIED) is refused.
func MakerRoles() map[customersv1.ChangeKind][]string {
	return map[customersv1.ChangeKind][]string{
		customersv1.ChangeKind_CHANGE_KIND_LIMIT_OVERRIDE: {Operations},
		customersv1.ChangeKind_CHANGE_KIND_TIER_CHANGE:    {Operations},
		customersv1.ChangeKind_CHANGE_KIND_CONTACT_CHANGE: {Operations},
		customersv1.ChangeKind_CHANGE_KIND_FREEZE_LIFT:    {Compliance},
		customersv1.ChangeKind_CHANGE_KIND_EDD_CLEAR:      {Compliance},
	}
}
