// AML alert queue, case view with the agent's draft, and STR approvals.
// Written against AmlApi (src/api/aml.ts). In the product build that API is
// AmlNotBuilt, so these screens show the NOT BUILT state, never data.

import { NotBuiltError, type AgentDraft, type AmlAlert, type AmlCase, type StrApproval } from "../../api/aml.ts";
import { facts, h, replace, table } from "../dom.ts";
import type { Ctx } from "../context.ts";
import { notForRole, run, section } from "./common.ts";

export function notBuilt(): HTMLElement {
  return h(
    "div",
    { class: "not-built", role: "note", data: { state: "not-built" } },
    h("strong", {}, "NOT BUILT: AML service API not exposed through the staff API yet"),
    h(
      "p",
      {},
      "The AML service has rules and the goAML export but no API the staff API can front. This screen is wired to a typed interface and will show real alerts, cases and the agent's draft once that API exists. It never shows sample data.",
    ),
  );
}

async function guarded(ctx: Ctx, out: HTMLElement, fn: () => Promise<void>): Promise<void> {
  try {
    await fn();
  } catch (e) {
    if (e instanceof NotBuiltError) replace(out, notBuilt());
    else ctx.fail(e);
  }
}

function alertsTable(ctx: Ctx, alerts: AmlAlert[], open: (caseId: string) => void): HTMLElement {
  void ctx;
  return table(
    ["Alert", "Customer", "Rule", "Score", "State", "Raised", ""],
    alerts.map((a) => [a.id, a.customerId, a.ruleCode, a.score.toFixed(2), a.state, a.raisedAt.toISOString(), h("button", { type: "button", class: "link", onClick: () => open(a.id) }, "Open case")]),
    "No alerts.",
  );
}

/** The agent's draft: model output, shown strictly as text and labelled as a draft. */
export function draftView(d: AgentDraft | null): HTMLElement {
  if (!d) return h("p", { class: "empty" }, "No draft yet.");
  return section(
    "Agent's draft (for a person to review; the agent cannot act)",
    facts([
      ["Recommendation", d.recommendation.replace(/_/g, " ")],
      ["Model", d.model],
      ["Generated", d.generatedAt.toISOString()],
      ["Evidence", d.evidenceIds.join(", ")],
    ]),
    h("pre", { class: "draft" }, d.narrative),
  );
}

function caseView(c: AmlCase): HTMLElement {
  return section(
    `Case ${c.id}`,
    facts([
      ["Customer", c.customerId],
      ["Alerts", c.alertIds.join(", ")],
      ["State", c.state.replace(/_/g, " ")],
      ["Assignee", c.assignee],
    ]),
    draftView(c.draft),
  );
}

export function amlAlertsView(ctx: Ctx): HTMLElement {
  if (!ctx.can("amlAlerts")) return h("div", {}, h("h1", {}, "AML alerts"), notForRole("The AML alert queue"));
  const out = h("div", { id: "aml-alerts-result" });
  const detail = h("div", { id: "aml-case" });
  const open = (id: string) =>
    void guarded(ctx, detail, async () => {
      replace(detail, caseView(await ctx.aml.getCase(id)));
    });
  void guarded(ctx, out, async () => {
    replace(out, alertsTable(ctx, await ctx.aml.listAlerts(), open));
  });
  return h("div", {}, h("h1", {}, "AML alerts and cases"), out, detail);
}

export function strView(ctx: Ctx): HTMLElement {
  if (!ctx.can("strApprovals")) return h("div", {}, h("h1", {}, "STR approvals"), notForRole("STR approval"));
  const out = h("div", { id: "aml-str-result" });
  const render = (items: StrApproval[]) =>
    table(
      ["Report", "Case", "Prepared by", "Prepared", "State", ""],
      items.map((s) => {
        const approve = h("button", { type: "button", class: "approve" }, "Approve report");
        approve.addEventListener("click", () =>
          void run(ctx, approve, async () => {
            await guarded(ctx, out, async () => {
              await ctx.aml.approveStr(s.id);
            });
          }),
        );
        return [s.id, s.caseId, s.preparedBy, s.preparedAt.toISOString(), s.state.replace(/_/g, " "), s.state === "awaiting_approval" ? approve : ""];
      }),
      "No reports awaiting approval.",
    );
  void guarded(ctx, out, async () => {
    replace(out, render(await ctx.aml.listStrApprovals()));
  });
  return h("div", {}, h("h1", {}, "Suspicious transaction reports: approvals"), out);
}
