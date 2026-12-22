// Shared by the real-stack specs (make console-e2e): Keycloak's login with a
// TOTP code, and calling the staff API with a signed-in person's own token.

import { createHmac } from "node:crypto";
import { readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { expect, type Page } from "@playwright/test";

export const CUSTOMER = process.env["E2E_CUSTOMER_ID"] ?? "";
const SECRETS = process.env["E2E_SECRETS"] ?? "/secrets";
const KEYCLOAK = "https://localhost:8543/realms/mizan-staff";

function secret(user: string, what: "password" | "totp"): string {
  return readFileSync(join(SECRETS, `keycloak_${user}_${what}`), "utf8").split("\n")[0] ?? "";
}

/** The 30 s step a TOTP code belongs to. */
function totpStep(): number {
  return Math.floor(Date.now() / 1000 / 30);
}

/** RFC 6238 (SHA-1, 6 digits, 30 s); Keycloak's key is the seed string's bytes. */
function totp(seed: string, step: number): string {
  const counter = Buffer.alloc(8);
  counter.writeBigUInt64BE(BigInt(step));
  const mac = createHmac("sha1", Buffer.from(seed, "utf8")).update(counter).digest();
  const off = (mac[mac.length - 1] ?? 0) & 0xf;
  return String((mac.readUInt32BE(off) & 0x7fffffff) % 1_000_000).padStart(6, "0");
}

/**
 * A code Keycloak has not seen: it refuses one used twice, so a person who
 * signs in again waits for the next 30 s step. The last step used is kept in
 * a file, because Playwright starts a new worker process after a failure.
 */
async function freshTotp(user: string): Promise<string> {
  const file = join(tmpdir(), `mizan-e2e-totp-step-${user}`);
  let used = 0;
  try {
    used = Number(readFileSync(file, "utf8"));
  } catch {
    // first sign-in
  }
  await expect.poll(totpStep, { message: `a TOTP step ${user} has not used`, timeout: 35_000 }).toBeGreaterThan(used);
  const step = totpStep();
  writeFileSync(file, String(step));
  return totp(secret(user, "totp"), step);
}

/** Problems the page reports: CSP or Trusted Types violations, uncaught errors. */
export function watch(page: Page): string[] {
  const problems: string[] = [];
  page.on("console", (m) => {
    if (/Content Security Policy|Trusted Type|TrustedHTML|TrustedScript/i.test(m.text())) problems.push(m.text());
  });
  page.on("pageerror", (e) => problems.push(`pageerror: ${e.message}`));
  return problems;
}

/** Sign in through Keycloak's real login form: password, then the TOTP code. */
export async function login(page: Page, user: string, roles: string) {
  await page.goto("/");
  await page.getByRole("button", { name: "Sign in with Keycloak" }).click();
  await page.waitForURL((u) => u.href.startsWith(`${KEYCLOAK}/protocol/openid-connect/auth?`) || u.href.startsWith(`${KEYCLOAK}/login-actions/`));
  const auth = new URL(page.url());
  expect(auth.searchParams.get("code_challenge_method")).toBe("S256");
  expect(auth.searchParams.get("redirect_uri")).toBe("https://staff.localhost:8443/");
  await page.locator("#username").fill(user);
  await page.locator("#password").fill(secret(user, "password"));
  await page.locator("#kc-login").click();
  await expect(page.locator("#otp")).toBeVisible();
  await page.locator("#otp").fill(await freshTotp(user));
  await page.locator("#kc-login").click();
  await expect(page.locator("#acting-username")).toHaveText(user);
  await expect(page.locator("#acting-roles")).toHaveText(roles);
  expect(page.url()).toBe("https://staff.localhost:8443/");
}

export async function signOut(page: Page) {
  await page.locator("#sign-out").click();
  await expect(page.locator("#landing-message")).toHaveText("You have signed out.");
}

export async function lookupCustomer(page: Page) {
  await page.locator("nav button[data-route=customers]").click();
  await page.locator("#lookup-customer").fill(CUSTOMER);
  await page.getByRole("button", { name: "Look up" }).click();
  await expect(page.getByRole("heading", { name: "Customer (masked)" })).toBeVisible();
}

export function section(page: Page, heading: string | RegExp) {
  const name = typeof heading === "string" ? { name: heading, exact: true } : { name: heading };
  return page.locator("section", { has: page.getByRole("heading", name) });
}

/** The Authorization header of the first staff API call made after this. */
export function staffAuth(page: Page): () => string {
  let auth = "";
  page.on("request", (r) => {
    if (r.url().includes("/api/mizan.staff.v1.StaffService/")) auth ||= r.headers()["authorization"] ?? "";
  });
  return () => auth;
}

/**
 * Send a staff API call the console does not offer, from the page, with the
 * signed-in person's own token: Kong, then the staff API. The request holds
 * one string, field 1 (an id), or nothing.
 */
export async function callStaffApi(page: Page, auth: string, rpc: string, id = "") {
  expect(auth).toMatch(/^Bearer [\w-]+\.[\w-]+\.[\w-]+$/);
  return page.evaluate(
    async ({ auth, rpc, id }) => {
      const msg = new Uint8Array(id ? [0x0a, id.length, ...new TextEncoder().encode(id)] : []);
      const frame = new Uint8Array(5 + msg.length);
      new DataView(frame.buffer).setUint32(1, msg.length);
      frame.set(msg, 5);
      const res = await fetch(`/api/mizan.staff.v1.StaffService/${rpc}`, {
        method: "POST",
        headers: { "content-type": "application/grpc-web+proto", "x-grpc-web": "1", authorization: auth },
        body: frame,
      });
      return { http: res.status, grpcStatus: res.headers.get("grpc-status"), grpcMessage: res.headers.get("grpc-message") };
    },
    { auth, rpc, id },
  );
}
