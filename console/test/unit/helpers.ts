// Shared helpers for the unit tests (node:test, no browser).

export const ISSUER = "https://localhost:8543/realms/mizan-staff";
export const CLIENT = "mizan-console";
export const SUB = "0198b000-0000-7000-8000-000000000003";

const b64u = (o: unknown) => Buffer.from(JSON.stringify(o)).toString("base64url");

export function jwt(claims: Record<string, unknown>): string {
  return `${b64u({ alg: "RS256", typ: "JWT" })}.${b64u(claims)}.c2ln`;
}

export function accessClaims(over: Record<string, unknown> = {}, nowMs = Date.now()): Record<string, unknown> {
  const iat = Math.floor(nowMs / 1000);
  return {
    iss: ISSUER, aud: ["mizan-staff-api", "account"], azp: CLIENT, typ: "Bearer", sub: SUB, preferred_username: "ops1",
    realm_access: { roles: ["operations", "default-roles-mizan-staff", "offline_access"] }, iat, exp: iat + 300, ...over,
  };
}

export function idToken(over: Record<string, unknown> = {}, nonce = "n"): string {
  const iat = Math.floor(Date.now() / 1000);
  return jwt({ iss: ISSUER, aud: CLIENT, typ: "ID", sub: SUB, nonce, iat, exp: iat + 300, ...over });
}

export class MemStorage {
  m = new Map<string, string>();
  getItem(k: string) {
    return this.m.get(k) ?? null;
  }
  setItem(k: string, v: string) {
    this.m.set(k, v);
  }
  removeItem(k: string) {
    this.m.delete(k);
  }
}

/** A fetch that answers the token endpoint with the given JSON and records requests. */
export function tokenFetch(reply: (body: URLSearchParams) => { status?: number; json: unknown }) {
  const calls: { url: string; body: URLSearchParams; init: RequestInit }[] = [];
  const f = (async (url: string | URL | Request, init?: RequestInit) => {
    const body = new URLSearchParams(String(init?.body ?? ""));
    calls.push({ url: String(url), body, init: init ?? {} });
    const r = reply(body);
    return new Response(JSON.stringify(r.json), { status: r.status ?? 200, headers: { "content-type": "application/json" } });
  }) as typeof fetch;
  return { fetch: f, calls };
}

/** Manually driven timers. */
export class FakeTimers {
  t = 1_800_000_000_000;
  private seq = 0;
  private q = new Map<number, { at: number; fn: () => void }>();
  now = () => this.t;
  setTimeout = (fn: () => void, ms: number) => {
    const id = ++this.seq;
    this.q.set(id, { at: this.t + ms, fn });
    return id;
  };
  clearTimeout = (h: unknown) => {
    this.q.delete(h as number);
  };
  async advance(ms: number) {
    const end = this.t + ms;
    for (;;) {
      const next = [...this.q.entries()].filter(([, v]) => v.at <= end).sort((a, b) => a[1].at - b[1].at)[0];
      if (!next) break;
      this.q.delete(next[0]);
      this.t = next[1].at;
      next[1].fn();
      await new Promise((r) => setImmediate(r));
    }
    this.t = end;
  }
  pending() {
    return this.q.size;
  }
}
