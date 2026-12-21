// Payment lookup and ledger account entries (read only).

import { PaymentKind, PaymentState, type Payment } from "../../gen/mizan/payments/v1/payments_pb.ts";
import { AccountClass, AccountStatus, AccountType, EntrySide, StatusReason, TransactionKind } from "../../gen/mizan/ledger/v1/ledger_pb.ts";
import { facts, h, replace, table } from "../dom.ts";
import { date, enumLabel, money, ts, UUID_RE } from "../format.ts";
import type { Ctx } from "../context.ts";
import { lookupForm, run, section } from "./common.ts";

export function paymentRows(ctx: Ctx, ps: Payment[]) {
  return ps.map((p) => [
    h("span", { class: "mono" }, p.id),
    enumLabel(PaymentKind, p.kind),
    enumLabel(PaymentState, p.state),
    money(p.amountMinor, p.currency),
    p.debtorAccountId ? h("button", { type: "button", class: "link", onClick: () => ctx.go("ledger", p.debtorAccountId) }, p.debtorAccountId) : "",
    p.creditorAccountId ? h("button", { type: "button", class: "link", onClick: () => ctx.go("ledger", p.creditorAccountId) }, p.creditorAccountId) : "",
    // Free text from the payer: shown as text only.
    p.reference,
    p.rejectReason,
    ts(p.createdAt),
  ]);
}

export const PAYMENT_HEADERS = ["Payment", "Kind", "State", "Amount", "Debtor account", "Creditor account", "Reference", "Reject reason", "Created"];

export function paymentsView(ctx: Ctx, customerId?: string): HTMLElement {
  const one = h("div", { id: "payment-result" });
  const list = h("div", { id: "payments-result" });
  const getOne = (id: string, b: HTMLButtonElement) =>
    run(ctx, b, async () => {
      const res = await ctx.api.getPayment({ paymentId: id });
      replace(one, res.payment ? table(PAYMENT_HEADERS, paymentRows(ctx, [res.payment]), "") : h("p", {}, "Not found."));
    });
  let next = "";
  let current = "";
  const more = h("button", { type: "button", disabled: true }, "More");
  const listFor = (id: string, b: HTMLButtonElement | null, append = false) =>
    run(ctx, b, async () => {
      if (!append) {
        next = "";
        current = id;
      }
      const res = await ctx.api.listPayments({ customerId: current, pageSize: 50, pageToken: next });
      next = res.nextPageToken;
      more.disabled = next === "";
      const rows = paymentRows(ctx, res.payments);
      if (append) {
        const tbody = list.querySelector("tbody");
        if (tbody) for (const r of rows) tbody.appendChild(h("tr", {}, ...r.map((c) => h("td", {}, c))));
      } else {
        replace(list, table(PAYMENT_HEADERS, rows, "No payments."));
      }
    });
  more.addEventListener("click", () => void listFor(current, more, true));
  if (customerId) void listFor(customerId, null);
  return h(
    "div",
    {},
    h("h1", {}, "Payments"),
    section("Find a payment", lookupForm("Payment id", "payment", UUID_RE, (v, b) => void getOne(v, b)), one),
    section("A customer's payments", lookupForm("Customer id", "payments-customer", UUID_RE, (v, b) => void listFor(v, b), customerId ?? ""), list, more),
  );
}

export function ledgerView(ctx: Ctx, accountId?: string): HTMLElement {
  const out = h("div", { id: "ledger-result" });
  const more = h("button", { type: "button", disabled: true }, "More");
  let next = "";
  let current = "";
  const entryRows = (items: Awaited<ReturnType<Ctx["api"]["listEntries"]>>["items"]) =>
    items.map((i) => [
      ts(i.postedAt),
      date(i.effectiveDate),
      enumLabel(TransactionKind, i.kind),
      i.code,
      i.entry ? enumLabel(EntrySide, i.entry.side) : "",
      i.entry ? money(i.entry.amountMinor, i.entry.currency) : "",
      i.description,
      h("span", { class: "mono" }, i.transactionId),
    ]);
  const HEAD = ["Posted", "Effective", "Kind", "Code", "Side", "Amount", "Description", "Transaction"];
  const load = (id: string, b: HTMLButtonElement | null) =>
    run(ctx, b, async () => {
      current = id;
      const [acc, entries] = await Promise.all([ctx.api.getAccount({ accountId: id }), ctx.api.listEntries({ accountId: id, pageSize: 50 })]);
      next = entries.nextPageToken;
      more.disabled = next === "";
      const a = acc.account;
      replace(
        out,
        a
          ? section(
              "Account",
              facts([
                ["Id", a.id],
                ["Code", a.code],
                ["Type", enumLabel(AccountType, a.type)],
                ["Class", enumLabel(AccountClass, a.accountClass)],
                ["Product", a.productCode],
                ["Status", enumLabel(AccountStatus, a.status)],
                ["Status reason", a.statusReason ? enumLabel(StatusReason, a.statusReason) : ""],
                ["Posted balance", money(a.postedBalanceMinor, a.currency)],
                ["Pending", money(a.pendingBalanceMinor, a.currency)],
                ["Available", money(a.availableBalanceMinor, a.currency)],
                ["Balance as of", ts(a.balanceAsOf)],
              ]),
            )
          : null,
        section("Entries (newest first)", table(HEAD, entryRows(entries.items), "No entries.")),
      );
    });
  more.addEventListener("click", () =>
    void run(ctx, more, async () => {
      const res = await ctx.api.listEntries({ accountId: current, pageSize: 50, pageToken: next });
      next = res.nextPageToken;
      more.disabled = next === "";
      const tbody = out.querySelector("tbody:last-of-type");
      if (tbody) for (const r of entryRows(res.items)) tbody.appendChild(h("tr", {}, ...r.map((c) => h("td", {}, c))));
    }),
  );
  if (accountId) void load(accountId, null);
  return h("div", {}, h("h1", {}, "Ledger account"), lookupForm("Account id", "account", UUID_RE, (v, b) => void load(v, b), accountId ?? ""), out, more);
}
