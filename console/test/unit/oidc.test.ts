import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { test } from "node:test";
import { LoginError, Oidc, decodeJwtClaims, staffFromAccessToken } from "../../src/auth/oidc.ts";
import { challengeS256 } from "../../src/auth/pkce.ts";
import { CLIENT, ISSUER, MemStorage, SUB, accessClaims, idToken, jwt, tokenFetch } from "./helpers.ts";

const REDIRECT = "https://staff.localhost:8443/";

function setup(reply: Parameters<typeof tokenFetch>[0]) {
  const storage = new MemStorage();
  const tf = tokenFetch(reply);
  const oidc = new Oidc(ISSUER, CLIENT, { fetch: tf.fetch, storage, now: Date.now, redirectUri: REDIRECT });
  return { oidc, storage, calls: tf.calls };
}

async function startLogin(oidc: Oidc) {
  const u = new URL(await oidc.loginUrl());
  return { u, state: u.searchParams.get("state")!, nonce: u.searchParams.get("nonce")! };
}

test("S256 challenge is base64url(SHA-256(verifier)), unpadded", async () => {
  for (const v of ["a".repeat(43), "dBjftJeZ4CVP-mJ4f2pTqLrHNCLRAxUxHTE8jPnl6EGa", "~._-0123456789".repeat(4)]) {
    const want = createHash("sha256").update(v).digest("base64url");
    assert.equal(await challengeS256(v), want);
    assert.doesNotMatch(want, /[=+/]/);
  }
});

test("loginUrl asks for the code flow with PKCE S256 and stores only pending values", async () => {
  const { oidc, storage } = setup(() => ({ json: {} }));
  const { u } = await startLogin(oidc);
  assert.equal(u.origin + u.pathname, `${ISSUER}/protocol/openid-connect/auth`);
  assert.equal(u.searchParams.get("response_type"), "code");
  assert.equal(u.searchParams.get("client_id"), CLIENT);
  assert.equal(u.searchParams.get("redirect_uri"), REDIRECT);
  assert.equal(u.searchParams.get("code_challenge_method"), "S256");
  assert.equal(u.searchParams.get("scope"), "openid");
  const pending = JSON.parse([...storage.m.values()][0]!);
  assert.deepEqual(Object.keys(pending).sort(), ["createdAt", "nonce", "state", "verifier"]);
  const expected = createHash("sha256").update(pending.verifier).digest("base64url");
  assert.equal(u.searchParams.get("code_challenge"), expected);
  assert.equal(u.searchParams.has("code_verifier"), false);
});

test("completeLogin exchanges the code with the verifier and returns the staff member", async () => {
  let nonce = "";
  const { oidc, storage, calls } = setup(() => ({
    json: { access_token: jwt(accessClaims()), id_token: idToken({}, nonce), refresh_token: "rt1", token_type: "Bearer", expires_in: 300 },
  }));
  const s = await startLogin(oidc);
  nonce = s.nonce;
  const verifier = JSON.parse([...storage.m.values()][0]!).verifier;
  const t = await oidc.completeLogin(new URLSearchParams({ code: "c1", state: s.state }));
  assert.equal(calls.length, 1);
  assert.equal(calls[0]!.url, `${ISSUER}/protocol/openid-connect/token`);
  assert.equal(calls[0]!.body.get("grant_type"), "authorization_code");
  assert.equal(calls[0]!.body.get("code_verifier"), verifier);
  assert.equal(calls[0]!.body.get("client_id"), CLIENT);
  assert.equal(calls[0]!.body.has("client_secret"), false);
  assert.equal(calls[0]!.init.credentials, "omit");
  assert.deepEqual(t.staff, { sub: SUB, username: "ops1", roles: ["operations"] });
  assert.equal(t.refreshToken, "rt1");
  assert.equal(storage.m.size, 0, "pending values removed");
});

test("completeLogin refuses a wrong state, a replay, a wrong nonce, and Keycloak errors", async () => {
  const ok = (nonce: string) => ({ json: { access_token: jwt(accessClaims()), id_token: idToken({}, nonce), token_type: "Bearer" } });
  {
    const { oidc } = setup(() => ok("x"));
    await startLogin(oidc);
    await assert.rejects(oidc.completeLogin(new URLSearchParams({ code: "c", state: "forged" })), /state mismatch/);
  }
  {
    const { oidc } = setup(() => ok("x"));
    const s = await startLogin(oidc);
    await assert.rejects(oidc.completeLogin(new URLSearchParams({ code: "c", state: s.state })), /nonce mismatch/);
    // The pending values were used once, so the same reply cannot be replayed.
    await assert.rejects(oidc.completeLogin(new URLSearchParams({ code: "c", state: s.state })), /no login in progress/);
  }
  {
    const { oidc, calls } = setup(() => ok("x"));
    const s = await startLogin(oidc);
    await assert.rejects(oidc.completeLogin(new URLSearchParams({ error: "access_denied", state: s.state })), /access_denied/);
    assert.equal(calls.length, 0);
  }
  {
    const { oidc } = setup(() => ({ status: 400, json: { error: "invalid_grant" } }));
    const s = await startLogin(oidc);
    await assert.rejects(oidc.completeLogin(new URLSearchParams({ code: "c", state: s.state })), /invalid_grant/);
  }
});

test("access tokens the staff API would refuse are refused here too", () => {
  const now = Date.now();
  const cases: [string, Record<string, unknown>][] = [
    ["wrong issuer", { iss: "https://evil/realms/mizan-staff" }],
    ["not an access token", { typ: "ID" }],
    ["not for the staff API", { aud: "account" }],
    ["issued to another client", { azp: "mizan-edge-check" }],
    ["bad subject", { sub: "a b" }],
    ["expired", { exp: Math.floor(now / 1000) - 1 }],
  ];
  for (const [msg, over] of cases) {
    assert.throws(() => staffFromAccessToken(jwt(accessClaims(over, now)), ISSUER, CLIENT, now), new RegExp(msg));
  }
  // Unknown roles are dropped; the realm's default role grants nothing.
  const { staff } = staffFromAccessToken(jwt(accessClaims({ realm_access: { roles: ["admin", "default-roles-mizan-staff"] } })), ISSUER, CLIENT, now);
  assert.deepEqual(staff.roles, []);
});

test("decodeJwtClaims refuses junk", () => {
  for (const bad of ["", "a.b", "a.!!!.c", `a.${Buffer.from("[]").toString("base64url")}.c`, "x".repeat(9000)]) {
    assert.throws(() => decodeJwtClaims(bad), LoginError);
  }
});

test("refresh rotates the refresh token, keeps the ID token, refuses another person", async () => {
  let sub = SUB;
  const { oidc, calls } = setup(() => ({ json: { access_token: jwt(accessClaims({ sub })), refresh_token: "rt2", token_type: "Bearer" } }));
  const current = { accessToken: "a", idToken: idToken(), refreshToken: "rt1", expiresAt: 0, staff: { sub: SUB, username: "ops1", roles: [] } };
  const next = await oidc.refresh(current);
  assert.equal(calls[0]!.body.get("grant_type"), "refresh_token");
  assert.equal(calls[0]!.body.get("refresh_token"), "rt1");
  assert.equal(next.refreshToken, "rt2");
  assert.equal(next.idToken, current.idToken);
  sub = "someone-else";
  await assert.rejects(oidc.refresh(current), /another person/);
});

test("logout is a form POST with the ID token in the body", () => {
  const { oidc } = setup(() => ({ json: {} }));
  const f = oidc.logoutForm("idtok");
  assert.equal(f.action, `${ISSUER}/protocol/openid-connect/logout`);
  assert.deepEqual(f.fields, { client_id: CLIENT, post_logout_redirect_uri: REDIRECT, id_token_hint: "idtok" });
});
