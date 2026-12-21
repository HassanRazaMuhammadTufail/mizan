import type { StaffClient } from "../api/client.ts";
import type { AgentDrafts } from "../api/aml.ts";
import type { Staff } from "../auth/oidc.ts";
import type { Permission } from "../roles.ts";

/** What every screen gets from the shell. */
export interface Ctx {
  api: StaffClient;
  /** The triage agent's drafts (none until P5.4 offers a read RPC). */
  aml: AgentDrafts;
  staff(): Staff;
  can(p: Permission): boolean;
  /** Show a call's failure (escaped, with the server's reason). */
  fail(e: unknown): void;
  /** Show a short success message. */
  notice(text: string): void;
  /** Clear the message area. */
  clearMessages(): void;
  /** Open another screen, optionally with an id to load (kept in memory, never in the URL). */
  go(route: Route, id?: string): void;
}

export type Route = "customers" | "screening" | "changes" | "payments" | "ledger" | "aml-alerts" | "aml-str";
