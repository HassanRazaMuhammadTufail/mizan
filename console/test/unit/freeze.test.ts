import assert from "node:assert/strict";
import { test } from "node:test";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { FREEZE_WINDOW_MINUTES, loadPaymentsToCheck, paymentsToCheck } from "../../src/api/freeze.ts";
import { PaymentKind, PaymentSchema, PaymentState, type Payment } from "../../src/gen/mizan/payments/v1/payments_pb.ts";

const MIN = 60_000;
const at = new Date("2026-12-20T10:00:00Z");

function pay(id: string, kind: PaymentKind, state: PaymentState, minutesFromFreeze: number, rejectReason = ""): Payment {
  return create(PaymentSchema, { id, kind, state, rejectReason, createdAt: timestampFromDate(new Date(at.getTime() + minutesFromFreeze * MIN)) });
}

test("the window is 15 minutes", () => {
  assert.equal(FREEZE_WINDOW_MINUTES, 15);
});

test("payments to check: outbound, from 15 minutes before the suspension, that may have left", () => {
  const ps = [
    pay("after-sent", PaymentKind.OUTBOUND, PaymentState.SENT, 1),
    pay("just-before-settled", PaymentKind.OUTBOUND, PaymentState.SETTLED, -2),
    pay("held", PaymentKind.OUTBOUND, PaymentState.HELD, -5),
    pay("unknown", PaymentKind.OUTBOUND, PaymentState.UNKNOWN, -14),
    pay("returned", PaymentKind.OUTBOUND, PaymentState.RETURNED, -10),
    pay("edge", PaymentKind.OUTBOUND, PaymentState.SETTLED, -15),
    // Voided for the originator refusal: a crash right after a send leaves it
    // held, and recovery's second originator read voids it though the rail has it.
    pay("voided-originator", PaymentKind.OUTBOUND, PaymentState.VOIDED, 0, "originator_customer_frozen"),
    // Stopped, or never left:
    pay("voided", PaymentKind.OUTBOUND, PaymentState.VOIDED, 0, "rail_rejected"),
    pay("rejected", PaymentKind.OUTBOUND, PaymentState.REJECTED, -1),
    pay("created", PaymentKind.OUTBOUND, PaymentState.CREATED, -1),
    // Not outbound: the money stays in Mizan.
    pay("internal", PaymentKind.INTERNAL, PaymentState.SETTLED, -1),
    pay("inbound", PaymentKind.INBOUND, PaymentState.SETTLED, -1),
    // Before the window.
    pay("old", PaymentKind.OUTBOUND, PaymentState.SETTLED, -16),
  ];
  assert.deepEqual(
    paymentsToCheck(ps, at).map((p) => p.id),
    ["after-sent", "just-before-settled", "held", "unknown", "returned", "edge", "voided-originator"],
  );
});

test("a payment with no creation time is listed, not dropped", () => {
  const p = create(PaymentSchema, { id: "no-time", kind: PaymentKind.OUTBOUND, state: PaymentState.SENT });
  assert.deepEqual(paymentsToCheck([p], at).map((x) => x.id), ["no-time"]);
});

test("loading pages until the window is passed", async () => {
  const pages: Record<string, { payments: Payment[]; nextPageToken: string }> = {
    "": { payments: [pay("a", PaymentKind.OUTBOUND, PaymentState.SENT, 3), pay("b", PaymentKind.INTERNAL, PaymentState.SETTLED, 1)], nextPageToken: "p2" },
    p2: { payments: [pay("c", PaymentKind.OUTBOUND, PaymentState.SETTLED, -3), pay("d", PaymentKind.OUTBOUND, PaymentState.SETTLED, -20)], nextPageToken: "p3" },
    p3: { payments: [pay("e", PaymentKind.OUTBOUND, PaymentState.SETTLED, -30)], nextPageToken: "" },
  };
  const asked: { customerId: string; pageToken: string }[] = [];
  const res = await loadPaymentsToCheck(async (req) => {
    asked.push({ customerId: req.customerId, pageToken: req.pageToken });
    return pages[req.pageToken]!;
  }, "cust-1", at);
  assert.deepEqual(res.payments.map((p) => p.id), ["a", "c"]);
  assert.equal(res.complete, true);
  // p3 is never asked for: p2 already reached past the window (newest first).
  assert.deepEqual(asked, [{ customerId: "cust-1", pageToken: "" }, { customerId: "cust-1", pageToken: "p2" }]);
});

test("loading stops at the page limit and says it is incomplete", async () => {
  let calls = 0;
  const res = await loadPaymentsToCheck(async () => {
    calls++;
    return { payments: [pay(`p${calls}`, PaymentKind.OUTBOUND, PaymentState.SENT, 5)], nextPageToken: "more" };
  }, "cust-1", at, 3);
  assert.equal(calls, 3);
  assert.equal(res.complete, false);
  assert.deepEqual(res.payments.map((p) => p.id), ["p1", "p2", "p3"]);
});
