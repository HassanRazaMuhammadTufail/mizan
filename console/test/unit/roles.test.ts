import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { test } from "node:test";
import { ChangeKind } from "../../src/gen/mizan/customers/v1/customers_pb.ts";
import { allowed, isSelf, makerKindsFor, PERMISSIONS } from "../../src/roles.ts";

test("the console's table matches the staff API's role table", (t) => {
  // Compared with internal/staffapi/policy.go when the repository is there
  // (not inside the console's Docker build).
  const path = join(process.cwd(), "..", "internal", "staffapi", "policy.go");
  if (!existsSync(path)) return t.skip("internal/staffapi/policy.go not present");
  const go = readFileSync(path, "utf8");
  const roleConst: Record<string, string> = { Analyst: "analyst", Compliance: "compliance-officer", Operations: "operations", Supervisor: "supervisor" };
  const rows = new Map<string, string[]>();
  const allRoles = ["analyst", "compliance-officer", "operations", "supervisor"];
  for (const m of go.matchAll(/StaffService_(\w+)_FullMethodName:\s*([^\n]+?),?\n/g)) {
    const rhs = m[2]!.trim().replace(/,$/, "");
    const roles = rhs === "all" ? allRoles : [...rhs.matchAll(/\b(Analyst|Compliance|Operations|Supervisor)\b/g)].map((x) => roleConst[x[1]!]!);
    rows.set(m[1]!, roles.sort());
  }
  assert.ok(rows.size >= 26, `parsed ${rows.size} rows`);
  const map: Record<string, keyof typeof PERMISSIONS> = {
    GetCustomer: "readCustomer",
    ListScreeningCases: "listScreeningCases",
    ResolveScreeningMatch: "resolveScreeningMatch",
    ApproveScreeningDismissal: "approveScreeningDismissal",
    ListCustomerChanges: "listCustomerChanges",
    ApproveCustomerChange: "decideCustomerChange",
    RejectCustomerChange: "decideCustomerChange",
    GetPayment: "readPayments",
    ListEntries: "readLedger",
    ListAlerts: "amlAlerts",
    GetAlert: "amlAlerts",
    AssignAlert: "decideAlert",
    CloseAlert: "decideAlert",
    EscalateAlert: "decideAlert",
    DraftStr: "draftStr",
    GetStr: "readStrs",
    ListStrs: "readStrs",
    ApproveStr: "decideStr",
    RejectStr: "decideStr",
    WithdrawStr: "withdrawStr",
    ExportStr: "exportStr",
  };
  for (const [rpc, perm] of Object.entries(map)) {
    assert.deepEqual([...PERMISSIONS[perm]].sort(), rows.get(rpc), rpc);
  }
});

test("maker kinds follow MakerRoles", () => {
  assert.deepEqual(makerKindsFor(["operations"]), [ChangeKind.LIMIT_OVERRIDE, ChangeKind.TIER_CHANGE, ChangeKind.CONTACT_CHANGE]);
  assert.deepEqual(makerKindsFor(["compliance-officer"]), [ChangeKind.FREEZE_LIFT, ChangeKind.EDD_CLEAR]);
  assert.deepEqual(makerKindsFor(["supervisor"]), []);
  assert.deepEqual(makerKindsFor(["analyst"]), []);
});

test("allowed and isSelf", () => {
  assert.equal(allowed(["operations"], "listScreeningCases"), false);
  assert.equal(allowed(["supervisor"], "decideCustomerChange"), true);
  assert.equal(allowed([], "readCustomer"), false);
  assert.equal(allowed(["analyst"], "decideStr"), false);
  assert.equal(allowed(["analyst"], "draftStr"), true);
  assert.equal(allowed(["operations"], "amlAlerts"), false);
  assert.equal(allowed(["supervisor"], "readStrs"), false);
  assert.equal(isSelf("user:abc", "abc"), true);
  assert.equal(isSelf("user:abcd", "abc"), false);
  assert.equal(isSelf("abc", "abc"), false);
});
