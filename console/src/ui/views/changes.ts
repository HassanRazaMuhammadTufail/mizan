// The maker-checker approvals queue for customer changes.

import { ChangeKind, ChangeState, LimitKind, type CustomerChange } from "../../gen/mizan/customers/v1/customers_pb.ts";
import { isSelf } from "../../roles.ts";
import { h, replace, table } from "../dom.ts";
import { enumLabel, money, REASON_RE, ts } from "../format.ts";
import type { Ctx } from "../context.ts";
import { notForRole, run } from "./common.ts";

function summary(c: CustomerChange): string {
  switch (c.change.case) {
    case "limitOverride": {
      const v = c.change.value;
      return v.remove ? `remove ${enumLabel(LimitKind, v.kind)} override` : `${enumLabel(LimitKind, v.kind)} to ${money(v.amountMinor, v.currency)}`;
    }
    case "tierChange":
      return `tier to ${c.change.value.newTier}`;
    case "contactChange":
      // The customers service returns what it stores for the request; the
      // console shows only which fields change, not the values.
      return [c.change.value.mobile ? "mobile" : "", c.change.value.email ? "email" : ""].filter(Boolean).join(" and ") + " change";
    case "freezeLift":
      return c.screeningCaseId ? `lift freeze (case ${c.screeningCaseId})` : "lift freeze";
    case "eddClear":
      return "clear EDD";
    default:
      return "";
  }
}

/** changesTable renders changes with the checker's actions where the person may take them. */
export function changesTable(ctx: Ctx, changes: CustomerChange[], refresh: () => void): HTMLElement {
  const me = ctx.staff().sub;
  const checker = ctx.can("decideCustomerChange");
  const rows = changes.map((c) => {
    const mine = isSelf(c.requestedBy, me);
    let actions: Node | string = "";
    if (c.state === ChangeState.PENDING && checker) {
      if (mine) {
        actions = h("span", { class: "self-note" }, "You made this request; another supervisor must decide it.");
      } else {
        const reason = h("input", { name: "reject-reason", maxlength: 64, autocomplete: "off", placeholder: "reason_code", aria: { label: "Rejection reason code" } });
        const approve = h("button", { type: "button", class: "approve" }, "Approve");
        const reject = h("button", { type: "button", class: "reject" }, "Reject");
        approve.addEventListener("click", () =>
          void run(ctx, approve, async () => {
            await ctx.api.approveCustomerChange({ changeId: c.id });
            ctx.notice("Change approved and applied.");
            refresh();
          }),
        );
        reject.addEventListener("click", () => {
          const code = reason.value.trim();
          if (!REASON_RE.test(code)) {
            reason.setAttribute("aria-invalid", "true");
            reason.focus();
            return;
          }
          void run(ctx, reject, async () => {
            await ctx.api.rejectCustomerChange({ changeId: c.id, reasonCode: code });
            ctx.notice("Change rejected.");
            refresh();
          });
        });
        actions = h("span", { class: "actions" }, approve, reason, reject);
      }
    }
    return [
      h("span", { class: "mono" }, c.id),
      enumLabel(ChangeKind, c.kind),
      summary(c),
      h("button", { type: "button", class: "link", onClick: () => ctx.go("customers", c.customerId) }, c.customerId),
      mine ? "you" : c.requestedBy,
      ts(c.requestedAt),
      ts(c.expiresAt),
      enumLabel(ChangeState, c.state),
      actions,
    ];
  });
  return h(
    "div",
    { class: "changes" },
    table(["Id", "Kind", "Change", "Customer", "Requested by", "Requested", "Expires", "State", ""], rows, "No change requests."),
  );
}

export function changesView(ctx: Ctx): HTMLElement {
  if (!ctx.can("listCustomerChanges")) return h("div", {}, h("h1", {}, "Approvals queue"), notForRole("The approvals queue"));
  const out = h("div", { id: "changes-result" });
  const state = h(
    "select",
    { id: "changes-state", name: "state" },
    ...[ChangeState.PENDING, ChangeState.APPROVED, ChangeState.REJECTED, ChangeState.EXPIRED].map((s) => h("option", { value: String(s) }, enumLabel(ChangeState, s))),
  );
  const load = () =>
    run(ctx, null, async () => {
      const res = await ctx.api.listCustomerChanges({ state: Number(state.value) as ChangeState, pageSize: 100 });
      replace(out, changesTable(ctx, res.changes, () => void load()));
    });
  state.addEventListener("change", () => void load());
  void load();
  const intro = ctx.can("decideCustomerChange")
    ? "Approve or reject changes other people requested."
    : "Only a supervisor approves or rejects. You can see the queue.";
  return h("div", {}, h("h1", {}, "Approvals queue (customer changes)"), h("p", { class: "hint" }, intro), h("label", { for: "changes-state" }, "State "), state, out);
}
