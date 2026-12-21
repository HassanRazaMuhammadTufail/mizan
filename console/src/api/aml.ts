// AML helpers for the alert and STR screens. The alerts and STR cases
// themselves come from the staff API (StaffService ListAlerts ... ExportStr,
// docs/design/staff-api.md); this file holds what is not a plain RPC.
//
// The triage agent's draft (P5.4) has no read RPC yet. The case view is
// written against AgentDrafts so that showing it is one implementation
// backed by that RPC; until then the product build uses NoAgentDrafts, which
// always answers "no draft", and the screen says so. It never shows a
// sample draft.

/** What the agent proposes. It goes to a person only; it never acts (ADR-007). */
export interface AgentDraft {
  recommendation: string;
  /** Plain text. Written by a model from attacker-influenced data: shown as text, never as markup or links. */
  narrative: string;
  /** Ids of the movements the draft relies on. */
  evidenceIds: string[];
  model: string;
  generatedAt: Date;
}

export interface AgentDrafts {
  /** The agent's draft for an alert, or null if there is none. */
  draftFor(alertId: string): Promise<AgentDraft | null>;
}

/** No read RPC for the agent's draft exists yet: every alert has none. */
export class NoAgentDrafts implements AgentDrafts {
  draftFor(alertId: string): Promise<AgentDraft | null> {
    void alertId;
    return Promise.resolve(null);
  }
}

/** The AML service's limits for DraftStr (proto/mizan/aml/v1/aml.proto). */
export const NARRATIVE_MAX = 3000;
export const TYPOLOGY_RE = /^[A-Z0-9_]{1,20}$/;

/** narrativeProblem says what is wrong with a narrative, or null if the AML service will take it. */
export function narrativeProblem(text: string): string | null {
  if (text.trim() === "") return "The narrative is required.";
  // Characters, not UTF-16 units, as the AML service counts them.
  if ([...text].length > NARRATIVE_MAX) return `The narrative is longer than ${NARRATIVE_MAX} characters.`;
  if (/[\u0000-\u0008\u000b-\u001f\u007f]/.test(text)) return "The narrative may not contain control characters other than new lines and tabs.";
  return null;
}

/** strFileName is the download's name: the STR id only, nothing personal. */
export function strFileName(strId: string): string {
  const safe = strId.replace(/[^A-Za-z0-9-]/g, "").slice(0, 64) || "report";
  return `str-${safe}.xml`;
}

/** sha256Hex hashes bytes with Web Crypto, lower-case hex. */
export async function sha256Hex(data: Uint8Array): Promise<string> {
  const digest = await crypto.subtle.digest("SHA-256", new Uint8Array(data));
  return [...new Uint8Array(digest)].map((b) => b.toString(16).padStart(2, "0")).join("");
}
