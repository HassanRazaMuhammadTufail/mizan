import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { test } from "node:test";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { NARRATIVE_MAX, StaffDrafts, TYPOLOGY_RE, narrativeProblem, sha256Hex, strFileName, toAgentDraft } from "../../src/api/aml.ts";
import { ErrorInfoSchema } from "../../src/gen/google/rpc/error_details_pb.ts";
import { TriageAction, TriageDraftSchema, TriageOutcome, TriagePointSchema, TriageRisk } from "../../src/gen/mizan/aml/v1/aml_pb.ts";

test("narratives follow the AML service's rules", () => {
  assert.equal(narrativeProblem("Nine deposits under the threshold.\n\tTotal 87,300 AED."), null);
  assert.match(narrativeProblem("") ?? "", /required/);
  assert.match(narrativeProblem("   \n") ?? "", /required/);
  assert.equal(narrativeProblem("x".repeat(NARRATIVE_MAX)), null);
  assert.match(narrativeProblem("x".repeat(NARRATIVE_MAX + 1)) ?? "", /longer/);
  // Counted in characters, as the service does: 3000 emoji are fine.
  assert.equal(narrativeProblem("\u{1F600}".repeat(NARRATIVE_MAX)), null);
  assert.match(narrativeProblem("a\rb") ?? "", /control/);
  assert.match(narrativeProblem("a\u0000b") ?? "", /control/);
  // Markup is just text here; the screens render it as text.
  assert.equal(narrativeProblem("<script>alert(1)</script>"), null);
});

test("typology codes", () => {
  assert.ok(TYPOLOGY_RE.test("STRUCTURING"));
  assert.ok(TYPOLOGY_RE.test("RAPID_IN_OUT"));
  assert.ok(!TYPOLOGY_RE.test("structuring"));
  assert.ok(!TYPOLOGY_RE.test("A".repeat(21)));
  assert.ok(!TYPOLOGY_RE.test(""));
});

test("the download is named by the STR id only", () => {
  assert.equal(strFileName("0198ab00-0000-7000-8000-0000000000f1"), "str-0198ab00-0000-7000-8000-0000000000f1.xml");
  assert.equal(strFileName("../../etc/passwd"), "str-etcpasswd.xml");
  assert.equal(strFileName("<>"), "str-report.xml");
});

test("sha256Hex matches node's hash", async () => {
  const data = new TextEncoder().encode("<report/>\n");
  assert.equal(await sha256Hex(data), createHash("sha256").update(data).digest("hex"));
});

const drafted = create(TriageDraftSchema, {
  alertId: "a1", alertVersion: 2, outcome: TriageOutcome.DRAFTED, riskLevel: TriageRisk.MEDIUM,
  recommendedAction: TriageAction.NEEDS_REVIEW, confidence: 0.5,
  rationale: [create(TriagePointSchema, { point: "C1 sent E1.", evidenceEventIds: ["p1:out"] })],
  references: { E1: "p1:out", C1: "c1" }, model: "deepseek/deepseek-flash",
  createdAt: timestampFromDate(new Date("2026-12-21T10:00:00Z")),
});

test("a drafted triage reads as labels, points and sorted references", () => {
  const d = toAgentDraft(drafted, true);
  assert.equal(d.drafted, true);
  assert.equal(d.recommendation, "needs review");
  assert.equal(d.risk, "medium");
  assert.equal(d.confidence, 0.5);
  assert.deepEqual(d.points, [{ text: "C1 sent E1.", evidenceIds: ["p1:out"] }]);
  assert.deepEqual(d.references, [["C1", "c1"], ["E1", "p1:out"]]);
  assert.equal(d.generatedAt?.toISOString(), "2026-12-21T10:00:00.000Z");
  assert.equal(d.stale, true);
});

test("a refused triage carries its code and nothing else", () => {
  const d = toAgentDraft(create(TriageDraftSchema, { alertId: "a1", outcome: TriageOutcome.REFUSED, refusalCode: "unknown_evidence", model: "m" }), false);
  assert.equal(d.drafted, false);
  assert.equal(d.refusalCode, "unknown_evidence");
  assert.deepEqual([d.recommendation, d.risk, d.points, d.references], ["", "", [], []]);
});

const refusal = (code: Code, reason: string) =>
  new ConnectError("refused", code, undefined, [{ desc: ErrorInfoSchema, value: { reason, domain: "aml.mizan" } }]);

test("StaffDrafts: a draft, no draft yet, and a failure that is not hidden", async () => {
  const answer = (f: () => unknown) => new StaffDrafts({ getTriageDraft: async () => f() as never });
  const d = await answer(() => ({ draft: drafted, stale: false })).draftFor("a1");
  assert.equal(d?.recommendation, "needs review");
  assert.equal(await answer(() => { throw refusal(Code.NotFound, "TRIAGE_DRAFT_NOT_FOUND"); }).draftFor("a1"), null);
  // Any other refusal (an unknown alert, no AML role, the service down) is thrown, not shown as "no draft".
  await assert.rejects(answer(() => { throw refusal(Code.NotFound, "ALERT_NOT_FOUND"); }).draftFor("a1"));
  await assert.rejects(answer(() => { throw refusal(Code.PermissionDenied, "RPC_NOT_ALLOWED"); }).draftFor("a1"));
  await assert.rejects(answer(() => { throw new ConnectError("down", Code.Unavailable); }).draftFor("a1"));
});
