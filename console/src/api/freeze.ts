// Payments that may have left after a sanctions suspension (issue #169,
// item 2; docs/design/payments.md, decision 66). Payments reads the
// originator in one step and sends in the next, so a suspension that commits
// between the two does not stop that payment. Staff check these and, for
// any that left, ask the beneficiary bank for a return (pacs.004).

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { PaymentKind, PaymentState, type Payment } from "../gen/mizan/payments/v1/payments_pb.ts";

/** Minutes before the suspension that are checked. */
export const FREEZE_WINDOW_MINUTES = 15;

// Never sent (created) or refused before the rail (rejected): nothing left Mizan.
const STOPPED = new Set([PaymentState.CREATED, PaymentState.REJECTED]);

// A voided payment normally never left (the rail refused it, or customers
// refused the originator before the send). The exception is a voided
// originator refusal: a crash right after a send leaves the payment held,
// and recovery's second originator read, refused after the freeze, voids it
// although the rail has it (docs/design/payments.md, failure table).
function mayHaveLeft(p: Payment): boolean {
  if (STOPPED.has(p.state)) return false;
  return p.state !== PaymentState.VOIDED || p.rejectReason.startsWith("originator_");
}

function windowStart(restrictedAt: Date): number {
  return restrictedAt.getTime() - FREEZE_WINDOW_MINUTES * 60_000;
}

/**
 * The outbound payments created from FREEZE_WINDOW_MINUTES before
 * restrictedAt onwards that may have left: held, sent, unknown, settled,
 * already returned, or voided for an originator refusal. A payment with no
 * creation time is kept.
 */
export function paymentsToCheck(ps: Payment[], restrictedAt: Date): Payment[] {
  const from = windowStart(restrictedAt);
  return ps.filter(
    (p) => p.kind === PaymentKind.OUTBOUND && mayHaveLeft(p) && (!p.createdAt || timestampDate(p.createdAt).getTime() >= from),
  );
}

type ListPayments = (req: { customerId: string; pageSize: number; pageToken: string }) => Promise<{ payments: Payment[]; nextPageToken: string }>;

/**
 * Pages through the customer's payments (newest first) until a page reaches
 * past the window or there are no more, at most maxPages pages. complete is
 * false when the limit stopped it first.
 */
export async function loadPaymentsToCheck(
  list: ListPayments,
  customerId: string,
  restrictedAt: Date,
  maxPages = 10,
): Promise<{ payments: Payment[]; complete: boolean }> {
  const from = windowStart(restrictedAt);
  const out: Payment[] = [];
  let token = "";
  for (let page = 0; page < maxPages; page++) {
    const res = await list({ customerId, pageSize: 100, pageToken: token });
    out.push(...paymentsToCheck(res.payments, restrictedAt));
    const last = res.payments.at(-1);
    const passed = last?.createdAt !== undefined && timestampDate(last.createdAt).getTime() < from;
    if (res.nextPageToken === "" || passed) return { payments: out, complete: true };
    token = res.nextPageToken;
  }
  return { payments: out, complete: false };
}
