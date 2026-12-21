// What the console offers each role. This mirrors the staff API's role table
// (docs/design/staff-api.md, internal/staffapi/policy.go) only to decide what
// to show: hiding a button is a convenience, not a control. The staff API
// refuses any call the person's token does not allow, whatever the console
// shows, and the customers service refuses a maker approving their own change.

import { ChangeKind } from "./gen/mizan/customers/v1/customers_pb.ts";
import type { Role } from "./auth/oidc.ts";

const ALL: Role[] = ["analyst", "compliance-officer", "operations", "supervisor"];

export const PERMISSIONS = {
  readCustomer: ALL,
  listScreeningCases: ["analyst", "compliance-officer", "supervisor"],
  resolveScreeningMatch: ["compliance-officer"],
  approveScreeningDismissal: ["compliance-officer", "supervisor"],
  listCustomerChanges: ["compliance-officer", "operations", "supervisor"],
  decideCustomerChange: ["supervisor"],
  readPayments: ALL,
  readLedger: ALL,
  // AML alerts: not operations (tipping-off).
  amlAlerts: ["analyst", "compliance-officer", "supervisor"],
  decideAlert: ["analyst", "compliance-officer", "supervisor"],
  // STRs (ADR-007: the compliance role). An analyst drafts, and reads and
  // withdraws only the reports they drafted (the staff API filters).
  draftStr: ["analyst", "compliance-officer"],
  readStrs: ["analyst", "compliance-officer"],
  withdrawStr: ["analyst", "compliance-officer"],
  decideStr: ["compliance-officer"],
  exportStr: ["compliance-officer"],
} satisfies Record<string, Role[]>;

export type Permission = keyof typeof PERMISSIONS;

/** Who may request each kind of change (the staff API's MakerRoles). */
export const MAKER_KINDS: ReadonlyMap<ChangeKind, Role[]> = new Map([
  [ChangeKind.LIMIT_OVERRIDE, ["operations"]],
  [ChangeKind.TIER_CHANGE, ["operations"]],
  [ChangeKind.CONTACT_CHANGE, ["operations"]],
  [ChangeKind.FREEZE_LIFT, ["compliance-officer"]],
  [ChangeKind.EDD_CLEAR, ["compliance-officer"]],
]);

export function allowed(roles: readonly Role[], p: Permission): boolean {
  return (PERMISSIONS[p] as readonly Role[]).some((r) => roles.includes(r));
}

export function makerKindsFor(roles: readonly Role[]): ChangeKind[] {
  const out: ChangeKind[] = [];
  for (const [kind, who] of MAKER_KINDS) if (who.some((r) => roles.includes(r))) out.push(kind);
  return out;
}

/** isSelf: is this `user:<id>` actor the signed-in person? */
export function isSelf(actor: string, sub: string): boolean {
  return actor === `user:${sub}`;
}
