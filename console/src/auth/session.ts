// The signed-in session: tokens in memory, refresh before the 5-minute
// access token expires, and an idle timeout.

import type { Oidc, Role, Staff, TokenSet } from "./oidc.ts";

export type SignOutReason = "logout" | "idle" | "expired";

export interface Timers {
  now: () => number;
  setTimeout: (fn: () => void, ms: number) => unknown;
  clearTimeout: (handle: unknown) => void;
}

/** Refresh this long before the access token expires. */
export const REFRESH_MARGIN_MS = 60_000;
const MIN_DELAY_MS = 1_000;

export class SessionManager {
  private tokens: TokenSet | null = null;
  private refreshTimer: unknown = null;
  private idleTimer: unknown = null;
  private refreshing: Promise<boolean> | null = null;
  private lastActivity = 0;

  constructor(
    private readonly oidc: Pick<Oidc, "refresh">,
    private readonly timers: Timers,
    private readonly idleMs: number,
    private readonly onSignedOut: (reason: SignOutReason, idToken: string | null) => void,
    private readonly onRefreshed: (staff: Staff) => void = () => {},
  ) {}

  start(tokens: TokenSet): void {
    this.tokens = tokens;
    this.scheduleRefresh();
    this.activity(true);
  }

  get signedIn(): boolean {
    return this.tokens !== null;
  }

  get staff(): Staff | null {
    return this.tokens?.staff ?? null;
  }

  hasRole(...roles: Role[]): boolean {
    const mine = this.tokens?.staff.roles ?? [];
    return roles.some((r) => mine.includes(r));
  }

  /** The current access token, or null if there is none or it has expired. */
  accessToken(): string | null {
    const t = this.tokens;
    if (!t || t.expiresAt <= this.timers.now()) return null;
    return t.accessToken;
  }

  /** activity records user input; it restarts the idle countdown. */
  activity(force = false): void {
    if (!this.tokens) return;
    const now = this.timers.now();
    if (!force && now - this.lastActivity < 1000) return;
    this.lastActivity = now;
    if (this.idleTimer !== null) this.timers.clearTimeout(this.idleTimer);
    this.idleTimer = this.timers.setTimeout(() => this.signOut("idle"), this.idleMs);
  }

  /** refreshNow gets a new access token; on failure the session ends. */
  refreshNow(): Promise<boolean> {
    if (!this.tokens) return Promise.resolve(false);
    if (this.refreshing) return this.refreshing;
    const current = this.tokens;
    this.refreshing = this.oidc
      .refresh(current)
      .then((next) => {
        if (this.tokens !== current) return false; // signed out meanwhile
        this.tokens = next;
        this.scheduleRefresh();
        this.onRefreshed(next.staff);
        return true;
      })
      .catch(() => {
        if (this.tokens === current) this.signOut("expired");
        return false;
      })
      .finally(() => {
        this.refreshing = null;
      });
    return this.refreshing;
  }

  signOut(reason: SignOutReason): void {
    const idToken = this.tokens?.idToken ?? null;
    this.tokens = null;
    if (this.refreshTimer !== null) this.timers.clearTimeout(this.refreshTimer);
    if (this.idleTimer !== null) this.timers.clearTimeout(this.idleTimer);
    this.refreshTimer = null;
    this.idleTimer = null;
    this.onSignedOut(reason, idToken);
  }

  private scheduleRefresh(): void {
    if (this.refreshTimer !== null) this.timers.clearTimeout(this.refreshTimer);
    const t = this.tokens;
    if (!t) return;
    const delay = Math.max(MIN_DELAY_MS, t.expiresAt - REFRESH_MARGIN_MS - this.timers.now());
    this.refreshTimer = this.timers.setTimeout(() => {
      void this.refreshNow();
    }, delay);
  }
}
