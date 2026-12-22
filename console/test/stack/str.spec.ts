// A suspicious transaction report from alert to export, against the real
// stack (make console-e2e): Kong, Keycloak's own login pages, the staff API
// and the AML service. Nothing is mocked. The alert is the structuring alert
// make smoke caused (payments, their outbox, Kafka, the AML service's rules);
// its agent's draft was written by the triage worker on the fake model, which
// is what the stack runs by default. run.sh passes the alert's id and lead
// customer in; make up put compliance1 in the AML service's officer register.
//
// One story, in order:
//   1. ops1 is offered no AML screen and is refused when it asks anyway.
//   2. analyst1 reads the alert, its evidence and the agent's draft, takes
//      it, escalates it and drafts the report; is offered no approval, and
//      is refused when the approve call is sent anyway.
//   3. compliance1 reads the report, approves it and exports the XML; the
//      file is well-formed and is this report. After a reload and a new
//      token the stack still says exported, by the same file.

import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { expect, test, type Page } from "@playwright/test";
import { callStaffApi, login, section, signOut, staffAuth, watch } from "./helpers.ts";

const ALERT = process.env["E2E_ALERT_ID"] ?? "";
const ALERT_CUSTOMER = process.env["E2E_ALERT_CUSTOMER_ID"] ?? "";
// Fixed ids in deploy/keycloak/mizan-staff-realm.json.
const ANALYST1 = "user:0198b000-0000-7000-8000-000000000001";
const UUID = /^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/;
const DENIED = { http: 200, grpcStatus: "7", grpcMessage: "permission denied" }; // 7: PERMISSION_DENIED
const NARRATIVE = "Transfers of 9,000.00 AED in quick succession, each just under 10,000.00.\nNo reason on file. <b>R&D</b>";

function notice(page: Page) {
  return page.locator("#messages .notice");
}

/** The value beside a label in a section's list of facts. */
function fact(page: Page, within: string, label: string) {
  return page.locator(`${within} dt`, { hasText: new RegExp(`^${label}$`) }).locator("xpath=following-sibling::dd[1]");
}

/** Opens a report on the STR screen under a state filter. */
async function openStr(page: Page, id: string, filter: string) {
  await page.locator("nav button[data-route=aml-str]").click();
  await page.locator("#str-filter").selectOption({ label: filter });
  await page.locator("#aml-str-result tbody tr", { hasText: id }).getByRole("button", { name: "Open" }).click();
  await expect(page.getByRole("heading", { name: `Report ${id}` })).toBeVisible();
}

/** What the exported file says, read by the browser's XML parser on a blank page (the console's CSP forbids parsing there). */
async function parseReport(page: Page, xml: string) {
  const blank = await page.context().newPage();
  const out = await blank.evaluate((src) => {
    const d = new DOMParser().parseFromString(src, "application/xml");
    const all = (path: string) => [...d.querySelectorAll(path)].map((e) => e.textContent ?? "");
    return {
      wellFormed: d.querySelector("parsererror") === null,
      root: d.documentElement.nodeName,
      code: all("report > report_code"),
      entity: all("report > rentity_id"),
      reference: all("report > entity_reference"),
      reason: all("report > reason"),
      indicators: all("report > report_indicators > indicator"),
      movements: all("report > transaction > transactionnumber"),
      clients: all("client_number"),
    };
  }, xml);
  await blank.close();
  return out;
}

test("suspicious transaction report: analyst drafts and is refused approval, compliance officer approves and exports", async ({ page }) => {
  expect(ALERT_CUSTOMER, "E2E_ALERT_CUSTOMER_ID (make console-e2e sets it)").toMatch(UUID);
  expect(ALERT, "E2E_ALERT_ID (make console-e2e sets it)").toContain(`structuring:${ALERT_CUSTOMER}:`); // <rule>:<customer>:<first movement>
  const problems = watch(page);
  const nav = page.locator("nav button");

  // 1. Operations: no AML screen, not even by address, and no answer.
  const opsAuth = staffAuth(page);
  await login(page, "ops1", "operations");
  await expect(nav).toHaveText(["Customers", "Approvals queue", "Payments", "Ledger"]);
  for (const route of ["aml-alerts", "aml-str"]) {
    await page.evaluate((r) => (window.location.hash = `#/${r}`), route);
    await expect(page.locator("#view h1")).toHaveText(route === "aml-alerts" ? "AML alerts" : "Suspicious transaction reports");
    await expect(page.locator("#aml-alerts-result, #aml-str-result")).toHaveCount(0);
  }
  await page.locator("nav button[data-route=changes]").click(); // makes a staff API call, so the token is known
  await expect.poll(opsAuth).not.toBe("");
  expect(await callStaffApi(page, opsAuth(), "ListAlerts")).toEqual(DENIED);
  expect(await callStaffApi(page, opsAuth(), "GetAlert", ALERT)).toEqual(DENIED);
  await signOut(page);

  // 2. Analyst: the alert in the queue, its evidence, and the agent's draft.
  const analystAuth = staffAuth(page);
  await login(page, "analyst1", "analyst");
  await expect(nav).toHaveText(["Customers", "Screening cases", "Payments", "Ledger", "AML alerts", "STRs"]);
  await page.locator("nav button[data-route=aml-alerts]").click();
  const queued = page.locator("#aml-alerts-result tbody tr", { hasText: ALERT });
  await expect(queued).toContainText("structuring");
  await expect(queued).toContainText(ALERT_CUSTOMER);
  await expect(queued).toContainText("open");
  await queued.getByRole("button", { name: "Open" }).click();
  await expect(page.getByRole("heading", { name: `Alert ${ALERT}` })).toBeVisible();
  await expect(fact(page, "#aml-alert", "Status")).toHaveText("open");
  const alertReason = (await fact(page, "#aml-alert", "What the rule saw").textContent()) ?? "";
  expect(alertReason).not.toBe("");
  const evidence = await page.locator("#aml-evidence tbody tr").allTextContents();
  expect(evidence.length).toBeGreaterThanOrEqual(5); // make smoke's five transfers
  for (const e of evidence) expect(e).toMatch(/^[0-9a-f-]{36}:in$/);

  const draft = page.locator("#aml-agent-draft");
  await expect(draft).toHaveAttribute("data-state", "draft");
  await expect(fact(page, "#aml-agent-draft", "Model")).toHaveText("fake");
  await expect(fact(page, "#aml-agent-draft", "Recommendation")).toHaveText(/^(close low risk|needs review|escalate)$/);
  const points = page.locator("#aml-agent-draft-points li");
  await expect(points).toHaveCount(1);
  await expect(points).toContainText(`Rule structuring matched ${evidence.length} events`);
  await expect(points).toContainText(evidence[0] ?? "no evidence");
  await expect(points.locator("*")).toHaveCount(0); // text, no markup
  await page.screenshot({ path: "test-results/stack/analyst-alert.png", fullPage: true });

  // Take it, escalate it, draft the report.
  await page.getByRole("button", { name: "Assign to me" }).click();
  await expect(notice(page)).toHaveText("Alert assigned to you.");
  await expect(fact(page, "#aml-alert", "Status")).toHaveText("under review");
  await expect(fact(page, "#aml-alert", "Assigned to")).toHaveText("you");
  await expect(page.locator("#str-form")).toHaveCount(0); // not before it is escalated
  await page.getByRole("button", { name: "Escalate to STR drafting" }).click();
  await expect(notice(page)).toContainText("Alert escalated.");
  await expect(fact(page, "#aml-alert", "Status")).toHaveText("escalated");
  await expect(page.locator("#str-typology")).toHaveValue("STRUCTURING");
  await page.locator("#str-narrative").fill(NARRATIVE);
  await page.getByRole("button", { name: "Draft STR" }).click();
  await expect(notice(page)).toHaveText("STR drafted. A compliance officer who did not draft it must approve it.");
  await expect(page.locator("#str-form")).toHaveCount(0);
  const drafted = section(page, "Suspicious transaction report").locator("tbody tr");
  await expect(drafted).toHaveCount(1);
  await expect(drafted).toContainText("drafted");
  const strId = (await drafted.locator("td").first().textContent()) ?? "";
  expect(strId).toMatch(UUID);

  // The drafter may withdraw the report and is not offered a decision.
  await openStr(page, strId, "awaiting decision");
  await expect(fact(page, "#aml-str", "Drafted by")).toHaveText("you");
  await expect(page.getByText("You drafted this report; another compliance officer must decide it.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Withdraw draft" })).toBeVisible();
  for (const name of ["Approve report", "Reject report", "Export goAML XML"]) {
    await expect(page.getByRole("button", { name })).toHaveCount(0);
  }
  // Negative: approving anyway, with the drafter's own token through Kong, is
  // refused by the staff API's role table, and so is exporting.
  expect(await callStaffApi(page, analystAuth(), "ApproveStr", strId)).toEqual(DENIED);
  expect(await callStaffApi(page, analystAuth(), "ExportStr", strId)).toEqual(DENIED);
  await signOut(page);

  // 3. Compliance officer: the report is still only a draft; read, approve.
  await login(page, "compliance1", "compliance-officer");
  await openStr(page, strId, "awaiting decision");
  await expect(fact(page, "#aml-str", "State")).toHaveText("drafted");
  await expect(fact(page, "#aml-str", "Alert")).toHaveText(ALERT);
  await expect(fact(page, "#aml-str", "Drafted by")).toHaveText(ANALYST1);
  await expect(fact(page, "#aml-str", "Alert's reason when drafted")).toHaveText(alertReason);
  await expect(page.locator("#str-narrative-text")).toHaveText(NARRATIVE, { useInnerText: true });
  const reported = section(page, `Report ${strId}`).locator("tbody tr");
  expect((await reported.allTextContents()).sort()).toEqual([...evidence].sort());
  await expect(section(page, "Exports")).toContainText("Not exported.");
  await expect(page.locator("#str-export")).toHaveCount(0); // not before it is approved
  await page.getByRole("button", { name: "Approve report" }).click();
  await expect(notice(page)).toHaveText("Report approved. Export it to file it.");
  await expect(fact(page, "#aml-str", "State")).toHaveText("approved");
  await expect(fact(page, "#aml-str", "Approved by")).toHaveText("you");

  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Export goAML XML" }).click();
  const file = await download;
  expect(file.suggestedFilename()).toBe(`str-${strId}.xml`);
  const bytes = readFileSync(await file.path());
  const sha256 = createHash("sha256").update(bytes).digest("hex");
  await expect(notice(page)).toContainText(`SHA-256 ${sha256}`);
  const report = await parseReport(page, bytes.toString("utf8"));
  expect(report).toEqual({
    wellFormed: true,
    root: "report",
    code: ["STR"],
    entity: ["1001"], // the demo id in compose.yaml
    reference: [`MZN-STR-${strId}`],
    reason: [`${alertReason}\n${NARRATIVE}`],
    indicators: ["STRUCTURING"],
    movements: expect.any(Array),
    clients: evidence.map(() => ALERT_CUSTOMER),
  });
  expect([...report.movements].sort()).toEqual([...evidence].sort());

  // The backend's state, not the page's: a reload drops the page and its
  // token; Keycloak's session signs compliance1 back in.
  await page.reload();
  await page.getByRole("button", { name: "Sign in with Keycloak" }).click();
  await expect(page.locator("#acting-username")).toHaveText("compliance1");
  await openStr(page, strId, "exported");
  await expect(fact(page, "#aml-str", "State")).toHaveText("exported");
  await expect(fact(page, "#aml-str", "Drafted by")).toHaveText(ANALYST1);
  await expect(fact(page, "#aml-str", "Approved by")).toHaveText("you");
  const exports = section(page, "Exports").locator("tbody tr");
  await expect(exports).toHaveCount(1);
  await expect(exports).toContainText(sha256);
  await expect(exports).toContainText(String(bytes.length));
  await expect(page.getByRole("button", { name: "Approve report" })).toHaveCount(0);
  await page.screenshot({ path: "test-results/stack/compliance-exported.png", fullPage: true });
  await signOut(page);

  expect(problems).toEqual([]);
});
