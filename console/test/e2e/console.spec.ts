// Browser test of the console against test/e2e/mock-server.ts.

import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { expect, test, type Page } from "@playwright/test";

const C1 = "0198c000-0000-7000-8000-0000000000c1";
const C2 = "0198c000-0000-7000-8000-0000000000c2";
const P_SLIPPED = "0198d000-0000-7000-8000-0000000000d2";
const EXPIRED_CHANGE = "0198f100-0000-7000-8000-000000000062";
const AL_OPEN = "0198aa00-0000-7000-8000-0000000000e1";
const AL_REVIEW = "0198aa00-0000-7000-8000-0000000000e2";
const AL_ESC_ANALYST = "0198aa00-0000-7000-8000-0000000000e3";
const STR_ANALYST = "0198ab00-0000-7000-8000-0000000000f1";
const STR_CO = "0198ab00-0000-7000-8000-0000000000f2";

interface Stats {
  authRequests: Record<string, string>[];
  tokenGrants: string[];
  logouts: Record<string, string>[];
  apiCalls: { rpc: string; user: string }[];
  exports: { strId: string; sha256: string }[];
}

/** Everything the page logs or is refused, and every URL it requests. */
function watch(page: Page) {
  const problems: string[] = [];
  const consoleLines: string[] = [];
  const urls: string[] = [];
  page.on("console", (m) => {
    consoleLines.push(m.text());
    if (/Content Security Policy|Trusted Type|TrustedHTML|TrustedScript/i.test(m.text())) problems.push(m.text());
  });
  page.on("pageerror", (e) => problems.push(`pageerror: ${e.message}`));
  page.on("request", (r) => urls.push(r.url()));
  return { problems, consoleLines, urls };
}

async function reset(page: Page, settings: { idleTimeoutSeconds?: number; tokenTtlSeconds?: number } = {}) {
  const res = await page.request.post("/__mock/reset", { data: settings });
  expect(res.ok()).toBeTruthy();
}

async function stats(page: Page): Promise<Stats> {
  return (await (await page.request.get("/__mock/stats")).json()) as Stats;
}

async function login(page: Page, user: string) {
  await page.goto("/");
  await page.getByRole("button", { name: "Sign in with Keycloak" }).click();
  await page.waitForURL(/\/realms\/mizan-staff\/protocol\/openid-connect\/auth\?/);
  await page.getByRole("button", { name: user, exact: true }).click();
  await expect(page.locator("#acting-username")).toHaveText(user);
}

async function signOut(page: Page) {
  await page.locator("#sign-out").click();
  await expect(page.locator("#landing-message")).toHaveText("You have signed out.");
}

async function nav(page: Page) {
  return page.locator("nav button").allTextContents();
}

async function lookupCustomer(page: Page, id = C1) {
  await page.locator("nav button[data-route=customers]").click();
  await page.locator("#lookup-customer").fill(id);
  await page.getByRole("button", { name: "Look up" }).click();
  await expect(page.getByRole("heading", { name: "Customer (masked)" })).toBeVisible();
}

test.beforeEach(async ({ page }) => {
  await reset(page);
});

test("login redirects to Keycloak with PKCE S256, then tokens stay out of the URL and storage", async ({ page }) => {
  const w = watch(page);
  const res = await page.goto("/");
  const csp = res?.headers()["content-security-policy"] ?? "";
  expect(csp).toContain("script-src 'self'");
  expect(csp).toContain("require-trusted-types-for 'script'");
  expect(csp).not.toContain("unsafe-inline");

  await page.getByRole("button", { name: "Sign in with Keycloak" }).click();
  await page.waitForURL(/\/protocol\/openid-connect\/auth\?/);
  const auth = new URL(page.url());
  expect(auth.searchParams.get("response_type")).toBe("code");
  expect(auth.searchParams.get("client_id")).toBe("mizan-console");
  expect(auth.searchParams.get("code_challenge_method")).toBe("S256");
  expect(auth.searchParams.get("code_challenge")).toMatch(/^[A-Za-z0-9_-]{43}$/);
  expect(auth.searchParams.get("redirect_uri")).toBe("http://127.0.0.1:4173/");
  expect(auth.searchParams.get("state")).toBeTruthy();

  await page.getByRole("button", { name: "analyst1", exact: true }).click();
  await expect(page.locator("#acting-username")).toHaveText("analyst1");
  await expect(page.locator("#acting-roles")).toHaveText("analyst");
  // The code is gone from the address bar.
  expect(page.url()).not.toContain("code=");
  expect(page.url()).not.toContain("state=");
  // No token in web storage; the pending login values were removed.
  const storage = await page.evaluate(() => ({ local: { ...localStorage }, session: { ...sessionStorage }, cookie: document.cookie }));
  expect(storage.local).toEqual({});
  expect(storage.session).toEqual({});
  expect(storage.cookie).toBe("");
  const s = await stats(page);
  expect(s.tokenGrants).toEqual(["authorization_code"]);

  await lookupCustomer(page);
  await page.screenshot({ path: "test-results/console-customer.png", fullPage: true });
  expect(w.problems).toEqual([]);
  // Ids and personal data never appear in a URL, and nothing is logged.
  for (const u of w.urls) {
    expect(u).not.toContain(C1);
    expect(u).not.toContain("9715");
  }
  expect(w.consoleLines.filter((l) => l.includes("eyJ") || l.includes(C1))).toEqual([]);
});

test("a login reply with a wrong state is refused", async ({ page }) => {
  await page.goto("/?code=abc&state=forged");
  await expect(page.locator("#landing-message")).toContainText("Sign-in failed");
  expect(page.url()).not.toContain("code=");
});

test("role-gated actions are hidden or disabled for each role", async ({ page }) => {
  const w = watch(page);
  // analyst: reads the sanctions queue, decides nothing, no approvals queue, no STR approvals.
  await login(page, "analyst1");
  expect(await nav(page)).toEqual(["Customers", "Screening cases", "Payments", "Ledger", "AML alerts", "STRs"]);
  await page.locator("nav button[data-route=screening]").click();
  await expect(page.locator("#screening-result tbody tr")).toHaveCount(1);
  await expect(page.getByRole("button", { name: /Confirm match/ })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Request dismissal" })).toHaveCount(0);
  await lookupCustomer(page);
  await expect(page.getByRole("heading", { name: /Request a change/ })).toHaveCount(0);
  await signOut(page);

  // operations: no sanctions queue (tipping-off); maker only for its kinds; sees but cannot decide approvals.
  await login(page, "ops1");
  expect(await nav(page)).toEqual(["Customers", "Approvals queue", "Payments", "Ledger"]);
  await lookupCustomer(page);
  expect(await page.locator("#change-kind option").allTextContents()).toEqual(["Limit override", "Tier change", "Contact change"]);
  await page.locator("nav button[data-route=changes]").click();
  await expect(page.locator("#changes-result tbody tr")).toHaveCount(2);
  await expect(page.getByRole("button", { name: "Approve" })).toHaveCount(0);
  await signOut(page);

  // compliance: decides cases, cannot approve its own dismissal request, makes freeze lifts only.
  await login(page, "compliance1");
  expect(await nav(page)).toEqual(["Customers", "Screening cases", "Approvals queue", "Payments", "Ledger", "AML alerts", "STRs"]);
  await page.locator("nav button[data-route=screening]").click();
  await expect(page.getByRole("button", { name: "Confirm match (freeze)" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Yes, freeze now" })).toBeDisabled();
  await page.locator("#screening-state").selectOption({ label: "dismissal requested" });
  await expect(page.getByText("You asked for this dismissal; another person must approve it.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Approve dismissal" })).toHaveCount(0);
  await lookupCustomer(page);
  expect(await page.locator("#change-kind option").allTextContents()).toEqual(["Lift sanctions freeze", "Clear enhanced due diligence"]);
  await signOut(page);

  // a different compliance officer can approve that dismissal.
  await login(page, "compliance2");
  await page.locator("nav button[data-route=screening]").click();
  await page.locator("#screening-state").selectOption({ label: "dismissal requested" });
  await page.getByRole("button", { name: "Approve dismissal" }).click();
  await expect(page.locator("#messages .notice")).toHaveText("Dismissal approved.");
  expect(w.problems).toEqual([]);
});

test("a sanctions freeze lists the customer's payments that may have left (issue #169)", async ({ page }) => {
  const w = watch(page);
  await login(page, "compliance1");
  await page.locator("nav button[data-route=screening]").click();
  // The open case's customer is suspended since the case opened: staff can check before deciding.
  await page.getByRole("button", { name: "Payments to check" }).click();
  await expect(page.locator("#payments-to-check tbody tr")).toHaveCount(1);
  // Confirming shows the list again, for the frozen customer.
  await page.locator("#payments-to-check").evaluate((el) => el.replaceChildren());
  await page.getByRole("button", { name: "Confirm match (freeze)" }).click();
  await page.getByRole("button", { name: "Yes, freeze now" }).click();
  await expect(page.locator("#messages .notice")).toHaveText("Match confirmed. The customer and their accounts are frozen.");
  // Only the payment sent after the case opened: not the voided one, not the one an hour before.
  await expect(page.locator("#payments-to-check tbody tr")).toHaveCount(1);
  await expect(page.locator("#payments-to-check tbody tr")).toContainText(P_SLIPPED);
  await expect(page.locator("#payments-to-check")).toContainText(C2);
  expect(w.problems).toEqual([]);
});

test("maker-checker: operations requests, a supervisor approves; nobody approves their own request", async ({ page }) => {
  const w = watch(page);
  await login(page, "ops1");
  await lookupCustomer(page);
  await page.locator("#change-kind").selectOption({ label: "Contact change" });
  await page.locator("#change-mobile").fill("+971501234567");
  await page.locator("#change-email").fill("new@example.invalid");
  await page.locator("#change-reason").fill("customer_request");
  await page.getByRole("button", { name: "Request change" }).click();
  await expect(page.locator("#messages .notice")).toContainText("A supervisor must approve it.");
  await signOut(page);
  const out = await stats(page);
  expect(out.logouts.at(-1)).toEqual({ client_id: "mizan-console", post_logout_redirect_uri: "http://127.0.0.1:4173/", has_id_token_hint: "yes" });

  // A person holding both roles cannot approve what they requested.
  await login(page, "dual1");
  await lookupCustomer(page);
  await page.locator("#change-kind").selectOption({ label: "Tier change" });
  await page.locator("#change-tier").fill("premium");
  await page.locator("#change-reason").fill("income_verified");
  await page.getByRole("button", { name: "Request change" }).click();
  await expect(page.locator("#messages .notice")).toContainText("A supervisor must approve it.");
  await page.locator("nav button[data-route=changes]").click();
  const own = page.locator("#changes-result tbody tr", { hasText: "tier to premium" }).filter({ hasText: "you" });
  await expect(own).toHaveCount(1);
  await expect(own.getByRole("button", { name: "Approve" })).toHaveCount(0);
  await expect(own).toContainText("You made this request");
  await signOut(page);

  // The supervisor approves the contact change.
  await login(page, "supervisor1");
  await page.locator("nav button[data-route=changes]").click();
  const row = page.locator("#changes-result tbody tr", { hasText: "mobile and email change" });
  await expect(row).toHaveCount(1);
  // The new contact details are not shown in the queue.
  await expect(page.locator("#changes-result")).not.toContainText("+971501234567");
  await row.getByRole("button", { name: "Approve" }).click();
  await expect(page.locator("#messages .notice")).toHaveText("Change approved and applied.");
  await expect(page.locator("#changes-result tbody tr", { hasText: "mobile and email change" })).toHaveCount(0);
  await page.screenshot({ path: "test-results/console-approvals.png", fullPage: true });
  expect(w.problems).toEqual([]);
  for (const u of w.urls) expect(u).not.toContain("971501234567");
});

test("refused server errors surface with their reason", async ({ page }) => {
  await login(page, "supervisor1");
  await page.locator("nav button[data-route=changes]").click();
  const row = page.locator("#changes-result tbody tr", { hasText: EXPIRED_CHANGE });
  await row.getByRole("button", { name: "Approve" }).click();
  const alert = page.locator("#messages [role=alert]");
  await expect(alert).toContainText("Refused (failed_precondition, CHANGE_REQUEST_EXPIRED)");
  await expect(alert).toContainText("This request has expired and can no longer be approved.");
  await expect(alert).toHaveAttribute("data-reason", "CHANGE_REQUEST_EXPIRED");

  // Reject needs a reason code, checked before anything is sent.
  const before = (await stats(page)).apiCalls.length;
  await row.getByRole("button", { name: "Reject" }).click();
  await expect(row.locator("input[name=reject-reason]")).toHaveAttribute("aria-invalid", "true");
  expect((await stats(page)).apiCalls.length).toBe(before);

  // Unknown customer: NOT_FOUND with the backend's reason.
  await page.locator("nav button[data-route=customers]").click();
  await page.locator("#lookup-customer").fill("0198c000-0000-7000-8000-0000000000ff");
  await page.getByRole("button", { name: "Look up" }).click();
  await expect(page.locator("#messages [role=alert]")).toContainText("Refused (not_found, CUSTOMER_NOT_FOUND)");
});

test("an UNAUTHENTICATED reply that a refresh cannot fix ends the session", async ({ page }) => {
  await login(page, "analyst1");
  await page.request.post("/__mock/revoke");
  await page.locator("#lookup-customer").fill(C1);
  await page.getByRole("button", { name: "Look up" }).click();
  await expect(page.locator("#landing-message")).toHaveText("Your session has ended. Sign in again.");
  await expect(page.locator("#acting-username")).toHaveCount(0);
});

test("the access token is refreshed before it expires and the new one is used", async ({ page }) => {
  await reset(page, { tokenTtlSeconds: 62 });
  await login(page, "analyst1");
  await expect.poll(async () => (await stats(page)).tokenGrants, { timeout: 10_000 }).toContain("refresh_token");
  // The mock revoked the first access token on refresh: this call works only with the new one.
  await lookupCustomer(page);
  await expect(page.locator("#messages [role=alert]")).toHaveCount(0);
});

test("idle timeout signs the person out at Keycloak too", async ({ page }) => {
  await reset(page, { idleTimeoutSeconds: 5 });
  await login(page, "analyst1");
  await expect(page.locator("#landing-message")).toHaveText("You were signed out after a period without activity.", { timeout: 15_000 });
  const s = await stats(page);
  expect(s.logouts).toHaveLength(1);
  expect(s.logouts[0]?.["has_id_token_hint"]).toBe("yes");
});

test("attacker-controlled text is shown as text, never run", async ({ page }) => {
  const w = watch(page);
  await login(page, "analyst1");
  await lookupCustomer(page);
  await expect(page.locator("#customer-result")).toContainText("A*** K*** <b>M***</b>");
  await expect(page.locator("#customer-result b")).toHaveCount(0);
  await page.getByRole("button", { name: "Payments for this customer" }).click();
  await expect(page.locator("#payments-result")).toContainText("<script>document.title='pwned'</script>");
  await expect(page.locator("#payments-result img, #payments-result script")).toHaveCount(0);
  expect(await page.title()).toBe("Mizan operations console");
  expect(w.problems).toEqual([]);
});

async function openAlert(page: Page, id: string, filter = "all") {
  await page.locator("nav button[data-route=aml-alerts]").click();
  await page.locator("#aml-alert-filter").selectOption({ label: filter });
  await page.locator("#aml-alerts-result tbody tr", { hasText: id }).getByRole("button", { name: "Open" }).click();
  await expect(page.getByRole("heading", { name: `Alert ${id}` })).toBeVisible();
}

async function openStr(page: Page, id: string, filter = "all") {
  await page.locator("nav button[data-route=aml-str]").click();
  await page.locator("#str-filter").selectOption({ label: filter });
  await page.locator("#aml-str-result tbody tr", { hasText: id }).getByRole("button", { name: "Open" }).click();
  await expect(page.getByRole("heading", { name: `Report ${id}` })).toBeVisible();
}

test("AML roles: operations sees no AML screen, a supervisor sees alerts but no STRs", async ({ page }) => {
  await login(page, "ops1");
  expect(await nav(page)).not.toContain("AML alerts");
  expect(await nav(page)).not.toContain("STRs");
  await signOut(page);
  await login(page, "supervisor1");
  expect(await nav(page)).toContain("AML alerts");
  expect(await nav(page)).not.toContain("STRs");
  await openAlert(page, AL_ESC_ANALYST);
  // No STR panel, no drafting, and no STR call was made for the supervisor.
  await expect(page.getByRole("heading", { name: "Suspicious transaction report" })).toHaveCount(0);
  await expect(page.locator("#str-form")).toHaveCount(0);
  const s = await stats(page);
  expect(s.apiCalls.filter((c) => c.user === "supervisor1" && /Str/.test(c.rpc))).toEqual([]);
});

test("analyst: alert queue, evidence, no agent draft, assign, escalate, draft an STR, sees only own reports", async ({ page }) => {
  const w = watch(page);
  await login(page, "analyst1");
  await page.locator("nav button[data-route=aml-alerts]").click();
  await expect(page.locator("#aml-alerts-result tbody tr")).toHaveCount(2); // open and under review
  await openAlert(page, AL_OPEN, "open");
  await expect(page.locator("#aml-evidence")).toContainText("0198e000-0000-7000-8000-0000000000b1:in");
  await expect(page.locator("#aml-alert")).toContainText("9 cash deposits between 9,000.00 and 9,999.00 AED in 24h");
  await expect(page.locator("#aml-agent-draft")).toHaveAttribute("data-state", "none");
  await expect(page.locator("#aml-agent-draft")).toContainText("No agent draft for this alert.");

  // Close needs a reason, checked before anything is sent.
  const before = (await stats(page)).apiCalls.length;
  await page.getByRole("button", { name: "Close with no action" }).click();
  await expect(page.locator("#aml-close-reason")).toHaveAttribute("aria-invalid", "true");
  expect((await stats(page)).apiCalls.length).toBe(before);

  await page.getByRole("button", { name: "Assign to me" }).click();
  await expect(page.locator("#messages .notice")).toHaveText("Alert assigned to you.");
  await expect(page.locator("#aml-alert")).toContainText("under review");
  await page.getByRole("button", { name: "Escalate to STR drafting" }).click();
  await expect(page.locator("#messages .notice")).toContainText("Alert escalated.");
  await expect(page.locator("#str-form")).toBeVisible();

  // The form checks the narrative before sending.
  await page.getByRole("button", { name: "Draft STR" }).click();
  await expect(page.locator("#str-narrative")).toHaveAttribute("aria-invalid", "true");
  await expect(page.locator("#str-narrative")).toHaveAttribute("maxlength", "3000");
  await page.locator("#str-typology").fill("STRUCTURING");
  await page.locator("#str-narrative").fill("Nine cash deposits of 9,000-9,999 AED within 24h.\nNo business reason on file. <b>bold?</b>");
  await expect(page.locator("#str-narrative-count")).toHaveText(/^\d+ \/ 3000$/);
  await page.getByRole("button", { name: "Draft STR" }).click();
  await expect(page.locator("#messages .notice")).toHaveText("STR drafted. A compliance officer who did not draft it must approve it.");
  await expect(page.locator("#str-form")).toHaveCount(0);

  // The STR screen: own drafts only (not compliance1's), no approve, can withdraw.
  await page.locator("nav button[data-route=aml-str]").click();
  await expect(page.locator("#aml-str-result tbody tr")).toHaveCount(2);
  await expect(page.locator("#aml-str-result")).not.toContainText(STR_CO);
  await openStr(page, STR_ANALYST, "awaiting decision");
  await expect(page.getByRole("button", { name: "Approve report" })).toHaveCount(0);
  await expect(page.getByText("You drafted this report; another compliance officer must decide it.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Withdraw draft" })).toBeVisible();
  await page.screenshot({ path: "test-results/console-aml-analyst.png", fullPage: true });
  expect(w.problems).toEqual([]);
  for (const u of w.urls) {
    expect(u).not.toContain(AL_OPEN);
    expect(u).not.toContain(C1);
  }
});

test("compliance: the drafter is never offered approve; another officer approves and exports the XML as a file", async ({ page }) => {
  const w = watch(page);
  await login(page, "compliance1");
  await openStr(page, STR_CO, "awaiting decision");
  await expect(page.getByRole("button", { name: "Approve report" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Reject report" })).toHaveCount(0);
  await expect(page.getByText("You drafted this report; another compliance officer must decide it.")).toBeVisible();
  // compliance1 sees everyone's reports, including the analyst's.
  await expect(page.locator("#aml-str-result tbody tr", { hasText: STR_ANALYST })).toHaveCount(1);
  await signOut(page);

  await login(page, "compliance2");
  await openStr(page, STR_CO, "awaiting decision");
  // Reject needs a reason, checked before anything is sent.
  const before = (await stats(page)).apiCalls.length;
  await page.getByRole("button", { name: "Reject report" }).click();
  await expect(page.locator("#str-reject-reason")).toHaveAttribute("aria-invalid", "true");
  expect((await stats(page)).apiCalls.length).toBe(before);

  await page.getByRole("button", { name: "Approve report" }).click();
  await expect(page.locator("#messages .notice")).toHaveText("Report approved. Export it to file it.");
  await expect(page.locator("#aml-str")).toContainText("approved");

  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Export goAML XML" }).click();
  const file = await download;
  expect(file.suggestedFilename()).toBe(`str-${STR_CO}.xml`);
  const bytes = readFileSync((await file.path())!);
  const recorded = (await stats(page)).exports.at(-1)!;
  expect(recorded.strId).toBe(STR_CO);
  expect(createHash("sha256").update(bytes).digest("hex")).toBe(recorded.sha256);
  expect(bytes.toString("utf8")).toContain("<report_code>STR</report_code>");
  await expect(page.locator("#messages .notice")).toContainText(`SHA-256 ${recorded.sha256}`);
  await expect(page.locator("#aml-str")).toContainText("exported");
  await expect(page.getByRole("button", { name: "Export again (same file)" })).toBeVisible();
  await page.screenshot({ path: "test-results/console-aml-str.png", fullPage: true });

  expect(w.problems).toEqual([]);
  // Neither the report, its id, nor the alert travel in a URL (the export is a POST body and a blob).
  for (const u of w.urls) {
    expect(u).not.toContain(STR_CO);
    expect(u).not.toMatch(/^blob:.*report/);
  }
});

test("the agent's draft: shown as text, marked stale, and only read", async ({ page }) => {
  const w = watch(page);
  await login(page, "analyst1");
  await openAlert(page, AL_REVIEW, "under review");
  const draft = page.locator("#aml-agent-draft");
  await expect(draft).toHaveAttribute("data-state", "stale");
  await expect(page.locator("#aml-agent-draft-stale")).toContainText("The alert has changed since this draft was written");
  await expect(draft).toContainText("escalate");
  await expect(draft).toContainText("high");
  await expect(draft).toContainText("0.82");
  await expect(draft).toContainText("deepseek/deepseek-flash");
  const points = page.locator("#aml-agent-draft-points li");
  await expect(points).toHaveCount(2);
  await expect(points.nth(0)).toContainText("C1 received 50,000.00 AED");
  await expect(points.nth(1)).toContainText(`<img src=x onerror="document.title='pwned'"><script>document.title='pwned'</script>`);
  await expect(page.locator("#aml-agent-draft img, #aml-agent-draft script")).toHaveCount(0);
  expect(await page.title()).toBe("Mizan operations console");
  // Reading the draft changes nothing: one GetTriageDraft, no alert action.
  const calls = (await stats(page)).apiCalls.filter((c) => c.user === "analyst1").map((c) => c.rpc);
  expect(calls).toContain("GetTriageDraft");
  expect(calls.filter((r) => /AssignAlert|CloseAlert|EscalateAlert/.test(r))).toEqual([]);
  expect(w.problems).toEqual([]);
});

test("a narrative with markup is shown as text and nothing runs", async ({ page }) => {
  const w = watch(page);
  await login(page, "compliance2");
  await openStr(page, STR_ANALYST, "awaiting decision");
  const pre = page.locator("#str-narrative-text");
  await expect(pre).toContainText(`<img src=x onerror="document.title='pwned'"><script>document.title='pwned'</script>`);
  await expect(page.locator("#aml-str img, #aml-str script")).toHaveCount(0);
  expect(await page.title()).toBe("Mizan operations console");
  // A different officer may decide the analyst's draft.
  await expect(page.getByRole("button", { name: "Approve report" })).toBeVisible();
  expect(w.problems).toEqual([]);
});

test("a refusal from the AML service surfaces with its reason", async ({ page }) => {
  await login(page, "analyst1");
  // The alert already has a live STR (the analyst's own draft): closing is refused by the AML service.
  await openAlert(page, AL_ESC_ANALYST, "escalated");
  await page.locator("#aml-close-reason").selectOption({ label: "false positive" });
  await page.getByRole("button", { name: "Close with no action" }).click();
  const alert = page.locator("#messages [role=alert]");
  await expect(alert).toContainText("Refused (failed_precondition, ALERT_HAS_LIVE_STR)");
  await expect(alert).toHaveAttribute("data-reason", "ALERT_HAS_LIVE_STR");
  // The analyst withdraws their draft; then the form to draft again appears.
  await page.locator("#aml-alert").getByRole("button", { name: "Open report" }).click();
  await expect(page.getByRole("heading", { name: `Report ${STR_ANALYST}` })).toBeVisible();
  await page.locator("#str-withdraw-reason").selectOption({ label: "needs rework" });
  await page.getByRole("button", { name: "Withdraw draft" }).click();
  await expect(page.locator("#messages .notice")).toHaveText("Draft withdrawn.");
  await expect(page.locator("#aml-str")).toContainText("withdrawn");
});
