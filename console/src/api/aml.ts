// The AML screens' interface: alert queue, case view with the AI agent's
// draft, and suspicious transaction report (STR) approval.
//
// NOT BUILT. The AML service (internal/aml) has rules and the goAML export
// but no gRPC API, and the staff API does not front one
// (docs/design/staff-api.md, "Fronted and not built"). The console's screens
// are written against this interface so that wiring them up later is a
// matter of one implementation backed by the staff API. The product build
// has exactly one implementation, AmlNotBuilt, which refuses every call: the
// console never shows invented alerts, cases or drafts.

export type AlertState = "open" | "in_review" | "closed";

export interface AmlAlert {
  id: string;
  /** Pseudonymous customer id; never a name. */
  customerId: string;
  ruleCode: string;
  score: number;
  state: AlertState;
  raisedAt: Date;
}

/** What the agent proposes. It goes to a person only; it never acts (ADR-007). */
export interface AgentDraft {
  recommendation: "file_str" | "close" | "escalate";
  /** Plain text. Written by a model from attacker-influenced data: shown as text, never as markup or links. */
  narrative: string;
  /** Ids of the transactions and alerts the draft relies on. */
  evidenceIds: string[];
  model: string;
  generatedAt: Date;
}

export interface AmlCase {
  id: string;
  customerId: string;
  alertIds: string[];
  state: "open" | "str_drafted" | "str_approved" | "closed";
  assignee: string;
  draft: AgentDraft | null;
}

export interface StrApproval {
  id: string;
  caseId: string;
  preparedBy: string;
  preparedAt: Date;
  state: "awaiting_approval" | "approved" | "rejected" | "filed";
}

export interface AmlApi {
  listAlerts(): Promise<AmlAlert[]>;
  getCase(caseId: string): Promise<AmlCase>;
  listStrApprovals(): Promise<StrApproval[]>;
  approveStr(id: string): Promise<StrApproval>;
  rejectStr(id: string, reasonCode: string): Promise<StrApproval>;
}

export class NotBuiltError extends Error {
  constructor() {
    super("NOT BUILT: AML service API not exposed through the staff API yet");
  }
}

export class AmlNotBuilt implements AmlApi {
  listAlerts(): Promise<AmlAlert[]> {
    return Promise.reject(new NotBuiltError());
  }
  getCase(): Promise<AmlCase> {
    return Promise.reject(new NotBuiltError());
  }
  listStrApprovals(): Promise<StrApproval[]> {
    return Promise.reject(new NotBuiltError());
  }
  approveStr(): Promise<StrApproval> {
    return Promise.reject(new NotBuiltError());
  }
  rejectStr(): Promise<StrApproval> {
    return Promise.reject(new NotBuiltError());
  }
}
