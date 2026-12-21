// The console's main staff path against the real stack (make console-e2e):
// Kong, Keycloak's own login pages, the staff API, customers, payments and
// the ledger. Nothing is mocked. The customer is the first one make smoke
// created (KYC verified, funded, an internal transfer and an outbound
// payment), passed in as E2E_CUSTOMER_ID.
//
// One story, in order, because each person signs in once (Keycloak refuses a
// TOTP code used twice):
//   1. ops1 (maker) requests a limit override for the customer.
//   2. analyst1 finds the customer, sees accounts and payments, is offered
//      no approval, and is refused when the approve call is sent anyway.
//   3. supervisor1 (checker) sees the request still pending and approves it;
//      the customer's limits show the override.

import { createHmac } from "node:crypto";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { expect, test, type Page } from "@playwright/test";

const CUSTOMER = process.env["E2E_CUSTOMER_ID"] ?? "";
const SECRETS = process.env["E2E_SECRETS"] ?? "/secrets";
const KEYCLOAK = "https://localhost:8543/realms/mizan-staff";

function secret(user: string, what: "password" | "totp"): string {
  return readFileSync(join(SECRETS, `keycloak_${user}_${what}`), "utf8").split("\n")[0] ?? "";
}

/** RFC 6238 (SHA-1, 6 digits, 30 s); Keycloak's key is the seed string's bytes. */
function totp(seed: string, now = Date.now()): string {
  const counter = Buffer.alloc(8);
  counter.writeBigUInt64BE(BigInt(Math.floor(now / 1000 / 30)));
  const mac = createHmac("sha1", Buffer.from(seed, "utf8")).update(counter).digest();
  const off = (mac[mac.length - 1] ?? 0) & 0xf;
  return String((mac.readUInt32BE(off) & 0x7fffffff) % 1_000_000).padStart(6, "0");
}

/** Problems the page reports: CSP or Trusted Types violations, uncaught errors. */
function watch(page: Page): string[] {
  const problems: string[] = [];
  page.on("console", (m) => {
    if (/Content Security Policy|Trusted Type|TrustedHTML|TrustedScript/i.test(m.text())) problems.push(m.text());
  });
  page.on("pageerror", (e) => problems.push(`pageerror: ${e.message}`));
  return problems;
}

/** Sign in through Keycloak's real login form: password, then the TOTP code. */
async function login(page: Page, user: string, roles: string) {
  await page.goto("/");
  await page.getByRole("button", { name: "Sign in with Keycloak" }).click();
  await page.waitForURL((u) => u.href.startsWith(`${KEYCLOAK}/protocol/openid-connect/auth?`) || u.href.startsWith(`${KEYCLOAK}/login-actions/`));
  const auth = new URL(page.url());
  expect(auth.searchParams.get("code_challenge_method")).toBe("S256");
  expect(auth.searchParams.get("redirect_uri")).toBe("https://staff.localhost:8443/");
  await page.locator("#username").fill(user);
  await page.locator("#password").fill(secret(user, "password"));
  await page.locator("#kc-login").click();
  await page.locator("#otp").fill(totp(secret(user, "totp")));
  await page.locator("#kc-login").click();
  await expect(page.locator("#acting-username")).toHaveText(user);
  await expect(page.locator("#acting-roles")).toHaveText(roles);
  expect(page.url()).toBe("https://staff.localhost:8443/");
}

async function signOut(page: Page) {
  await page.locator("#sign-out").click();
  await expect(page.locator("#landing-message")).toHaveText("You have signed out.");
}

async function lookupCustomer(page: Page) {
  await page.locator("nav button[data-route=customers]").click();
  await page.locator("#lookup-customer").fill(CUSTOMER);
  await page.getByRole("button", { name: "Look up" }).click();
  await expect(page.getByRole("heading", { name: "Customer (masked)" })).toBeVisible();
}

function section(page: Page, heading: string | RegExp) {
  const name = typeof heading === "string" ? { name: heading, exact: true } : { name: heading };
  return page.locator("section", { has: page.getByRole("heading", name) });
}

/** The "single payment" row of the customer's limits table. */
function singlePaymentLimit(page: Page) {
  return section(page, /^Limits \(tier /).locator("tbody tr", { hasText: "single payment" });
}

test("main staff path: maker requests, analyst reads and is refused approval, supervisor approves", async ({ page }) => {
  expect(CUSTOMER, "E2E_CUSTOMER_ID (make console-e2e sets it)").toMatch(/^[0-9a-f-]{36}$/);
  const problems = watch(page);

  // 1. Maker: operations requests a single-payment limit override.
  await login(page, "ops1", "operations");
  await lookupCustomer(page);
  await expect(singlePaymentLimit(page)).toContainText("no");
  await page.locator("#change-kind").selectOption({ label: "Limit override" });
  await page.locator("#change-limit-kind").selectOption({ label: "single payment" });
  await page.locator("#change-currency").fill("AED");
  await page.locator("#change-amount").fill("1,234.00");
  await page.locator("#change-reason").fill("customer_request");
  await page.getByRole("button", { name: "Request change" }).click();
  const notice = page.locator("#messages .notice");
  await expect(notice).toContainText("A supervisor must approve it.");
  const changeId = /Change requested \(([0-9a-f-]{36})\)/.exec((await notice.textContent()) ?? "")?.[1] ?? "";
  expect(changeId).not.toBe("");
  // The maker sees their request pending, with no way to decide it.
  const opsRow = section(page, "Change requests").locator("tbody tr", { hasText: changeId });
  await expect(opsRow).toContainText("pending");
  await expect(opsRow).toContainText("you");
  await expect(opsRow.getByRole("button", { name: "Approve" })).toHaveCount(0);
  // Nothing changed yet.
  await expect(singlePaymentLimit(page)).toContainText("no");
  await signOut(page);

  // 2. Analyst: find the customer, read accounts and payments.
  let analystAuth = "";
  page.on("request", (r) => {
    if (r.url().includes("/api/mizan.staff.v1.StaffService/")) analystAuth ||= r.headers()["authorization"] ?? "";
  });
  await login(page, "analyst1", "analyst");
  expect(await page.locator("nav button").allTextContents()).not.toContain("Approvals queue");
  await lookupCustomer(page);
  await expect(section(page, "Customer (masked)")).toContainText(CUSTOMER);
  const accounts = section(page, "Accounts").locator("tbody tr");
  await expect(accounts).toHaveCount(1);
  await expect(accounts.first()).toContainText("AED");
  await expect(section(page, "Accounts")).toContainText("verified");
  // Analysts are offered neither the change requests nor the maker form.
  await expect(page.getByRole("heading", { name: "Change requests" })).toHaveCount(0);
  await expect(page.getByRole("heading", { name: /Request a change/ })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Approve" })).toHaveCount(0);

  await page.getByRole("button", { name: "Payments for this customer" }).click();
  const payments = page.locator("#payments-result tbody tr");
  await expect(payments.first()).toBeVisible();
  const kinds = (await payments.allTextContents()).join("\n");
  expect(kinds).toContain("internal");
  expect(kinds).toContain("outbound");
  await page.screenshot({ path: "test-results/stack/analyst-payments.png", fullPage: true });

  // Negative: the approve call sent anyway, with the analyst's own token,
  // through Kong to the staff API, is refused by its role table.
  expect(analystAuth).toMatch(/^Bearer [\w-]+\.[\w-]+\.[\w-]+$/);
  const refused = await page.evaluate(
    async ({ auth, id }) => {
      const msg = new Uint8Array([0x0a, id.length, ...new TextEncoder().encode(id)]); // change_id = 1
      const frame = new Uint8Array(5 + msg.length);
      new DataView(frame.buffer).setUint32(1, msg.length);
      frame.set(msg, 5);
      const res = await fetch("/api/mizan.staff.v1.StaffService/ApproveCustomerChange", {
        method: "POST",
        headers: { "content-type": "application/grpc-web+proto", "x-grpc-web": "1", authorization: auth },
        body: frame,
      });
      return { http: res.status, grpcStatus: res.headers.get("grpc-status"), grpcMessage: res.headers.get("grpc-message") };
    },
    { auth: analystAuth, id: changeId },
  );
  expect(refused).toEqual({ http: 200, grpcStatus: "7", grpcMessage: "permission denied" }); // 7: PERMISSION_DENIED
  await signOut(page);

  // 3. Checker: the supervisor finds the request still pending and approves it.
  await login(page, "supervisor1", "supervisor");
  await page.locator("nav button[data-route=changes]").click();
  const row = page.locator("#changes-result tbody tr", { hasText: changeId });
  await expect(row).toContainText("pending");
  await expect(row).toContainText("single payment to 1,234.00 AED");
  await expect(row).toContainText("user:0198b000-0000-7000-8000-000000000003"); // ops1, the maker
  await row.getByRole("button", { name: "Approve" }).click();
  await expect(page.locator("#messages .notice")).toHaveText("Change approved and applied.");
  await expect(page.locator("#changes-result tbody tr", { hasText: changeId })).toHaveCount(0);
  await page.locator("#changes-state").selectOption({ label: "approved" });
  await expect(page.locator("#changes-result tbody tr", { hasText: changeId })).toContainText("approved");

  // The override is in force on the customer.
  await lookupCustomer(page);
  await expect(singlePaymentLimit(page)).toContainText("1,234.00 AED");
  await expect(singlePaymentLimit(page)).toContainText("yes");
  await page.screenshot({ path: "test-results/stack/supervisor-approved.png", fullPage: true });
  await signOut(page);

  expect(problems).toEqual([]);
});
