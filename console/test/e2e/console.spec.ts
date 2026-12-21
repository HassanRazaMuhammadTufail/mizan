// Browser test of the console against test/e2e/mock-server.ts.

import { expect, test, type Page } from "@playwright/test";

const C1 = "0198c000-0000-7000-8000-0000000000c1";
const EXPIRED_CHANGE = "0198f100-0000-7000-8000-000000000062";

interface Stats {
  authRequests: Record<string, string>[];
  tokenGrants: string[];
  logouts: Record<string, string>[];
  apiCalls: { rpc: string; user: string }[];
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
  expect(await nav(page)).toEqual(["Customers", "Screening cases", "Payments", "Ledger", "AML alerts"]);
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
  expect(await nav(page)).toEqual(["Customers", "Screening cases", "Approvals queue", "Payments", "Ledger", "AML alerts", "STR approvals"]);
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

test("AML alert queue, case view and STR approvals show NOT BUILT, never data", async ({ page }) => {
  await login(page, "compliance1");
  await page.locator("nav button[data-route=aml-alerts]").click();
  await expect(page.locator("[data-state=not-built]")).toContainText("NOT BUILT: AML service API not exposed through the staff API yet");
  await expect(page.locator("#view table")).toHaveCount(0);
  await page.locator("nav button[data-route=aml-str]").click();
  await expect(page.locator("[data-state=not-built]")).toContainText("NOT BUILT");
  await expect(page.getByRole("button", { name: "Approve report" })).toHaveCount(0);
  await page.screenshot({ path: "test-results/console-aml-not-built.png", fullPage: true });
  const s = await stats(page);
  expect(s.apiCalls.filter((c) => /aml|str/i.test(c.rpc))).toEqual([]);
});
