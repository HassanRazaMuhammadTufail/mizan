import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { test } from "node:test";
import { NARRATIVE_MAX, NoAgentDrafts, TYPOLOGY_RE, narrativeProblem, sha256Hex, strFileName } from "../../src/api/aml.ts";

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

test("until the triage agent has a read RPC, no alert has a draft", async () => {
  assert.equal(await new NoAgentDrafts().draftFor("any"), null);
});
