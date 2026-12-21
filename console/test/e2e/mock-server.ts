// Test double for the browser test only (never part of the product build):
//   - serves console/dist with the CSP from deploy/console/nginx.conf
//     (Keycloak's origin swapped for this server's),
//   - a stand-in for Keycloak's authorization, token and logout endpoints
//     that checks PKCE (S256), state, redirect URI and client id,
//   - a gRPC-Web StaffService (via @connectrpc/connect-node) that enforces
//     the staff API's role table and the customers service's maker-checker
//     rules, so refusals come back exactly as they would from the real chain
//     (code, and the reason at the start of the message, with no details:
//     Kong's grpc-web plugin drops grpc-status-details-bin).
//
// Run: npm run e2e (compiled by scripts/compile-tests.mjs first)

import { createHash, randomBytes, randomUUID } from "node:crypto";
import { readFileSync } from "node:fs";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { join } from "node:path";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError, type HandlerContext } from "@connectrpc/connect";
import { connectNodeAdapter } from "@connectrpc/connect-node";
import {
  AlertEventKind,
  AlertEventSchema,
  AlertSchema,
  AlertStatus,
  CloseReason,
  StrCaseSchema,
  StrEndReason,
  StrExportSchema,
  StrState,
  TriageAction,
  TriageDraftSchema,
  TriageOutcome,
  TriagePointSchema,
  TriageRisk,
  type Alert,
  type AlertEvent,
  type TriageDraft,
  type StrCase,
  type StrExport,
} from "../../src/gen/mizan/aml/v1/aml_pb.ts";
import {
  ChangeKind,
  ChangeState,
  CustomerChangeSchema,
  CustomerSchema,
  CustomerStatus,
  KycState,
  LimitKind,
  ScreeningBand,
  ScreeningCaseSchema,
  ScreeningCaseState,
  ScreeningDecision,
  ScreeningStatus,
  type CustomerChange,
  type ScreeningCase,
} from "../../src/gen/mizan/customers/v1/customers_pb.ts";
import { AccountClass, AccountStatus, AccountType, EntrySide, TransactionKind } from "../../src/gen/mizan/ledger/v1/ledger_pb.ts";
import { PaymentKind, PaymentState } from "../../src/gen/mizan/payments/v1/payments_pb.ts";
import { StaffService } from "../../src/gen/mizan/staff/v1/staff_pb.ts";

// Run from the console directory (Playwright's webServer does).
const consoleDir = process.cwd();
const PORT = Number(process.env["MOCK_PORT"] ?? 4173);
const ORIGIN = `http://127.0.0.1:${PORT}`;
const ISSUER = `${ORIGIN}/realms/mizan-staff`;
const CLIENT_ID = "mizan-console";
const REDIRECT = `${ORIGIN}/`;

// The CSP, taken from the nginx config the console really ships with.
const nginx = readFileSync(join(consoleDir, "..", "deploy", "console", "nginx.conf"), "utf8");
const cspMatch = /add_header Content-Security-Policy "([^"]+)" always;/.exec(nginx);
if (!cspMatch?.[1]) throw new Error("CSP not found in deploy/console/nginx.conf");
export const CSP = cspMatch[1].replaceAll("https://localhost:8543", ORIGIN);

// ---------------------------------------------------------------- people

const USERS: Record<string, { sub: string; roles: string[] }> = {
  analyst1: { sub: "0198b000-0000-7000-8000-000000000001", roles: ["analyst"] },
  compliance1: { sub: "0198b000-0000-7000-8000-000000000002", roles: ["compliance-officer"] },
  ops1: { sub: "0198b000-0000-7000-8000-000000000003", roles: ["operations"] },
  supervisor1: { sub: "0198b000-0000-7000-8000-000000000004", roles: ["supervisor"] },
  compliance2: { sub: "0198b000-0000-7000-8000-000000000005", roles: ["compliance-officer"] },
  // Holds two roles, the case the customers service's own check exists for.
  dual1: { sub: "0198b000-0000-7000-8000-000000000006", roles: ["operations", "supervisor"] },
};

// The staff API's role table (docs/design/staff-api.md).
const ALL = ["analyst", "compliance-officer", "operations", "supervisor"];
const POLICY: Record<string, string[]> = {
  GetCustomer: ALL,
  GetKycStatus: ALL,
  GetCustomerLimits: ALL,
  ListScreeningCases: ["analyst", "compliance-officer", "supervisor"],
  ResolveScreeningMatch: ["compliance-officer"],
  ApproveScreeningDismissal: ["compliance-officer", "supervisor"],
  RequestCustomerChange: ["compliance-officer", "operations"],
  ApproveCustomerChange: ["supervisor"],
  RejectCustomerChange: ["supervisor"],
  ListCustomerChanges: ["compliance-officer", "operations", "supervisor"],
  GetPayment: ALL,
  ListPayments: ALL,
  GetAccount: ALL,
  ListEntries: ALL,
  ListAlerts: ["analyst", "compliance-officer", "supervisor"],
  GetAlert: ["analyst", "compliance-officer", "supervisor"],
  AssignAlert: ["analyst", "compliance-officer", "supervisor"],
  CloseAlert: ["analyst", "compliance-officer", "supervisor"],
  EscalateAlert: ["analyst", "compliance-officer", "supervisor"],
  GetTriageDraft: ["analyst", "compliance-officer", "supervisor"],
  DraftStr: ["analyst", "compliance-officer"],
  GetStr: ["analyst", "compliance-officer"],
  ListStrs: ["analyst", "compliance-officer"],
  ApproveStr: ["compliance-officer"],
  RejectStr: ["compliance-officer"],
  WithdrawStr: ["analyst", "compliance-officer"],
  ExportStr: ["compliance-officer"],
};
// Who reads every STR at the staff API (StrReaders); others see their own.
const STR_READERS = ["compliance-officer"];
// The AML service's compliance officer register (aml.compliance_officers).
const CO_REGISTER = new Set(["compliance1", "compliance2"]);
const MAKER: Record<number, string[]> = {
  [ChangeKind.LIMIT_OVERRIDE]: ["operations"],
  [ChangeKind.TIER_CHANGE]: ["operations"],
  [ChangeKind.CONTACT_CHANGE]: ["operations"],
  [ChangeKind.FREEZE_LIFT]: ["compliance-officer"],
  [ChangeKind.EDD_CLEAR]: ["compliance-officer"],
};

// ---------------------------------------------------------------- state

export const C1 = "0198c000-0000-7000-8000-0000000000c1";
export const C2 = "0198c000-0000-7000-8000-0000000000c2";
export const A1 = "0198d000-0000-7000-8000-0000000000a1";
export const P1 = "0198e000-0000-7000-8000-0000000000b1";
export const AL_OPEN = "0198aa00-0000-7000-8000-0000000000e1";
export const AL_REVIEW = "0198aa00-0000-7000-8000-0000000000e2";
export const AL_ESC_ANALYST = "0198aa00-0000-7000-8000-0000000000e3";
export const AL_ESC_CO = "0198aa00-0000-7000-8000-0000000000e4";
export const STR_ANALYST = "0198ab00-0000-7000-8000-0000000000f1";
export const STR_CO = "0198ab00-0000-7000-8000-0000000000f2";
// Typed by a person, but still attacker-influenced as far as the console is concerned.
export const XSS_NARRATIVE = `Nine cash deposits just under 10,000 AED in 24h <img src=x onerror="document.title='pwned'"><script>document.title='pwned'</script>`;

interface Issued {
  user: string;
  exp: number;
  refresh: string;
}

function fixtures() {
  const now = Date.now();
  const hour = 3600_000;
  const actor = (u: string) => `user:${USERS[u]!.sub}`;
  const cases: ScreeningCase[] = [
    create(ScreeningCaseSchema, {
      id: "0198f000-0000-7000-8000-000000000051",
      customerId: C2,
      state: ScreeningCaseState.OPEN,
      band: ScreeningBand.STRONG,
      score: 0.93,
      listEntryId: "UN-QDi.001",
      listVersion: "2026-12-01",
      openedAt: timestampFromDate(new Date(now - 2 * hour)),
    }),
    create(ScreeningCaseSchema, {
      id: "0198f000-0000-7000-8000-000000000052",
      customerId: C1,
      state: ScreeningCaseState.DISMISSAL_REQUESTED,
      band: ScreeningBand.POTENTIAL,
      score: 0.71,
      listEntryId: "UAE-LT-0042",
      listVersion: "2026-12-01",
      openedAt: timestampFromDate(new Date(now - 5 * hour)),
      decidedBy: actor("compliance1"),
      decidedAt: timestampFromDate(new Date(now - 4 * hour)),
    }),
  ];
  const changes: CustomerChange[] = [
    create(CustomerChangeSchema, {
      id: "0198f100-0000-7000-8000-000000000061",
      customerId: C1,
      kind: ChangeKind.LIMIT_OVERRIDE,
      state: ChangeState.PENDING,
      change: { case: "limitOverride", value: { kind: LimitKind.DAILY_OUTFLOW, currency: "AED", amountMinor: 5_000_000n } },
      reasonCode: "customer_request",
      requestedBy: actor("ops1"),
      requestedAt: timestampFromDate(new Date(now - hour)),
      expiresAt: timestampFromDate(new Date(now + 23 * hour)),
    }),
    create(CustomerChangeSchema, {
      id: "0198f100-0000-7000-8000-000000000062",
      customerId: C1,
      kind: ChangeKind.TIER_CHANGE,
      state: ChangeState.PENDING,
      change: { case: "tierChange", value: { newTier: "premium" } },
      reasonCode: "income_verified",
      requestedBy: actor("ops1"),
      requestedAt: timestampFromDate(new Date(now - 30 * hour)),
      // Past its expiry but not yet swept: approving it is refused.
      expiresAt: timestampFromDate(new Date(now - 6 * hour)),
    }),
  ];
  const ts = (ms: number) => timestampFromDate(new Date(now - ms));
  const alert = (id: string, rule: string, status: AlertStatus, assignedTo: string, evidence: string[], reason: string) =>
    create(AlertSchema, {
      alertId: id, rule, customerId: C1, customerIds: rule === "ring" ? [C1, C2] : [C1], windowStart: ts(30 * hour), windowEnd: ts(6 * hour),
      evidenceEventIds: evidence, reason, version: 1, status, assignedTo, createdAt: ts(5 * hour), updatedAt: ts(4 * hour),
    });
  const alerts: Alert[] = [
    alert(AL_OPEN, "structuring", AlertStatus.OPEN, "", [`${P1}:in`, "0198e000-0000-7000-8000-0000000000b2:in"], "9 cash deposits between 9,000.00 and 9,999.00 AED in 24h, total 87,300.00 AED"),
    alert(AL_REVIEW, "rapid_in_out", AlertStatus.UNDER_REVIEW, actor("compliance1"), [`${P1}:in`, `${P1}:out`], "50,000.00 AED in and 49,500.00 AED out within 2h"),
    alert(AL_ESC_ANALYST, "ring", AlertStatus.ESCALATED, actor("analyst1"), ["0198e000-0000-7000-8000-0000000000b3:out"], "3 customers moved 120,000.00 AED in a cycle"),
    alert(AL_ESC_CO, "structuring", AlertStatus.ESCALATED, actor("compliance1"), ["0198e000-0000-7000-8000-0000000000b4:in"], "6 deposits under threshold, total 58,000.00 AED"),
  ];
  const history = new Map<string, AlertEvent[]>(alerts.map((a) => [a.alertId, [create(AlertEventSchema, { kind: AlertEventKind.RAISED, toStatus: AlertStatus.OPEN, version: 1, service: "aml", actor: "system:aml-engine", at: ts(5 * hour) })]]));
  const str = (id: string, alertId: string, by: string, narrative: string) =>
    create(StrCaseSchema, { strId: id, alertId, typology: "STRUCTURING", narrative, alertReason: "as raised", evidenceEventIds: alerts.find((a) => a.alertId === alertId)!.evidenceEventIds, state: StrState.DRAFTED, draftedBy: actor(by), draftedAt: ts(2 * hour) });
  const strs: StrCase[] = [
    str(STR_ANALYST, AL_ESC_ANALYST, "analyst1", XSS_NARRATIVE),
    str(STR_CO, AL_ESC_CO, "compliance1", "Deposits structured to stay under the reporting threshold."),
  ];
  const exports = new Map<string, StrExport[]>();
  // The agent's draft for the alert under review, made from an older version
  // of it (stale). One point carries markup, which must stay text. AL_OPEN has
  // none, so the case view says so.
  alerts[1]!.version = 2; // assigned since it was raised
  const drafts = new Map<string, TriageDraft>([
    [
      AL_REVIEW,
      create(TriageDraftSchema, {
        alertId: AL_REVIEW, alertVersion: 1, outcome: TriageOutcome.DRAFTED, riskLevel: TriageRisk.HIGH,
        recommendedAction: TriageAction.ESCALATE, confidence: 0.82,
        rationale: [
          create(TriagePointSchema, { point: "C1 received 50,000.00 AED and sent 49,500.00 AED out within 2h (E1, E2).", evidenceEventIds: [`${P1}:in`, `${P1}:out`] }),
          create(TriagePointSchema, { point: XSS_NARRATIVE, evidenceEventIds: [] }),
        ],
        references: { C1: C1, E1: `${P1}:in`, E2: `${P1}:out` },
        model: "deepseek/deepseek-flash", promptVersion: "triage-v1", createdAt: ts(3 * hour),
      }),
    ],
  ]);
  return { cases, changes, alerts, history, strs, exports, drafts };
}

let state = fixtures();
let settings = { idleTimeoutSeconds: 600, tokenTtlSeconds: 300 };
const codes = new Map<string, { user: string; challenge: string; nonce: string; redirect: string }>();
const tokens = new Map<string, Issued>();
const refreshTokens = new Map<string, string>(); // refresh -> user
const stats = { authRequests: [] as Record<string, string>[], tokenGrants: [] as string[], logouts: [] as Record<string, string>[], apiCalls: [] as { rpc: string; user: string }[], exports: [] as { strId: string; sha256: string }[] };

function reset(body: Partial<typeof settings>) {
  state = fixtures();
  settings = { idleTimeoutSeconds: body.idleTimeoutSeconds ?? 600, tokenTtlSeconds: body.tokenTtlSeconds ?? 300 };
  codes.clear();
  tokens.clear();
  refreshTokens.clear();
  stats.authRequests = [];
  stats.tokenGrants = [];
  stats.logouts = [];
  stats.apiCalls = [];
  stats.exports = [];
}

// ---------------------------------------------------------------- tokens

const b64u = (v: string | Buffer) => Buffer.from(v).toString("base64url");

function jwt(claims: Record<string, unknown>): string {
  // Not signed: this server recognises its own tokens by exact match.
  return `${b64u(JSON.stringify({ alg: "RS256", typ: "JWT", kid: "mock" }))}.${b64u(JSON.stringify(claims))}.${b64u(randomBytes(32))}`;
}

function issue(user: string, nonce: string | null) {
  const u = USERS[user]!;
  const iat = Math.floor(Date.now() / 1000);
  const exp = iat + settings.tokenTtlSeconds;
  const access = jwt({
    iss: ISSUER, aud: ["mizan-staff-api"], azp: CLIENT_ID, typ: "Bearer", sub: u.sub, preferred_username: user,
    realm_access: { roles: [...u.roles, "default-roles-mizan-staff"] }, iat, exp, jti: randomUUID(),
  });
  const id = jwt({ iss: ISSUER, aud: CLIENT_ID, azp: CLIENT_ID, typ: "ID", sub: u.sub, nonce: nonce ?? undefined, iat, exp });
  const refresh = b64u(randomBytes(24));
  tokens.set(access, { user, exp: exp * 1000, refresh });
  refreshTokens.set(refresh, user);
  return { access_token: access, id_token: id, refresh_token: refresh, token_type: "Bearer", expires_in: settings.tokenTtlSeconds, scope: "openid" };
}

// ---------------------------------------------------------------- HTTP helpers

async function body(req: IncomingMessage): Promise<string> {
  let s = "";
  for await (const chunk of req) {
    s += chunk;
    if (s.length > 65536) throw new Error("too large");
  }
  return s;
}

function send(res: ServerResponse, status: number, type: string, data: string | Buffer, headers: Record<string, string> = {}) {
  res.writeHead(status, { "content-type": type, "cache-control": "no-store", ...headers });
  res.end(data);
}

const esc = (s: string) => s.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);

const STATIC: Record<string, [string, string]> = {
  "/": ["index.html", "text/html; charset=utf-8"],
  "/index.html": ["index.html", "text/html; charset=utf-8"],
  "/app.js": ["app.js", "text/javascript; charset=utf-8"],
  "/app.css": ["app.css", "text/css; charset=utf-8"],
};

const AUTH = "/realms/mizan-staff/protocol/openid-connect";

// ---------------------------------------------------------------- staff API

function caller(ctx: HandlerContext, rpc: string): { user: string; sub: string; roles: string[] } {
  const auth = ctx.requestHeader.get("authorization") ?? "";
  const m = /^Bearer (\S+)$/.exec(auth);
  const t = m?.[1] ? tokens.get(m[1]) : undefined;
  if (!t || t.exp <= Date.now()) throw new ConnectError("unauthenticated", Code.Unauthenticated);
  const u = USERS[t.user]!;
  stats.apiCalls.push({ rpc, user: t.user });
  if (!u.roles.some((r) => POLICY[rpc]?.includes(r))) throw new ConnectError("permission denied", Code.PermissionDenied);
  return { user: t.user, sub: u.sub, roles: u.roles };
}

// As Kong's gRPC-Web route delivers a refusal: no grpc-status-details-bin
// (the grpc-web plugin drops it), the reason leading the message as the
// staff API writes it, "<REASON>: <message>" (docs/design/staff-api.md).
function refused(code: Code, reason: string, message: string): ConnectError {
  return new ConnectError(`${reason}: ${message}`, code);
}

// ---------------------------------------------------------------- AML (the AML service's rules, as in internal/aml)

const amlRefused = refused;
const LIVE = new Set([StrState.DRAFTED, StrState.APPROVED, StrState.EXPORTED]);

function findAlert(id: string): Alert {
  const a = state.alerts.find((x) => x.alertId === id);
  if (!a) throw amlRefused(Code.NotFound, "ALERT_NOT_FOUND", "no such alert");
  return a;
}

function findStr(id: string): StrCase {
  const s = state.strs.find((x) => x.strId === id);
  if (!s) throw amlRefused(Code.NotFound, "STR_NOT_FOUND", "no such STR");
  return s;
}

function changeAlert(a: Alert, kind: AlertEventKind, to: AlertStatus, who: string, extra: { assignedTo?: string; closeReason?: CloseReason } = {}) {
  state.history.get(a.alertId)!.push(create(AlertEventSchema, { kind, fromStatus: a.status, toStatus: to, version: a.version, service: "staffapi", actor: who, at: timestampFromDate(new Date()), ...extra }));
  a.status = to;
  a.updatedAt = timestampFromDate(new Date());
}

function coRegistered(user: string) {
  if (!CO_REGISTER.has(user)) throw amlRefused(Code.PermissionDenied, "NOT_COMPLIANCE_OFFICER", "not a registered compliance officer");
}

/** The staff API's filter: only STR readers see other people's reports. */
function visible(me: { sub: string; roles: string[] }, s: StrCase): boolean {
  return me.roles.some((r) => STR_READERS.includes(r)) || s.draftedBy === `user:${me.sub}`;
}

function goamlXml(s: StrCase): Uint8Array {
  const x = (v: string) => v.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
  return new TextEncoder().encode(
    `<?xml version="1.0" encoding="UTF-8"?>\n<report><rentity_id>MOCK-ENTITY</rentity_id><submission_code>E</submission_code><report_code>STR</report_code>` +
      `<entity_reference>${x(s.strId)}</entity_reference><reason>${x(s.narrative)}</reason><report_indicators><indicator>${x(s.typology)}</indicator></report_indicators></report>\n`,
  );
}

const amlImpl = {
  listAlerts(req: { statuses: AlertStatus[]; assignedTo: string; customerId: string }, ctx: HandlerContext) {
    caller(ctx, "ListAlerts");
    return {
      alerts: state.alerts.filter((a) => (!req.statuses.length || req.statuses.includes(a.status)) && (!req.assignedTo || a.assignedTo === req.assignedTo) && (!req.customerId || a.customerIds.includes(req.customerId))),
      nextPageToken: "",
    };
  },
  getAlert(req: { alertId: string }, ctx: HandlerContext) {
    caller(ctx, "GetAlert");
    const a = findAlert(req.alertId);
    return { alert: a, history: state.history.get(a.alertId) ?? [] };
  },
  getTriageDraft(req: { alertId: string }, ctx: HandlerContext) {
    caller(ctx, "GetTriageDraft");
    const a = findAlert(req.alertId);
    const d = state.drafts.get(a.alertId);
    if (!d) throw amlRefused(Code.NotFound, "TRIAGE_DRAFT_NOT_FOUND", "the alert has no triage draft yet");
    return { draft: d, alertVersion: a.version, stale: d.alertVersion !== a.version };
  },
  assignAlert(req: { alertId: string; assignee: string }, ctx: HandlerContext) {
    const me = caller(ctx, "AssignAlert");
    const a = findAlert(req.alertId);
    if (a.status !== AlertStatus.OPEN && a.status !== AlertStatus.UNDER_REVIEW) throw amlRefused(Code.FailedPrecondition, "ALERT_STATUS", "alert is not open or under review");
    const to = req.assignee || `user:${me.sub}`;
    changeAlert(a, AlertEventKind.ASSIGNED, AlertStatus.UNDER_REVIEW, `user:${me.sub}`, { assignedTo: to });
    a.assignedTo = to;
    return { alert: a };
  },
  closeAlert(req: { alertId: string; reason: CloseReason }, ctx: HandlerContext) {
    const me = caller(ctx, "CloseAlert");
    const a = findAlert(req.alertId);
    if (!req.reason) throw amlRefused(Code.InvalidArgument, "INVALID_REQUEST", "reason is required");
    if (a.status === AlertStatus.ESCALATED) {
      if (state.strs.some((s) => s.alertId === a.alertId && LIVE.has(s.state))) throw amlRefused(Code.FailedPrecondition, "ALERT_HAS_LIVE_STR", "alert has a live STR");
    } else if (a.status !== AlertStatus.OPEN && a.status !== AlertStatus.UNDER_REVIEW) {
      throw amlRefused(Code.FailedPrecondition, "ALERT_STATUS", "alert cannot be closed");
    }
    changeAlert(a, AlertEventKind.CLOSED, AlertStatus.CLOSED_NO_ACTION, `user:${me.sub}`, { closeReason: req.reason });
    a.closeReason = req.reason;
    return { alert: a };
  },
  escalateAlert(req: { alertId: string }, ctx: HandlerContext) {
    const me = caller(ctx, "EscalateAlert");
    const a = findAlert(req.alertId);
    if (a.status !== AlertStatus.OPEN && a.status !== AlertStatus.UNDER_REVIEW) throw amlRefused(Code.FailedPrecondition, "ALERT_STATUS", "alert cannot be escalated");
    changeAlert(a, AlertEventKind.ESCALATED, AlertStatus.ESCALATED, `user:${me.sub}`);
    return { alert: a };
  },
  draftStr(req: { alertId: string; typology: string; narrative: string }, ctx: HandlerContext) {
    const me = caller(ctx, "DraftStr");
    const a = findAlert(req.alertId);
    if (!/^[A-Z0-9_]{1,20}$/.test(req.typology)) throw amlRefused(Code.InvalidArgument, "INVALID_REQUEST", "typology must be 1 to 20 of A-Z, 0-9 and _");
    if (!req.narrative.trim() || [...req.narrative].length > 3000 || /[\u0000-\u0008\u000b-\u001f\u007f]/.test(req.narrative)) {
      throw amlRefused(Code.InvalidArgument, "INVALID_REQUEST", "narrative must be 1 to 3000 characters, with no control characters but newline and tab");
    }
    if (a.status !== AlertStatus.ESCALATED) throw amlRefused(Code.FailedPrecondition, "ALERT_STATUS", "alert is not escalated");
    if (state.strs.some((s) => s.alertId === a.alertId && LIVE.has(s.state))) throw amlRefused(Code.FailedPrecondition, "ALERT_HAS_LIVE_STR", "alert has a live STR");
    const s = create(StrCaseSchema, {
      strId: randomUUID(), alertId: a.alertId, typology: req.typology, narrative: req.narrative, alertReason: a.reason, evidenceEventIds: [...a.evidenceEventIds],
      state: StrState.DRAFTED, draftedBy: `user:${me.sub}`, draftedAt: timestampFromDate(new Date()),
    });
    state.strs.unshift(s);
    return { str: s };
  },
  getStr(req: { strId: string }, ctx: HandlerContext) {
    const me = caller(ctx, "GetStr");
    const s = findStr(req.strId);
    if (!visible(me, s)) throw amlRefused(Code.NotFound, "STR_NOT_FOUND", "no such STR");
    return { str: s, exports: state.exports.get(s.strId) ?? [] };
  },
  listStrs(req: { alertId: string; states: StrState[] }, ctx: HandlerContext) {
    const me = caller(ctx, "ListStrs");
    return { strs: state.strs.filter((s) => (!req.alertId || s.alertId === req.alertId) && (!req.states.length || req.states.includes(s.state)) && visible(me, s)) };
  },
  approveStr(req: { strId: string }, ctx: HandlerContext) {
    const me = caller(ctx, "ApproveStr");
    coRegistered(me.user);
    const s = findStr(req.strId);
    if (s.state !== StrState.DRAFTED) throw amlRefused(Code.FailedPrecondition, "STR_STATE", "STR is not drafted");
    if (s.draftedBy === `user:${me.sub}`) throw amlRefused(Code.PermissionDenied, "SEPARATION_OF_DUTIES", "the drafter may not decide the STR");
    s.state = StrState.APPROVED;
    s.approvedBy = `user:${me.sub}`;
    s.approvedAt = timestampFromDate(new Date());
    return { str: s };
  },
  rejectStr(req: { strId: string; reason: StrEndReason }, ctx: HandlerContext) {
    const me = caller(ctx, "RejectStr");
    coRegistered(me.user);
    const s = findStr(req.strId);
    if (!req.reason) throw amlRefused(Code.InvalidArgument, "INVALID_REQUEST", "reason is required");
    if (s.state !== StrState.DRAFTED) throw amlRefused(Code.FailedPrecondition, "STR_STATE", "STR is not drafted");
    if (s.draftedBy === `user:${me.sub}`) throw amlRefused(Code.PermissionDenied, "SEPARATION_OF_DUTIES", "the drafter may not decide the STR");
    s.state = StrState.REJECTED;
    s.decidedBy = `user:${me.sub}`;
    s.decidedAt = timestampFromDate(new Date());
    s.endReason = req.reason;
    return { str: s };
  },
  withdrawStr(req: { strId: string; reason: StrEndReason }, ctx: HandlerContext) {
    const me = caller(ctx, "WithdrawStr");
    const s = findStr(req.strId);
    if (!req.reason) throw amlRefused(Code.InvalidArgument, "INVALID_REQUEST", "reason is required");
    if (s.state === StrState.DRAFTED) {
      if (s.draftedBy !== `user:${me.sub}`) throw amlRefused(Code.PermissionDenied, "SEPARATION_OF_DUTIES", "only the drafter withdraws a draft");
    } else if (s.state === StrState.APPROVED) {
      coRegistered(me.user);
    } else {
      throw amlRefused(Code.FailedPrecondition, "STR_STATE", "STR cannot be withdrawn");
    }
    s.state = StrState.WITHDRAWN;
    s.decidedBy = `user:${me.sub}`;
    s.decidedAt = timestampFromDate(new Date());
    s.endReason = req.reason;
    return { str: s };
  },
  exportStr(req: { strId: string }, ctx: HandlerContext) {
    const me = caller(ctx, "ExportStr");
    coRegistered(me.user);
    const s = findStr(req.strId);
    if (s.state !== StrState.APPROVED && s.state !== StrState.EXPORTED) throw amlRefused(Code.FailedPrecondition, "STR_STATE", "STR is not approved");
    const xml = goamlXml(s);
    const sha = createHash("sha256").update(xml).digest("hex");
    const now = timestampFromDate(new Date());
    const list = state.exports.get(s.strId) ?? [];
    list.push(create(StrExportSchema, { xmlSha256: sha, xmlBytes: xml.length, exportedBy: `user:${me.sub}`, exportedAt: now }));
    state.exports.set(s.strId, list);
    if (s.state === StrState.APPROVED) {
      s.state = StrState.EXPORTED;
      s.exportedAt = now;
    }
    stats.exports.push({ strId: s.strId, sha256: sha });
    return { str: s, xml, xmlSha256: sha };
  },
};

const customers: Record<string, ReturnType<typeof create<typeof CustomerSchema>>> = {
  [C1]: create(CustomerSchema, {
    id: C1, status: CustomerStatus.ACTIVE, tier: "standard", fullNameMasked: "A*** K*** <b>M***</b>", mobileMasked: "+9715*****678",
    emailMasked: "a***@example.invalid", nationality: "AE", screeningStatus: ScreeningStatus.CLEAR, kycState: KycState.VERIFIED,
  }),
  [C2]: create(CustomerSchema, {
    id: C2, status: CustomerStatus.SUSPENDED, tier: "standard", fullNameMasked: "R*** S***", mobileMasked: "+9715*****001",
    emailMasked: "r***@example.invalid", nationality: "GB", screeningStatus: ScreeningStatus.POTENTIAL_MATCH, kycState: KycState.VERIFIED,
  }),
};

function customer(id: string) {
  const c = customers[id];
  if (!c) throw refused(Code.NotFound, "CUSTOMER_NOT_FOUND", "customer not found");
  return c;
}

const staffImpl = {
  getCustomer(req: { customerId: string }, ctx: HandlerContext) {
    caller(ctx, "GetCustomer");
    return { customer: customer(req.customerId) };
  },
  getKycStatus(req: { customerId: string }, ctx: HandlerContext) {
    caller(ctx, "GetKycStatus");
    const c = customer(req.customerId);
    return {
      state: c.kycState, customerStatus: c.status,
      accounts: req.customerId === C1 ? [{ ledgerAccountId: A1, ibanMasked: "AE07****3456", currency: "AED", productCode: "current" }] : [],
    };
  },
  getCustomerLimits(req: { customerId: string }, ctx: HandlerContext) {
    caller(ctx, "GetCustomerLimits");
    customer(req.customerId);
    return { tier: "standard", limits: [{ kind: LimitKind.DAILY_OUTFLOW, currency: "AED", amountMinor: 2_000_000n, overridden: false, tierAmountMinor: 2_000_000n }] };
  },
  listScreeningCases(req: { state: ScreeningCaseState; customerId: string }, ctx: HandlerContext) {
    caller(ctx, "ListScreeningCases");
    return { cases: state.cases.filter((c) => (!req.state || c.state === req.state) && (!req.customerId || c.customerId === req.customerId)) };
  },
  resolveScreeningMatch(req: { caseId: string; decision: ScreeningDecision }, ctx: HandlerContext) {
    const me = caller(ctx, "ResolveScreeningMatch");
    const c = state.cases.find((x) => x.id === req.caseId);
    if (!c) throw refused(Code.NotFound, "SCREENING_CASE_NOT_FOUND", "screening case not found");
    if (c.state !== ScreeningCaseState.OPEN) throw refused(Code.FailedPrecondition, "SCREENING_CASE_STATE_NOT_ALLOWED", "case is not open");
    c.state = req.decision === ScreeningDecision.CONFIRM ? ScreeningCaseState.CONFIRMED : ScreeningCaseState.DISMISSAL_REQUESTED;
    c.decidedBy = `user:${me.sub}`;
    c.decidedAt = timestampFromDate(new Date());
    return { screeningCase: c };
  },
  approveScreeningDismissal(req: { caseId: string }, ctx: HandlerContext) {
    const me = caller(ctx, "ApproveScreeningDismissal");
    const c = state.cases.find((x) => x.id === req.caseId);
    if (!c) throw refused(Code.NotFound, "SCREENING_CASE_NOT_FOUND", "screening case not found");
    if (c.state !== ScreeningCaseState.DISMISSAL_REQUESTED) throw refused(Code.FailedPrecondition, "SCREENING_CASE_STATE_NOT_ALLOWED", "no dismissal to approve");
    if (c.decidedBy === `user:${me.sub}`) throw refused(Code.PermissionDenied, "SAME_MAKER_AND_CHECKER", "the approver asked for the dismissal");
    c.state = ScreeningCaseState.DISMISSED;
    c.approvedBy = `user:${me.sub}`;
    return { screeningCase: c };
  },
  requestCustomerChange(req: { idempotencyKey: string; customerId: string; change: CustomerChange["change"]; reasonCode: string }, ctx: HandlerContext) {
    const me = caller(ctx, "RequestCustomerChange");
    customer(req.customerId);
    const kind = { limitOverride: ChangeKind.LIMIT_OVERRIDE, tierChange: ChangeKind.TIER_CHANGE, freezeLift: ChangeKind.FREEZE_LIFT, eddClear: ChangeKind.EDD_CLEAR, contactChange: ChangeKind.CONTACT_CHANGE }[req.change.case ?? "x" as never] ?? ChangeKind.UNSPECIFIED;
    if (!me.roles.some((r) => MAKER[kind]?.includes(r))) throw new ConnectError("permission denied", Code.PermissionDenied);
    if (!/^[A-Za-z0-9_.:-]{1,128}$/.test(req.idempotencyKey)) throw refused(Code.InvalidArgument, "INVALID_REQUEST", "idempotency_key");
    if (!/^[a-z][a-z0-9_]{0,63}$/.test(req.reasonCode)) throw refused(Code.InvalidArgument, "INVALID_REQUEST", "reason_code: a code");
    if (state.changes.some((c) => c.customerId === req.customerId && c.kind === kind && c.state === ChangeState.PENDING && c.expiresAt && Number(c.expiresAt.seconds) * 1000 > Date.now())) {
      throw refused(Code.FailedPrecondition, "CHANGE_ALREADY_PENDING", "a change of this kind is pending");
    }
    const c = create(CustomerChangeSchema, {
      id: randomUUID(), customerId: req.customerId, kind, state: ChangeState.PENDING, change: req.change, reasonCode: req.reasonCode,
      requestedBy: `user:${me.sub}`, requestedAt: timestampFromDate(new Date()), expiresAt: timestampFromDate(new Date(Date.now() + 86400_000)),
    });
    state.changes.unshift(c);
    return { change: c, replayed: false };
  },
  approveCustomerChange(req: { changeId: string }, ctx: HandlerContext) {
    const me = caller(ctx, "ApproveCustomerChange");
    const c = decidable(req.changeId, me.sub);
    c.state = ChangeState.APPROVED;
    c.decidedBy = `user:${me.sub}`;
    return { change: c };
  },
  rejectCustomerChange(req: { changeId: string; reasonCode: string }, ctx: HandlerContext) {
    const me = caller(ctx, "RejectCustomerChange");
    const c = decidable(req.changeId, me.sub);
    c.state = ChangeState.REJECTED;
    c.decidedBy = `user:${me.sub}`;
    c.decisionReason = req.reasonCode;
    return { change: c };
  },
  listCustomerChanges(req: { customerId: string; state: ChangeState }, ctx: HandlerContext) {
    caller(ctx, "ListCustomerChanges");
    return { changes: state.changes.filter((c) => (!req.state || c.state === req.state) && (!req.customerId || c.customerId === req.customerId)) };
  },
  getPayment(req: { paymentId: string }, ctx: HandlerContext) {
    caller(ctx, "GetPayment");
    if (req.paymentId !== P1) throw new ConnectError("payment not found", Code.NotFound);
    return { payment: payment() };
  },
  listPayments(req: { customerId: string }, ctx: HandlerContext) {
    caller(ctx, "ListPayments");
    if (req.customerId === C2) return { payments: suspendedPayments(), nextPageToken: "" };
    return { payments: req.customerId === C1 ? [payment()] : [], nextPageToken: "" };
  },
  getAccount(req: { accountId: string }, ctx: HandlerContext) {
    caller(ctx, "GetAccount");
    if (req.accountId !== A1) throw new ConnectError("account not found", Code.NotFound);
    return {
      account: {
        id: A1, code: `cust:${C1}:AED`, type: AccountType.LIABILITY, accountClass: AccountClass.CUSTOMER, currency: "AED", customerId: C1,
        productCode: "current", status: AccountStatus.ACTIVE, postedBalanceMinor: 1_234_567n, pendingBalanceMinor: 10_000n, availableBalanceMinor: 1_224_567n,
      },
    };
  },
  listEntries(req: { accountId: string }, ctx: HandlerContext) {
    caller(ctx, "ListEntries");
    if (req.accountId !== A1) throw new ConnectError("account not found", Code.NotFound);
    return {
      items: [{
        entry: { accountId: A1, side: EntrySide.CREDIT, amountMinor: 50_000n, currency: "AED" }, transactionId: "0198e100-0000-7000-8000-000000000001",
        kind: TransactionKind.POSTED, code: "transfer", description: "Internal transfer", postedAt: timestampFromDate(new Date()),
      }],
      nextPageToken: "",
    };
  },
};

function decidable(id: string, sub: string): CustomerChange {
  const c = state.changes.find((x) => x.id === id);
  if (!c) throw refused(Code.NotFound, "CHANGE_REQUEST_NOT_FOUND", "change request not found");
  if (c.state !== ChangeState.PENDING) throw refused(Code.FailedPrecondition, "CHANGE_REQUEST_STATE_NOT_ALLOWED", "already decided");
  if (c.expiresAt && Number(c.expiresAt.seconds) * 1000 <= Date.now()) throw refused(Code.FailedPrecondition, "CHANGE_REQUEST_EXPIRED", "change request expired");
  if (c.requestedBy === `user:${sub}`) throw refused(Code.PermissionDenied, "SAME_MAKER_AND_CHECKER", "the approver made the request");
  return c;
}

// C2's outbound payments around the opening of its case (two hours ago,
// fixtures): one sent a minute after (may have left: listed), one voided
// (stopped: not listed), one an hour before (outside the window: not listed).
export const P_SLIPPED = "0198d000-0000-7000-8000-0000000000d2";
function suspendedPayments() {
  const opened = Date.now() - 2 * 3600_000;
  const out = (id: string, st: PaymentState, minutes: number) => ({
    id, kind: PaymentKind.OUTBOUND, state: st, amountMinor: 75_000n, currency: "AED", customerId: C2,
    createdAt: timestampFromDate(new Date(opened + minutes * 60_000)),
  });
  return [
    out(P_SLIPPED, PaymentState.SENT, 1),
    out("0198d000-0000-7000-8000-0000000000d3", PaymentState.VOIDED, 0),
    out("0198d000-0000-7000-8000-0000000000d4", PaymentState.SETTLED, -60),
  ];
}

function payment() {
  return {
    id: P1, kind: PaymentKind.INTERNAL, state: PaymentState.SETTLED, amountMinor: 50_000n, currency: "AED", customerId: C1, debtorAccountId: A1,
    // Attacker-controlled text: the console must show it as text.
    reference: `rent <img src=x onerror="document.title='pwned'"><script>document.title='pwned'</script>`,
    createdAt: timestampFromDate(new Date()),
  };
}

const grpcWeb = connectNodeAdapter({
  routes: (router) => router.service(StaffService, { ...staffImpl, ...amlImpl } as never),
  grpcWeb: true,
  connect: false,
  grpc: false,
  requestPathPrefix: "/api",
});

// ---------------------------------------------------------------- server

const server = createServer(async (req, res) => {
  try {
    const url = new URL(req.url ?? "/", ORIGIN);
    if (url.pathname.startsWith("/api/")) return grpcWeb(req, res);

    if (req.method === "GET" && url.pathname in STATIC) {
      const [file, type] = STATIC[url.pathname]!;
      return send(res, 200, type, readFileSync(join(consoleDir, "dist", file)), {
        "content-security-policy": CSP, "x-content-type-options": "nosniff", "referrer-policy": "no-referrer", "x-frame-options": "DENY",
      });
    }
    if (url.pathname === "/config.json") {
      return send(res, 200, "application/json", JSON.stringify({ issuer: ISSUER, clientId: CLIENT_ID, apiBaseUrl: `${ORIGIN}/api`, idleTimeoutSeconds: settings.idleTimeoutSeconds }), {
        "content-security-policy": CSP,
      });
    }

    // Keycloak stand-in.
    if (req.method === "GET" && url.pathname === `${AUTH}/auth`) {
      const p = Object.fromEntries(url.searchParams);
      stats.authRequests.push(p);
      if (p["client_id"] !== CLIENT_ID || p["redirect_uri"] !== REDIRECT || p["response_type"] !== "code" || p["code_challenge_method"] !== "S256" || !p["code_challenge"] || !p["state"]) {
        return send(res, 400, "text/plain", "invalid authorization request");
      }
      const hidden = ["state", "nonce", "code_challenge", "redirect_uri"].map((k) => `<input type="hidden" name="${k}" value="${esc(p[k] ?? "")}">`).join("");
      const buttons = Object.keys(USERS).map((u) => `<button name="user" value="${u}">${u}</button>`).join(" ");
      return send(res, 200, "text/html; charset=utf-8", `<!doctype html><title>Mock Keycloak</title><h1>Mock Keycloak: mizan-staff</h1><form method="post" action="${AUTH}/login">${hidden}${buttons}</form>`);
    }
    if (req.method === "POST" && url.pathname === `${AUTH}/login`) {
      const p = new URLSearchParams(await body(req));
      const user = p.get("user") ?? "";
      if (!USERS[user]) return send(res, 400, "text/plain", "unknown user");
      const code = b64u(randomBytes(24));
      codes.set(code, { user, challenge: p.get("code_challenge") ?? "", nonce: p.get("nonce") ?? "", redirect: p.get("redirect_uri") ?? "" });
      const back = new URL(REDIRECT);
      back.searchParams.set("code", code);
      back.searchParams.set("state", p.get("state") ?? "");
      res.writeHead(302, { location: back.toString() });
      return res.end();
    }
    if (req.method === "POST" && url.pathname === `${AUTH}/token`) {
      const p = new URLSearchParams(await body(req));
      const grant = p.get("grant_type") ?? "";
      stats.tokenGrants.push(grant);
      const fail = (error: string) => send(res, 400, "application/json", JSON.stringify({ error }));
      if (p.get("client_id") !== CLIENT_ID) return fail("unauthorized_client");
      if (grant === "authorization_code") {
        const c = codes.get(p.get("code") ?? "");
        codes.delete(p.get("code") ?? "");
        if (!c || c.redirect !== p.get("redirect_uri")) return fail("invalid_grant");
        const verifier = p.get("code_verifier") ?? "";
        if (createHash("sha256").update(verifier).digest("base64url") !== c.challenge) return fail("invalid_grant");
        return send(res, 200, "application/json", JSON.stringify(issue(c.user, c.nonce)));
      }
      if (grant === "refresh_token") {
        const rt = p.get("refresh_token") ?? "";
        const user = refreshTokens.get(rt);
        refreshTokens.delete(rt); // rotation: each refresh token works once
        if (!user) return fail("invalid_grant");
        // Stricter than Keycloak, so the test can tell the console really
        // switched tokens: the access token issued with this refresh token
        // stops working now.
        for (const [t, v] of tokens) if (v.refresh === rt) tokens.delete(t);
        return send(res, 200, "application/json", JSON.stringify(issue(user, null)));
      }
      return fail("unsupported_grant_type");
    }
    if (req.method === "POST" && url.pathname === `${AUTH}/logout`) {
      const p = Object.fromEntries(new URLSearchParams(await body(req)));
      stats.logouts.push({ client_id: p["client_id"] ?? "", post_logout_redirect_uri: p["post_logout_redirect_uri"] ?? "", has_id_token_hint: p["id_token_hint"] ? "yes" : "no" });
      if (p["client_id"] !== CLIENT_ID || p["post_logout_redirect_uri"] !== REDIRECT) return send(res, 400, "text/plain", "bad logout");
      for (const [t, v] of tokens) if (USERS[v.user]) tokens.delete(t);
      res.writeHead(302, { location: REDIRECT });
      return res.end();
    }

    // Test control.
    if (req.method === "POST" && url.pathname === "/__mock/reset") {
      reset(JSON.parse((await body(req)) || "{}"));
      return send(res, 200, "application/json", "{}");
    }
    if (req.method === "POST" && url.pathname === "/__mock/revoke") {
      tokens.clear();
      refreshTokens.clear();
      return send(res, 200, "application/json", "{}");
    }
    if (req.method === "GET" && url.pathname === "/__mock/stats") return send(res, 200, "application/json", JSON.stringify(stats));
    return send(res, 404, "text/plain", "not found");
  } catch (e) {
    return send(res, 500, "text/plain", e instanceof Error ? e.message : "error");
  }
});

server.listen(PORT, "127.0.0.1", () => {
  process.stdout.write(`mock staff API, Keycloak and console on ${ORIGIN}\n`);
});
