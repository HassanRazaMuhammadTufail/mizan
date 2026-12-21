// The sanctions screening case queue: compliance confirms (freezes) or asks
// to dismiss; a second person approves a dismissal.

import { ScreeningBand, ScreeningCaseState, ScreeningDecision, type ScreeningCase } from "../../gen/mizan/customers/v1/customers_pb.ts";
import { isSelf } from "../../roles.ts";
import { h, replace, table } from "../dom.ts";
import { enumLabel, ts } from "../format.ts";
import type { Ctx } from "../context.ts";
import { notForRole, run } from "./common.ts";

export function screeningView(ctx: Ctx): HTMLElement {
  if (!ctx.can("listScreeningCases")) return h("div", {}, h("h1", {}, "Screening cases"), notForRole("The sanctions queue"));
  const out = h("div", { id: "screening-result" });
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
      replace(out, casesTable(ctx, res.cases, () => void load()));
    });
  state.addEventListener("change", () => void load());
  void load();
  return h("div", {}, h("h1", {}, "Screening cases (sanctions)"), h("label", { for: "screening-state" }, "State "), state, out);
}

function casesTable(ctx: Ctx, cases: ScreeningCase[], refresh: () => void): HTMLElement {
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
    actions(ctx, c, me, refresh),
  ]);
  return table(["Case", "Customer", "Band", "Score", "List entry", "Opened", "State", "Decided by", ""], rows, "No cases in this state.");
}

function actions(ctx: Ctx, c: ScreeningCase, me: string, refresh: () => void): Node | string {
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
