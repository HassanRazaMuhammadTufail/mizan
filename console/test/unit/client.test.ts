import assert from "node:assert/strict";
import { test } from "node:test";
import { Code, ConnectError, createClient, createRouterTransport } from "@connectrpc/connect";
import { ErrorInfoSchema } from "../../src/gen/google/rpc/error_details_pb.ts";
import { StaffService } from "../../src/gen/mizan/staff/v1/staff_pb.ts";
import { authInterceptor, toUiError, type TokenSource } from "../../src/api/client.ts";

function source(initial: string | null, next: string | null = null) {
  let token = initial;
  let refreshes = 0;
  const s: TokenSource = {
    accessToken: () => token,
    refreshNow: async () => {
      refreshes++;
      if (next === null) return false;
      token = next;
      return true;
    },
  };
  return { s, refreshes: () => refreshes };
}

function client(tokens: TokenSource, handler: (auth: string | null) => void) {
  const transport = createRouterTransport(
    (router) =>
      router.service(StaffService, {
        getCustomer(_req: unknown, ctx: { requestHeader: Headers }) {
          handler(ctx.requestHeader.get("authorization"));
          return { customer: { id: "c" } };
        },
      } as never),
    { transport: { interceptors: [authInterceptor(tokens)] } },
  );
  return createClient(StaffService, transport);
}

test("every call carries the bearer token", async () => {
  const seen: (string | null)[] = [];
  await client(source("t1").s, (a) => seen.push(a)).getCustomer({ customerId: "c" });
  assert.deepEqual(seen, ["Bearer t1"]);
});

test("UNAUTHENTICATED is retried once with a refreshed token", async () => {
  const seen: (string | null)[] = [];
  const src = source("old", "new");
  await client(src.s, (a) => {
    seen.push(a);
    if (a === "Bearer old") throw new ConnectError("unauthenticated", Code.Unauthenticated);
  }).getCustomer({ customerId: "c" });
  assert.deepEqual(seen, ["Bearer old", "Bearer new"]);
  assert.equal(src.refreshes(), 1);
});

test("no second retry, and no call at all without a token", async () => {
  const seen: (string | null)[] = [];
  const src = source("old", "new");
  await assert.rejects(
    client(src.s, (a) => {
      seen.push(a);
      throw new ConnectError("unauthenticated", Code.Unauthenticated);
    }).getCustomer({ customerId: "c" }),
    (e) => e instanceof ConnectError && e.code === Code.Unauthenticated,
  );
  assert.equal(seen.length, 2);
  const none: (string | null)[] = [];
  await assert.rejects(
    client(source(null).s, (a) => none.push(a)).getCustomer({ customerId: "c" }),
    (e) => e instanceof ConnectError && e.code === Code.Unauthenticated && toUiError(e).signIn,
  );
  assert.equal(none.length, 0);
});

test("toUiError reads the backend's ErrorInfo reason", () => {
  const e = new ConnectError("the approver made the request", Code.PermissionDenied, undefined, [
    { desc: ErrorInfoSchema, value: { reason: "SAME_MAKER_AND_CHECKER", domain: "customers.mizan" } },
  ]);
  assert.deepEqual(toUiError(e), {
    code: "permission_denied",
    reason: "SAME_MAKER_AND_CHECKER",
    text: "You made this request, so a different person must approve it.",
    detail: "the approver made the request",
    signIn: false,
  });
});

test("toUiError reads the reason from the message when Kong dropped the details", () => {
  const e = new ConnectError("SAME_MAKER_AND_CHECKER: the approver made the request", Code.PermissionDenied);
  assert.deepEqual(toUiError(e), {
    code: "permission_denied",
    reason: "SAME_MAKER_AND_CHECKER",
    text: "You made this request, so a different person must approve it.",
    detail: "the approver made the request",
    signIn: false,
  });
  assert.equal(toUiError(new ConnectError("STR_NOT_FOUND", Code.NotFound)).reason, "STR_NOT_FOUND");
  assert.equal(toUiError(new ConnectError("STR_NOT_FOUND", Code.NotFound)).detail, "");
  // Details win; the message prefix is still stripped from the detail when it says the same.
  const both = new ConnectError("ALERT_STATUS: closed", Code.FailedPrecondition, undefined, [
    { desc: ErrorInfoSchema, value: { reason: "ALERT_STATUS", domain: "aml.mizan" } },
  ]);
  assert.deepEqual([toUiError(both).reason, toUiError(both).detail], ["ALERT_STATUS", "closed"]);
  // Not a reason: lower case, markup, no ": " after the code.
  for (const m of ["permission denied", "<b>X</b>: y", "ALERT_STATUS:closed", "Alert_status: x"]) {
    assert.equal(toUiError(new ConnectError(m, Code.FailedPrecondition)).reason, null, m);
  }
});

test("toUiError: staff API refusal, session end, odd reasons, non-Connect errors", () => {
  assert.equal(toUiError(new ConnectError("permission denied", Code.PermissionDenied)).text, "Your role does not allow this.");
  assert.equal(toUiError(new ConnectError("x", Code.Unauthenticated)).signIn, true);
  const odd = new ConnectError("x", Code.FailedPrecondition, undefined, [{ desc: ErrorInfoSchema, value: { reason: "<script>" } }]);
  assert.equal(toUiError(odd).reason, null);
  assert.equal(toUiError(new Error("boom")).code, "unknown");
  assert.equal(toUiError(new ConnectError("x".repeat(500), Code.Internal)).detail.length, 200);
});

test("toUiError explains the AML service's separation of duties", () => {
  const e = new ConnectError("the drafter may not decide the STR", Code.PermissionDenied, undefined, [
    { desc: ErrorInfoSchema, value: { reason: "SEPARATION_OF_DUTIES", domain: "aml.mizan" } },
  ]);
  const u = toUiError(e);
  assert.equal(u.reason, "SEPARATION_OF_DUTIES");
  assert.match(u.text, /different compliance officer/);
});
