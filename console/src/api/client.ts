// The staff API client: gRPC-Web (binary protobuf) through Kong's grpc-web
// plugin, with the person's access token on every call.

import { Code, ConnectError, createClient, type Client, type Interceptor } from "@connectrpc/connect";
import { createGrpcWebTransport } from "@connectrpc/connect-web";
import { ErrorInfoSchema } from "../gen/google/rpc/error_details_pb.ts";
import { StaffService } from "../gen/mizan/staff/v1/staff_pb.ts";

export type StaffClient = Client<typeof StaffService>;

export interface TokenSource {
  accessToken(): string | null;
  /** Called once when the server says the token is not good; true if a new one was obtained. */
  refreshNow(): Promise<boolean>;
}

export function authInterceptor(tokens: TokenSource): Interceptor {
  return (next) => async (req) => {
    let token = tokens.accessToken();
    if (!token && (await tokens.refreshNow())) token = tokens.accessToken();
    // Never sent without a token; reported as UNAUTHENTICATED like a server refusal.
    if (!token) throw new ConnectError("not signed in", Code.Unauthenticated);
    req.header.set("authorization", `Bearer ${token}`);
    try {
      return await next(req);
    } catch (e) {
      // One retry with a fresh token if the server says the token is bad
      // (it may have expired in flight). Never more than one.
      if (e instanceof ConnectError && e.code === Code.Unauthenticated && (await tokens.refreshNow())) {
        const fresh = tokens.accessToken();
        if (fresh) {
          req.header.set("authorization", `Bearer ${fresh}`);
          return await next(req);
        }
      }
      throw e;
    }
  };
}

export function newStaffClient(baseUrl: string, tokens: TokenSource, fetchFn: typeof fetch = fetch): StaffClient {
  const transport = createGrpcWebTransport({
    baseUrl,
    useBinaryFormat: true,
    interceptors: [authInterceptor(tokens)],
    // No cookies: identity is the bearer token only.
    fetch: (input, init) => fetchFn(input, { ...init, credentials: "omit", cache: "no-store", redirect: "error" }),
    defaultTimeoutMs: 15_000,
  });
  return createClient(StaffService, transport);
}

/** What the console shows when a call fails. All fields are plain text. */
export interface UiError {
  /** gRPC code name, e.g. "permission_denied". */
  code: string;
  /** The backend's ErrorInfo reason, e.g. "SAME_MAKER_AND_CHECKER", if any. */
  reason: string | null;
  /** A sentence for the person. */
  text: string;
  /** The server's own message, shortened; shown as text, never as markup. */
  detail: string;
  /** True when the person must sign in again. */
  signIn: boolean;
}

const REASON_TEXT: Record<string, string> = {
  SAME_MAKER_AND_CHECKER: "You made this request, so a different person must approve it.",
  CHANGE_REQUEST_EXPIRED: "This request has expired and can no longer be approved.",
  CHANGE_REQUEST_STATE_NOT_ALLOWED: "This request has already been decided.",
  CHANGE_REQUEST_NOT_FOUND: "No such change request.",
  CHANGE_ALREADY_PENDING: "A change of this kind is already waiting for approval for this customer.",
  CHANGE_NOT_ALLOWED: "This change is not allowed for this customer now.",
  SCREENING_CASE_NOT_FOUND: "No such screening case.",
  SCREENING_CASE_STATE_NOT_ALLOWED: "This case is no longer in a state that allows that decision.",
  CUSTOMER_NOT_FOUND: "No customer with that id.",
  IDEMPOTENCY_KEY_REUSED: "This request id was already used. Try again.",
  INVALID_REQUEST: "The request was not valid.",
  // The AML service (domain aml.mizan).
  ALERT_NOT_FOUND: "No such alert.",
  ALERT_STATUS: "The alert's status does not allow this.",
  ALERT_HAS_LIVE_STR: "This alert has a report in progress, so it cannot be closed or drafted again.",
  STR_NOT_FOUND: "No such report.",
  STR_STATE: "The report's state does not allow this.",
  SEPARATION_OF_DUTIES: "You drafted this report, so a different compliance officer must decide it (only the drafter withdraws a draft).",
  NOT_COMPLIANCE_OFFICER: "You are not in the compliance officer register.",
  EVIDENCE_NOT_REPORTABLE: "The alert's evidence cannot be reported as it is.",
  REPORTING_NOT_CONFIGURED: "Reporting is not configured, so the report cannot be exported.",
  STAFF_ONLY: "Only staff may do this.",
};

const CODE_TEXT: Partial<Record<Code, string>> = {
  [Code.PermissionDenied]: "Your role does not allow this.",
  [Code.NotFound]: "Not found.",
  [Code.InvalidArgument]: "The request was not valid.",
  [Code.FailedPrecondition]: "Not possible in the current state.",
  [Code.Unavailable]: "The service is unavailable. Try again shortly.",
  [Code.DeadlineExceeded]: "The service took too long to answer.",
  [Code.ResourceExhausted]: "Too many requests. Wait a minute and try again.",
  [Code.Internal]: "Internal error. The call was refused; nothing was changed by the console.",
};

function codeName(c: Code): string {
  return (Code[c] ?? "unknown").replace(/([a-z])([A-Z])/g, "$1_$2").toLowerCase();
}

/** toUiError turns any thrown value into something safe to show. */
export function toUiError(e: unknown): UiError {
  if (!(e instanceof ConnectError)) {
    return { code: "unknown", reason: null, text: "Unexpected error.", detail: "", signIn: false };
  }
  if (e.code === Code.Unauthenticated) {
    return { code: "unauthenticated", reason: null, text: "Your session has ended. Sign in again.", detail: "", signIn: true };
  }
  let reason: string | null = null;
  try {
    const info = e.findDetails(ErrorInfoSchema)[0];
    if (info && REASON.test(info.reason)) reason = info.reason;
  } catch {
    reason = null;
  }
  // Through Kong's gRPC-Web route the details are dropped; the staff API
  // also puts the reason at the start of the message, "<REASON>: <message>"
  // (docs/design/staff-api.md, "Errors").
  const lead = REASON_LEAD.exec(e.rawMessage);
  if (reason === null && lead) reason = lead[1]!;
  const message = lead && lead[1] === reason ? e.rawMessage.slice(lead[0].length) : e.rawMessage;
  const text = (reason && REASON_TEXT[reason]) || CODE_TEXT[e.code] || "The request was refused.";
  return { code: codeName(e.code), reason, text, detail: message.slice(0, 200), signIn: false };
}

/** An ErrorInfo reason: an upper-case code. */
const REASON = /^[A-Z][A-Z0-9_]{0,63}$/;
/** The reason leading a staff API status message: "<REASON>: " or the whole message. */
const REASON_LEAD = /^([A-Z][A-Z0-9_]{0,63})(?:: |$)/;
