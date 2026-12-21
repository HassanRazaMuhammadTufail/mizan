// OIDC authorization code flow with PKCE against the Keycloak realm
// mizan-staff, as a public client. No secret exists in the browser.
//
// What is kept where:
//   - access, ID and refresh tokens: memory only (the TokenSet object held by
//     SessionManager). Never localStorage, sessionStorage, cookies or URLs.
//   - between the redirect to Keycloak and the redirect back, the PKCE
//     verifier, state and nonce: sessionStorage (they must survive the page
//     navigation; they are single-use, expire in 10 minutes and are deleted
//     as soon as the callback is handled).
//
// The browser does not check token signatures. It gets the tokens straight
// from Keycloak's token endpoint over TLS, which OIDC Core 3.1.3.7 allows,
// and it only reads claims to decide what to show. Every decision that
// matters is taken again by Kong and the staff API, which do verify them.

import { base64urlDecode, challengeS256, newVerifier, randomToken } from "./pkce.ts";

export const STAFF_API_AUDIENCE = "mizan-staff-api";
export const ROLES = ["analyst", "compliance-officer", "operations", "supervisor"] as const;
export type Role = (typeof ROLES)[number];

export interface Staff {
  /** Keycloak user id; the staff API's actor is `user:<sub>`. */
  sub: string;
  username: string;
  roles: Role[];
}

export interface TokenSet {
  accessToken: string;
  idToken: string;
  refreshToken: string | null;
  /** Access token expiry, ms since the epoch. */
  expiresAt: number;
  staff: Staff;
}

export class LoginError extends Error {}

export interface OidcDeps {
  fetch: typeof fetch;
  storage: Pick<Storage, "getItem" | "setItem" | "removeItem">;
  now: () => number;
  /** Where Keycloak sends the browser back: the console's own origin, "/". */
  redirectUri: string;
}

interface PendingLogin {
  state: string;
  verifier: string;
  nonce: string;
  createdAt: number;
}

const PENDING_KEY = "mizan.console.pending-login";
const PENDING_MAX_AGE_MS = 10 * 60 * 1000;
const SUB_RE = /^[A-Za-z0-9_.-]{1,64}$/;

export function endpoints(issuer: string) {
  const base = `${issuer}/protocol/openid-connect`;
  return { auth: `${base}/auth`, token: `${base}/token`, logout: `${base}/logout` };
}

/** decodeJwtClaims reads a JWT's payload without verifying it (see above). */
export function decodeJwtClaims(jwt: string): Record<string, unknown> {
  if (jwt.length > 8192) throw new LoginError("token too large");
  const parts = jwt.split(".");
  if (parts.length !== 3 || !parts[1]) throw new LoginError("not a JWT");
  let claims: unknown;
  try {
    claims = JSON.parse(new TextDecoder().decode(base64urlDecode(parts[1])));
  } catch {
    throw new LoginError("token payload unreadable");
  }
  if (typeof claims !== "object" || claims === null || Array.isArray(claims)) throw new LoginError("token payload not an object");
  return claims as Record<string, unknown>;
}

function audIncludes(aud: unknown, want: string): boolean {
  return aud === want || (Array.isArray(aud) && aud.includes(want));
}

/** staffFromAccessToken checks the claims the console relies on and returns who is signed in. */
export function staffFromAccessToken(accessToken: string, issuer: string, clientId: string, nowMs: number): { staff: Staff; exp: number } {
  const c = decodeJwtClaims(accessToken);
  if (c["iss"] !== issuer) throw new LoginError("access token: wrong issuer");
  if (c["typ"] !== "Bearer") throw new LoginError("access token: not an access token");
  if (!audIncludes(c["aud"], STAFF_API_AUDIENCE)) throw new LoginError("access token: not for the staff API");
  if (c["azp"] !== clientId) throw new LoginError("access token: issued to another client");
  const sub = c["sub"];
  if (typeof sub !== "string" || !SUB_RE.test(sub)) throw new LoginError("access token: bad subject");
  const exp = c["exp"];
  if (typeof exp !== "number" || exp * 1000 <= nowMs) throw new LoginError("access token: expired");
  const realm = c["realm_access"];
  const rawRoles = typeof realm === "object" && realm !== null ? (realm as Record<string, unknown>)["roles"] : undefined;
  const roles = Array.isArray(rawRoles) ? ROLES.filter((r) => rawRoles.includes(r)) : [];
  const name = c["preferred_username"];
  const username = typeof name === "string" && /^[A-Za-z0-9_.@-]{1,64}$/.test(name) ? name : sub;
  return { staff: { sub, username, roles }, exp: exp * 1000 };
}

function checkIdToken(idToken: string, issuer: string, clientId: string, nonce: string | null): void {
  const c = decodeJwtClaims(idToken);
  if (c["iss"] !== issuer) throw new LoginError("ID token: wrong issuer");
  if (!audIncludes(c["aud"], clientId)) throw new LoginError("ID token: wrong audience");
  if (nonce !== null && c["nonce"] !== nonce) throw new LoginError("ID token: nonce mismatch");
}

export class Oidc {
  readonly ep: ReturnType<typeof endpoints>;

  constructor(
    readonly issuer: string,
    readonly clientId: string,
    private readonly deps: OidcDeps,
  ) {
    this.ep = endpoints(issuer);
  }

  /** loginUrl starts a login: stores the pending values, returns Keycloak's URL. */
  async loginUrl(): Promise<string> {
    const pending: PendingLogin = { state: randomToken(), verifier: newVerifier(), nonce: randomToken(), createdAt: this.deps.now() };
    this.deps.storage.setItem(PENDING_KEY, JSON.stringify(pending));
    const u = new URL(this.ep.auth);
    u.searchParams.set("client_id", this.clientId);
    u.searchParams.set("redirect_uri", this.deps.redirectUri);
    u.searchParams.set("response_type", "code");
    u.searchParams.set("response_mode", "query");
    u.searchParams.set("scope", "openid");
    u.searchParams.set("state", pending.state);
    u.searchParams.set("nonce", pending.nonce);
    u.searchParams.set("code_challenge", await challengeS256(pending.verifier));
    u.searchParams.set("code_challenge_method", "S256");
    return u.toString();
  }

  static isCallback(params: URLSearchParams): boolean {
    return params.has("state") && (params.has("code") || params.has("error"));
  }

  /** completeLogin handles Keycloak's redirect back. The pending values are used once. */
  async completeLogin(params: URLSearchParams): Promise<TokenSet> {
    const raw = this.deps.storage.getItem(PENDING_KEY);
    this.deps.storage.removeItem(PENDING_KEY);
    if (!raw) throw new LoginError("no login in progress");
    let pending: PendingLogin;
    try {
      pending = JSON.parse(raw) as PendingLogin;
    } catch {
      throw new LoginError("no login in progress");
    }
    if (typeof pending.state !== "string" || params.get("state") !== pending.state) throw new LoginError("state mismatch");
    if (this.deps.now() - pending.createdAt > PENDING_MAX_AGE_MS) throw new LoginError("login took too long");
    const err = params.get("error");
    if (err !== null) throw new LoginError(`Keycloak refused the login (${err.slice(0, 64)})`);
    const code = params.get("code");
    if (!code) throw new LoginError("no code");
    const body = new URLSearchParams({
      grant_type: "authorization_code",
      client_id: this.clientId,
      code,
      redirect_uri: this.deps.redirectUri,
      code_verifier: pending.verifier,
    });
    return this.tokenRequest(body, pending.nonce, null);
  }

  /** refresh exchanges the refresh token for a new set (Keycloak rotates it). */
  async refresh(current: TokenSet): Promise<TokenSet> {
    if (!current.refreshToken) throw new LoginError("no refresh token");
    const body = new URLSearchParams({ grant_type: "refresh_token", client_id: this.clientId, refresh_token: current.refreshToken });
    return this.tokenRequest(body, null, current);
  }

  private async tokenRequest(body: URLSearchParams, nonce: string | null, previous: TokenSet | null): Promise<TokenSet> {
    let res: Response;
    try {
      res = await this.deps.fetch(this.ep.token, {
        method: "POST",
        headers: { "content-type": "application/x-www-form-urlencoded" },
        body,
        credentials: "omit",
        cache: "no-store",
        redirect: "error",
      });
    } catch {
      throw new LoginError("Keycloak unreachable");
    }
    let json: Record<string, unknown>;
    try {
      json = (await res.json()) as Record<string, unknown>;
    } catch {
      throw new LoginError(`token endpoint: HTTP ${res.status}`);
    }
    if (!res.ok || typeof json["error"] === "string") {
      const e = typeof json["error"] === "string" ? json["error"].slice(0, 64) : `HTTP ${res.status}`;
      throw new LoginError(`token endpoint refused (${e})`);
    }
    const accessToken = json["access_token"];
    const tokenType = json["token_type"];
    if (typeof accessToken !== "string" || typeof tokenType !== "string" || tokenType.toLowerCase() !== "bearer") {
      throw new LoginError("token endpoint: no bearer access token");
    }
    const idRaw = json["id_token"];
    const idToken = typeof idRaw === "string" ? idRaw : previous?.idToken;
    if (!idToken) throw new LoginError("token endpoint: no ID token");
    checkIdToken(idToken, this.issuer, this.clientId, typeof idRaw === "string" ? nonce : null);
    const { staff, exp } = staffFromAccessToken(accessToken, this.issuer, this.clientId, this.deps.now());
    if (previous && previous.staff.sub !== staff.sub) throw new LoginError("refresh returned another person");
    const rt = json["refresh_token"];
    return { accessToken, idToken, refreshToken: typeof rt === "string" ? rt : null, expiresAt: exp, staff };
  }

  /**
   * logoutForm is RP-initiated logout as a form POST, so the ID token is sent
   * in the request body rather than in a URL (and so never in history or
   * access logs).
   */
  logoutForm(idToken: string | null): { action: string; fields: Record<string, string> } {
    const fields: Record<string, string> = { client_id: this.clientId, post_logout_redirect_uri: this.deps.redirectUri };
    if (idToken) fields["id_token_hint"] = idToken;
    return { action: this.ep.logout, fields };
  }
}
