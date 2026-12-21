// AML helpers for the alert and STR screens. The alerts and STR cases
// themselves come from the staff API (StaffService ListAlerts ... ExportStr,
// docs/design/staff-api.md); this file holds what is not a plain RPC.
//
// The triage agent's draft (P5.4) comes from the staff API's GetTriageDraft
// (StaffDrafts). The case view is written against AgentDrafts, so tests can
// give it a draft without a server.

import { Code, ConnectError } from "@connectrpc/connect";
import { timestampDate } from "@bufbuild/protobuf/wkt";
import { TriageAction, TriageOutcome, TriageRisk, type TriageDraft } from "../gen/mizan/aml/v1/aml_pb.ts";
import { toUiError, type StaffClient } from "./client.ts";

/** One point of the agent's rationale and the evidence it cites. */
export interface AgentDraftPoint {
  /** Plain text. Written by a model from attacker-influenced data: shown as text, never as markup or links. */
  text: string;
  /** AML event ids ("<payment>:in" or "<payment>:out") from the alert's evidence. */
  evidenceIds: string[];
}

/** What the agent proposes. It goes to a person only; it never acts (ADR-007). */
export interface AgentDraft {
  /** false: the agent produced no usable draft; refusalCode says why and the fields below are empty. */
  drafted: boolean;
  refusalCode: string;
  /** What the agent suggests the analyst consider, e.g. "escalate", "needs review". */
  recommendation: string;
  /** "low", "medium" or "high". */
  risk: string;
  /** 0 to 1, as the model stated it. */
  confidence: number;
  points: AgentDraftPoint[];
  /** The opaque references the points use (E1, C1, ...) and the ids they stand for. */
  references: [string, string][];
  model: string;
  generatedAt: Date | null;
  /** The alert has changed since the draft was written. */
  stale: boolean;
}

export interface AgentDrafts {
  /** The agent's draft for an alert, or null if there is none. */
  draftFor(alertId: string): Promise<AgentDraft | null>;
}

function label(names: Record<number, string>, v: number): string {
  const n = names[v];
  return n === undefined || v === 0 ? "" : n.toLowerCase().replace(/_/g, " ");
}

/** toAgentDraft maps the AML service's TriageDraft for the case view. */
export function toAgentDraft(d: TriageDraft, stale: boolean): AgentDraft {
  const drafted = d.outcome === TriageOutcome.DRAFTED;
  return {
    drafted,
    refusalCode: d.refusalCode,
    recommendation: drafted ? label(TriageAction, d.recommendedAction) : "",
    risk: drafted ? label(TriageRisk, d.riskLevel) : "",
    confidence: drafted ? d.confidence : 0,
    points: drafted ? d.rationale.map((p) => ({ text: p.point, evidenceIds: [...p.evidenceEventIds] })) : [],
    references: drafted ? Object.entries(d.references).sort(([a], [b]) => a.localeCompare(b)) : [],
    model: d.model,
    generatedAt: d.createdAt ? timestampDate(d.createdAt) : null,
    stale,
  };
}

/**
 * The staff API's GetTriageDraft. "No draft yet" (NOT_FOUND with reason
 * TRIAGE_DRAFT_NOT_FOUND) is null; any other failure is thrown, so the
 * screen shows it instead of claiming there is no draft.
 */
export class StaffDrafts implements AgentDrafts {
  private readonly api: Pick<StaffClient, "getTriageDraft">;

  constructor(api: Pick<StaffClient, "getTriageDraft">) {
    this.api = api;
  }

  async draftFor(alertId: string): Promise<AgentDraft | null> {
    try {
      const r = await this.api.getTriageDraft({ alertId });
      return r.draft ? toAgentDraft(r.draft, r.stale) : null;
    } catch (e) {
      if (e instanceof ConnectError && e.code === Code.NotFound && toUiError(e).reason === "TRIAGE_DRAFT_NOT_FOUND") return null;
      throw e;
    }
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
