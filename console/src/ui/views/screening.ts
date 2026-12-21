// The sanctions screening case queue: compliance confirms (freezes) or asks
// to dismiss; a second person approves a dismissal. For a suspended customer
// (open or confirmed case) it lists the outbound payments that may have left
// around the suspension (issue #169, item 2; src/api/freeze.ts).

import { ScreeningBand, ScreeningCaseState, ScreeningDecision, type ScreeningCase } from "../../gen/mizan/customers/v1/customers_pb.ts";
import { timestampDate } from "@bufbuild/protobuf/wkt";
import { FREEZE_WINDOW_MINUTES, loadPaymentsToCheck } from "../../api/freeze.ts";
import { isSelf } from "../../roles.ts";
import { h, replace, table } from "../dom.ts";
import { enumLabel, ts } from "../format.ts";
import type { Ctx } from "../context.ts";
import { notForRole, run, section } from "./common.ts";
import { PAYMENT_HEADERS, paymentRows } from "./money.ts";

export function screeningView(ctx: Ctx): HTMLElement {
  if (!ctx.can("listScreeningCases")) return h("div", {}, h("h1", {}, "Screening cases"), notForRole("The sanctions queue"));
  const out = h("div", { id: "screening-result" });
  const check = h("div", { id: "payments-to-check" });
  const showCheck = (c: ScreeningCase, b: HTMLButtonElement | null) =>
    run(ctx, b, async () => {
      if (!c.openedAt) throw new Error("the case has no opening time");
      const res = await loadPaymentsToCheck((req) => ctx.api.listPayments(req), c.customerId, timestampDate(c.openedAt));
      replace(
        check,
        section(
          "Payments to check",
          h(
            "p",
            {},
            `Outbound payments of customer ${c.customerId} created from ${FREEZE_WINDOW_MINUTES} minutes before the suspension (${ts(c.openedAt)}) that may have left. ` +
              "A payment that was sent may have left after the suspension: ask the beneficiary bank to return it (pacs.004).",
          ),
          table(PAYMENT_HEADERS, paymentRows(ctx, res.payments), "None: no outbound payment can have left."),
          res.complete ? null : h("p", { class: "role-note", role: "note" }, "Too many payments to page through here; see the customer's full list under Payments."),
        ),
      );
    });
  const state = h(
    "select",
    { id: "screening-state", name: "state" },
    ...[ScreeningCaseState.OPEN, ScreeningCaseState.DISMISSAL_REQUESTED, ScreeningCaseState.CONFIRMED, ScreeningCaseState.DISMISSED].map((s) =>
      h("option", { value: String(s) }, enumLabel(ScreeningCaseState, s)),
    ),
  );
  const load = () =>
    run(ctx, null, async () => {
      const res = await ctx.api.listScreeningCases({ state: Number(state.value) as ScreeningCaseState, pageSize: 100 });
      replace(out, casesTable(ctx, res.cases, () => void load(), (c, b) => void showCheck(c, b)));
    });
  state.addEventListener("change", () => void load());
  void load();
  return h("div", {}, h("h1", {}, "Screening cases (sanctions)"), h("label", { for: "screening-state" }, "State "), state, out, check);
}

type ShowCheck = (c: ScreeningCase, b: HTMLButtonElement | null) => void;

function casesTable(ctx: Ctx, cases: ScreeningCase[], refresh: () => void, showCheck: ShowCheck): HTMLElement {
  const me = ctx.staff().sub;
  const rows = cases.map((c) => [
    h("span", { class: "mono" }, c.id),
    h("button", { type: "button", class: "link", onClick: () => ctx.go("customers", c.customerId) }, c.customerId),
    enumLabel(ScreeningBand, c.band),
    c.score.toFixed(2),
    c.listEntryId,
    ts(c.openedAt),
    enumLabel(ScreeningCaseState, c.state),
    c.decidedBy ? (isSelf(c.decidedBy, me) ? "you" : c.decidedBy) : "",
    actions(ctx, c, me, refresh, showCheck),
    checkButton(ctx, c, showCheck),
  ]);
  return table(["Case", "Customer", "Band", "Score", "List entry", "Opened", "State", "Decided by", "", ""], rows, "No cases in this state.");
}

// An open or confirmed case means the customer is suspended since it opened.
function checkButton(ctx: Ctx, c: ScreeningCase, showCheck: ShowCheck): Node | string {
  if (!ctx.can("readPayments") || (c.state !== ScreeningCaseState.OPEN && c.state !== ScreeningCaseState.CONFIRMED)) return "";
  const b = h("button", { type: "button" }, "Payments to check");
  b.addEventListener("click", () => showCheck(c, b));
  return b;
}

function actions(ctx: Ctx, c: ScreeningCase, me: string, refresh: () => void, showCheck: ShowCheck): Node | string {
  if (c.state === ScreeningCaseState.OPEN && ctx.can("resolveScreeningMatch")) {
    const confirm = h("button", { type: "button", class: "danger" }, "Confirm match (freeze)");
    const sure = h("button", { type: "button", class: "danger", disabled: true }, "Yes, freeze now");
    const dismiss = h("button", { type: "button" }, "Request dismissal");
    // Confirming freezes the customer and their accounts at once: two clicks.
    confirm.addEventListener("click", () => {
      sure.disabled = false;
      sure.focus();
    });
    sure.addEventListener("click", () =>
      void run(ctx, sure, async () => {
        await ctx.api.resolveScreeningMatch({ caseId: c.id, decision: ScreeningDecision.CONFIRM });
        ctx.notice("Match confirmed. The customer and their accounts are frozen.");
        refresh();
        showCheck(c, null);
      }),
    );
    dismiss.addEventListener("click", () =>
      void run(ctx, dismiss, async () => {
        await ctx.api.resolveScreeningMatch({ caseId: c.id, decision: ScreeningDecision.DISMISS });
        ctx.notice("Dismissal requested. A second person must approve it.");
        refresh();
      }),
    );
    return h("span", { class: "actions" }, confirm, sure, dismiss);
  }
  if (c.state === ScreeningCaseState.DISMISSAL_REQUESTED && ctx.can("approveScreeningDismissal")) {
    if (isSelf(c.decidedBy, me)) return h("span", { class: "self-note" }, "You asked for this dismissal; another person must approve it.");
    const approve = h("button", { type: "button", class: "approve" }, "Approve dismissal");
    approve.addEventListener("click", () =>
      void run(ctx, approve, async () => {
        await ctx.api.approveScreeningDismissal({ caseId: c.id });
        ctx.notice("Dismissal approved.");
        refresh();
      }),
    );
    return approve;
  }
  return "";
}
