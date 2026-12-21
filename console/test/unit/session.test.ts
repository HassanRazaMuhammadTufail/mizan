import assert from "node:assert/strict";
import { test } from "node:test";
import type { TokenSet } from "../../src/auth/oidc.ts";
import { REFRESH_MARGIN_MS, SessionManager, type SignOutReason } from "../../src/auth/session.ts";
import { FakeTimers } from "./helpers.ts";

function tokens(timers: FakeTimers, n: number, ttlMs = 300_000): TokenSet {
  return { accessToken: `at${n}`, idToken: "id", refreshToken: `rt${n}`, expiresAt: timers.now() + ttlMs, staff: { sub: "s", username: "u", roles: ["supervisor"] } };
}

function setup(refresh: (t: TokenSet) => Promise<TokenSet>, idleMs = 600_000) {
  const timers = new FakeTimers();
  const out: { reason: SignOutReason; idToken: string | null }[] = [];
  const s = new SessionManager({ refresh }, timers, idleMs, (reason, idToken) => out.push({ reason, idToken }));
  return { timers, s, out };
}

test("refreshes a minute before expiry, and keeps doing so while active", async () => {
  let n = 1;
  const { timers, s } = setup(async () => tokens(timers, ++n));
  s.start(tokens(timers, 1));
  assert.equal(s.accessToken(), "at1");
  await timers.advance(300_000 - REFRESH_MARGIN_MS - 1);
  assert.equal(s.accessToken(), "at1");
  s.activity();
  await timers.advance(1);
  assert.equal(s.accessToken(), "at2");
  for (let i = 0; i < 3; i++) {
    s.activity();
    await timers.advance(240_000);
  }
  assert.equal(s.accessToken(), "at5");
});

test("a failed refresh ends the session as expired", async () => {
  const { timers, s, out } = setup(async () => {
    throw new Error("invalid_grant");
  });
  s.start(tokens(timers, 1));
  await timers.advance(240_000);
  assert.equal(s.signedIn, false);
  assert.deepEqual(out, [{ reason: "expired", idToken: "id" }]);
  assert.equal(timers.pending(), 0);
});

test("an expired access token is never handed out", async () => {
  const { timers, s } = setup(() => new Promise(() => {}));
  s.start(tokens(timers, 1, 2_000));
  await timers.advance(2_000);
  assert.equal(s.accessToken(), null);
});

test("idle timeout signs out; activity postpones it", async () => {
  const { timers, s, out } = setup(async () => tokens(timers, 2), 10_000);
  s.start(tokens(timers, 1));
  await timers.advance(9_000);
  s.activity();
  await timers.advance(9_000);
  assert.equal(s.signedIn, true);
  await timers.advance(1_001);
  assert.equal(s.signedIn, false);
  assert.deepEqual(out.map((o) => o.reason), ["idle"]);
});

test("concurrent refreshes share one request", async () => {
  let calls = 0;
  const { timers, s } = setup(async () => {
    calls++;
    return tokens(timers, 2);
  });
  s.start(tokens(timers, 1));
  const [a, b] = await Promise.all([s.refreshNow(), s.refreshNow()]);
  assert.deepEqual([a, b, calls], [true, true, 1]);
});

test("hasRole and logout", () => {
  const { timers, s, out } = setup(async () => tokens(timers, 2));
  s.start(tokens(timers, 1));
  assert.equal(s.hasRole("supervisor"), true);
  assert.equal(s.hasRole("analyst", "operations"), false);
  s.signOut("logout");
  assert.equal(s.accessToken(), null);
  assert.equal(s.staff, null);
  assert.deepEqual(out, [{ reason: "logout", idToken: "id" }]);
  assert.equal(timers.pending(), 0);
});
