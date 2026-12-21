// AML alert queue, alert case view (evidence, history, the agent's draft,
// STR drafting) and the STR screen (approval queue, decisions, export).
//
// Everything here is ids, amounts, codes and times: the AML service holds no
// names. The one free text is an STR's narrative, typed by staff; it is
// shown only as text (a <pre>), like the agent's draft.

import { Code, ConnectError } from "@connectrpc/connect";
import { NARRATIVE_MAX, TYPOLOGY_RE, narrativeProblem, sha256Hex, strFileName, type AgentDraft } from "../../api/aml.ts";
import { AlertEventKind, AlertStatus, CloseReason, StrEndReason, StrState, type Alert, type AlertEvent, type StrCase, type StrExport } from "../../gen/mizan/aml/v1/aml_pb.ts";
import { isSelf } from "../../roles.ts";
import { facts, h, replace, table } from "../dom.ts";
import { saveFile } from "../download.ts";
import { enumLabel, ts } from "../format.ts";
import type { Ctx } from "../context.ts";
import { notForRole, run, section } from "./common.ts";

/** who shows a `user:<id>` actor, or "you" for the signed-in person. */
function who(ctx: Ctx, actor: string): string {
  if (!actor) return "";
  return isSelf(actor, ctx.staff().sub) ? "you" : actor;
}

function mono(text: string): HTMLElement {
  return h("span", { class: "mono" }, text);
}

/** A select of an enum's values (UNSPECIFIED first, as "choose"). */
function enumSelect(id: string, label: string, names: Record<number, string>, values: number[]): HTMLSelectElement {
  return h(
    "select",
    { id, name: id, aria: { label } },
    h("option", { value: "0" }, `${label}…`),
    ...values.map((v) => h("option", { value: String(v) }, enumLabel(names, v))),
  );
}

const LIVE_STR = new Set([StrState.DRAFTED, StrState.APPROVED, StrState.EXPORTED]);

// ---------------------------------------------------------------- alerts

const ALERT_FILTERS: [string, AlertStatus[]][] = [
  ["open and under review", [AlertStatus.OPEN, AlertStatus.UNDER_REVIEW]],
  ["open", [AlertStatus.OPEN]],
  ["under review", [AlertStatus.UNDER_REVIEW]],
  ["escalated", [AlertStatus.ESCALATED]],
  ["closed no action", [AlertStatus.CLOSED_NO_ACTION]],
  ["all", []],
];

export function amlAlertsView(ctx: Ctx, openId?: string): HTMLElement {
  if (!ctx.can("amlAlerts")) return h("div", {}, h("h1", {}, "AML alerts"), notForRole("The AML alert queue"));
  const out = h("div", { id: "aml-alerts-result" });
  const detail = h("div", { id: "aml-alert" });
  const filter = h("select", { id: "aml-alert-filter", name: "status" }, ...ALERT_FILTERS.map(([label], i) => h("option", { value: String(i) }, label)));
  const mine = h("input", { type: "checkbox", id: "aml-alert-mine", name: "mine" });
  let pageToken = "";

  const open = (id: string) => void loadAlert(ctx, id, detail, () => void load(false));
  const load = (more: boolean) =>
    run(ctx, null, async () => {
      if (!more) pageToken = "";
      const statuses = ALERT_FILTERS[Number(filter.value)]?.[1] ?? [];
      const res = await ctx.api.listAlerts({ statuses, assignedTo: mine.checked ? `user:${ctx.staff().sub}` : "", pageSize: 50, pageToken });
      pageToken = res.nextPageToken;
      const next = h("button", { type: "button", id: "aml-alerts-more", onClick: () => void load(true) }, "Next page");
      replace(out, alertsTable(ctx, res.alerts, open), pageToken ? next : null);
    });
  filter.addEventListener("change", () => void load(false));
  mine.addEventListener("change", () => void load(false));
  void load(false);
  if (openId) open(openId);
  return h(
    "div",
    {},
    h("h1", {}, "AML alerts"),
    h("p", { class: "hint" }, "Alerts carry ids, amounts and times only. Nothing here may be shared with the customer (tipping-off)."),
    h("div", { class: "fields" }, h("label", { for: "aml-alert-filter" }, "Status "), filter, h("label", { for: "aml-alert-mine" }, mine, "Assigned to me")),
    out,
    detail,
  );
}

function alertsTable(ctx: Ctx, alerts: Alert[], open: (id: string) => void): HTMLElement {
  return table(
    ["Alert", "Rule", "Lead customer", "Customers", "Window", "Status", "Assigned to", "Raised", ""],
    alerts.map((a) => [
      mono(a.alertId),
      a.rule,
      mono(a.customerId),
      String(a.customerIds.length),
      `${ts(a.windowStart)} to ${ts(a.windowEnd)}`,
      enumLabel(AlertStatus, a.status),
      who(ctx, a.assignedTo),
      ts(a.createdAt),
      h("button", { type: "button", class: "link", onClick: () => open(a.alertId) }, "Open"),
    ]),
    "No alerts.",
  );
}

async function loadAlert(ctx: Ctx, id: string, into: HTMLElement, refreshQueue: () => void): Promise<void> {
  await run(ctx, null, async () => {
    const [res, draft] = await Promise.all([ctx.api.getAlert({ alertId: id }), ctx.aml.draftFor(id)]);
    const alert = res.alert;
    if (!alert) return;
    const reload = () => {
      refreshQueue();
      void loadAlert(ctx, id, into, refreshQueue);
    };
    const strs = ctx.can("readStrs") ? (await ctx.api.listStrs({ alertId: id })).strs : null;
    replace(
      into,
      section(`Alert ${alert.alertId}`, alertFacts(ctx, alert), alertActions(ctx, alert, reload)),
      section("Evidence", evidence(alert.evidenceEventIds, alert.evidenceTruncated)),
      section("History", historyTable(ctx, res.history)),
      draftView(draft),
      strs === null ? null : strPanel(ctx, alert, strs, reload),
    );
  });
}

function alertFacts(ctx: Ctx, a: Alert): HTMLElement {
  return facts([
    ["Rule", a.rule],
    ["Status", enumLabel(AlertStatus, a.status)],
    ["What the rule saw", a.reason],
    ["Lead customer", mono(a.customerId)],
    ["Customers involved", a.customerIds.join(", ")],
    ["Window", `${ts(a.windowStart)} to ${ts(a.windowEnd)}`],
    ["Assigned to", who(ctx, a.assignedTo)],
    ["Close reason", a.closeReason ? enumLabel(CloseReason, a.closeReason) : ""],
    ["Version", String(a.version)],
    ["Raised", ts(a.createdAt)],
    ["Updated", ts(a.updatedAt)],
  ]);
}

function evidence(ids: string[], truncated: boolean): HTMLElement {
  return h(
    "div",
    { id: "aml-evidence" },
    table(["Movement (payment:direction)"], ids.map((e) => [mono(e)]), "No evidence."),
    truncated ? h("p", { class: "hint" }, "More evidence existed than the engine keeps; the list is truncated.") : null,
  );
}

function historyTable(ctx: Ctx, history: AlertEvent[]): HTMLElement {
  return table(
    ["When", "What", "From", "To", "Version", "Who", "Reason"],
    history.map((e) => [
      ts(e.at),
      enumLabel(AlertEventKind, e.kind),
      e.fromStatus ? enumLabel(AlertStatus, e.fromStatus) : "",
      enumLabel(AlertStatus, e.toStatus),
      String(e.version),
      e.actor.startsWith("user:") ? who(ctx, e.actor) : `${e.service} ${e.actor}`.trim(),
      e.closeReason ? enumLabel(CloseReason, e.closeReason) : "",
    ]),
    "No history.",
  );
}

function alertActions(ctx: Ctx, a: Alert, reload: () => void): HTMLElement | null {
  if (!ctx.can("decideAlert")) return null;
  const reviewable = a.status === AlertStatus.OPEN || a.status === AlertStatus.UNDER_REVIEW;
  const closable = reviewable || a.status === AlertStatus.ESCALATED;
  if (!closable) return null;
  const parts: Node[] = [];
  if (reviewable && !isSelf(a.assignedTo, ctx.staff().sub)) {
    const assign = h("button", { type: "button" }, "Assign to me");
    assign.addEventListener("click", () =>
      void run(ctx, assign, async () => {
        await ctx.api.assignAlert({ alertId: a.alertId });
        ctx.notice("Alert assigned to you.");
        reload();
      }),
    );
    parts.push(assign);
  }
  if (reviewable) {
    const escalate = h("button", { type: "button", class: "danger" }, "Escalate to STR drafting");
    escalate.addEventListener("click", () =>
      void run(ctx, escalate, async () => {
        await ctx.api.escalateAlert({ alertId: a.alertId });
        ctx.notice("Alert escalated. Draft the suspicious transaction report below.");
        reload();
      }),
    );
    parts.push(escalate);
  }
  const reason = enumSelect("aml-close-reason", "Close reason", CloseReason, [
    CloseReason.FALSE_POSITIVE,
    CloseReason.EXPLAINED_BY_PROFILE,
    CloseReason.DUPLICATE,
    CloseReason.LOW_RISK,
  ]);
  const close = h("button", { type: "button" }, "Close with no action");
  close.addEventListener("click", () => {
    const r = Number(reason.value) as CloseReason;
    if (!r) {
      reason.setAttribute("aria-invalid", "true");
      reason.focus();
      return;
    }
    void run(ctx, close, async () => {
      await ctx.api.closeAlert({ alertId: a.alertId, reason: r });
      ctx.notice("Alert closed with no action.");
      reload();
    });
  });
  parts.push(reason, close);
  return h("div", { class: "actions", id: "aml-alert-actions" }, ...parts);
}

/** The agent's draft: model output, shown strictly as text and labelled as a draft. */
export function draftView(d: AgentDraft | null): HTMLElement {
  if (!d) {
    return section(
      "Agent's draft",
      h("p", { class: "empty", id: "aml-agent-draft", data: { state: "none" } }, "No agent draft for this alert. Review the evidence yourself; the triage agent's draft appears here once it has written one."),
    );
  }
  if (!d.drafted) {
    return section(
      "Agent's draft",
      h(
        "p",
        { class: "empty", id: "aml-agent-draft", data: { state: "refused" } },
        `The agent produced no usable draft for this alert (${d.refusalCode || "refused"}). Review the evidence yourself.`,
      ),
    );
  }
  return section(
    "Agent's draft (for a person to review; the agent cannot act)",
    h(
      "div",
      { id: "aml-agent-draft", data: { state: d.stale ? "stale" : "draft" } },
      d.stale ? h("p", { class: "hint", id: "aml-agent-draft-stale" }, "The alert has changed since this draft was written; a newer draft may follow.") : null,
      facts([
        ["Recommendation", d.recommendation],
        ["Risk", d.risk],
        ["Confidence", d.confidence.toFixed(2)],
        ["Model", d.model],
        ["Generated", d.generatedAt ? d.generatedAt.toISOString() : ""],
      ]),
      h("ol", { class: "draft", id: "aml-agent-draft-points" }, ...d.points.map((p) => h("li", {}, p.text, p.evidenceIds.length ? ` (${p.evidenceIds.join(", ")})` : null))),
      d.references.length ? facts(d.references) : null,
    ),
  );
}

/** The alert's STRs (own drafts only, for an analyst) and the drafting form. */
function strPanel(ctx: Ctx, a: Alert, strs: StrCase[], reload: () => void): HTMLElement {
  const rows = strs.map((s) => [
    mono(s.strId),
    s.typology,
    enumLabel(StrState, s.state),
    who(ctx, s.draftedBy),
    ts(s.draftedAt),
    h("button", { type: "button", class: "link", onClick: () => ctx.go("aml-str", s.strId) }, "Open report"),
  ]);
  const live = strs.some((s) => LIVE_STR.has(s.state));
  const canDraft = a.status === AlertStatus.ESCALATED && ctx.can("draftStr") && !live;
  return section(
    "Suspicious transaction report",
    table(["Report", "Typology", "State", "Drafted by", "Drafted", ""], rows, a.status === AlertStatus.ESCALATED ? "No report you can see for this alert." : "Escalate the alert to draft a report."),
    canDraft ? strForm(ctx, a, reload) : null,
  );
}

function strForm(ctx: Ctx, a: Alert, reload: () => void): HTMLElement {
  const typology = h("input", { id: "str-typology", name: "typology", maxlength: 20, autocomplete: "off", placeholder: "STRUCTURING", value: a.rule.toUpperCase().replace(/[^A-Z0-9_]/g, "_").slice(0, 20) });
  const narrative = h("textarea", { id: "str-narrative", name: "narrative", maxlength: NARRATIVE_MAX, autocomplete: "off" });
  const count = h("span", { class: "hint", id: "str-narrative-count" }, `0 / ${NARRATIVE_MAX}`);
  const hint = h("span", { class: "hint", role: "status", id: "str-form-hint" });
  narrative.addEventListener("input", () => {
    count.textContent = `${[...narrative.value].length} / ${NARRATIVE_MAX}`;
  });
  const submit = h("button", { type: "submit" }, "Draft STR");
  return h(
    "form",
    {
      class: "str-form",
      id: "str-form",
      onSubmit: (ev) => {
        ev.preventDefault();
        const t = typology.value.trim();
        if (!TYPOLOGY_RE.test(t)) {
          typology.setAttribute("aria-invalid", "true");
          hint.textContent = "Typology: 1 to 20 of A-Z, 0-9 and _.";
          return;
        }
        typology.removeAttribute("aria-invalid");
        const problem = narrativeProblem(narrative.value);
        if (problem) {
          narrative.setAttribute("aria-invalid", "true");
          hint.textContent = problem;
          return;
        }
        narrative.removeAttribute("aria-invalid");
        hint.textContent = "";
        void run(ctx, submit, async () => {
          await ctx.api.draftStr({ alertId: a.alertId, typology: t, narrative: narrative.value });
          ctx.notice("STR drafted. A compliance officer who did not draft it must approve it.");
          reload();
        });
      },
    },
    h("h3", {}, "Draft a report"),
    h("label", { for: "str-typology" }, "Typology"),
    typology,
    h("label", { for: "str-narrative" }, "Narrative (your own words: what happened and why it is suspicious; ids and amounts, not personal details)"),
    narrative,
    h("div", { class: "fields" }, count, submit, hint),
  );
}

// ---------------------------------------------------------------- STRs

const STR_FILTERS: [string, StrState[]][] = [
  ["awaiting decision", [StrState.DRAFTED]],
  ["approved, to export", [StrState.APPROVED]],
  ["exported", [StrState.EXPORTED]],
  ["rejected or withdrawn", [StrState.REJECTED, StrState.WITHDRAWN]],
  ["all", []],
];

const END_REASONS = [
  StrEndReason.INSUFFICIENT_EVIDENCE,
  StrEndReason.NOT_SUSPICIOUS,
  StrEndReason.NEEDS_REWORK,
  StrEndReason.DUPLICATE,
  StrEndReason.DRAFTED_IN_ERROR,
];

export function strView(ctx: Ctx, openId?: string): HTMLElement {
  if (!ctx.can("readStrs")) return h("div", {}, h("h1", {}, "Suspicious transaction reports"), notForRole("Suspicious transaction reports"));
  const out = h("div", { id: "aml-str-result" });
  const detail = h("div", { id: "aml-str" });
  const filter = h("select", { id: "str-filter", name: "state" }, ...STR_FILTERS.map(([label], i) => h("option", { value: String(i) }, label)));
  const open = (id: string) => void loadStr(ctx, id, detail, () => void load());
  const load = () =>
    run(ctx, null, async () => {
      const res = await ctx.api.listStrs({ states: STR_FILTERS[Number(filter.value)]?.[1] ?? [] });
      replace(
        out,
        table(
          ["Report", "Alert", "Typology", "State", "Drafted by", "Drafted", "Approved by", ""],
          res.strs.map((s) => [
            mono(s.strId),
            h("button", { type: "button", class: "link", onClick: () => ctx.go("aml-alerts", s.alertId) }, s.alertId),
            s.typology,
            enumLabel(StrState, s.state),
            who(ctx, s.draftedBy),
            ts(s.draftedAt),
            who(ctx, s.approvedBy),
            h("button", { type: "button", class: "link", onClick: () => open(s.strId) }, "Open"),
          ]),
          "No reports in this state.",
        ),
      );
    });
  filter.addEventListener("change", () => void load());
  void load();
  if (openId) open(openId);
  const intro = ctx.can("decideStr")
    ? "Open a report to read it before deciding. You cannot decide a report you drafted."
    : "These are the reports you drafted. A compliance officer decides them.";
  return h(
    "div",
    {},
    h("h1", {}, "Suspicious transaction reports"),
    h("p", { class: "hint" }, intro, " Never tell the customer (tipping-off)."),
    h("div", { class: "fields" }, h("label", { for: "str-filter" }, "State "), filter),
    out,
    detail,
  );
}

async function loadStr(ctx: Ctx, id: string, into: HTMLElement, refreshQueue: () => void): Promise<void> {
  await run(ctx, null, async () => {
    const res = await ctx.api.getStr({ strId: id });
    const s = res.str;
    if (!s) return;
    const reload = () => {
      refreshQueue();
      void loadStr(ctx, id, into, refreshQueue);
    };
    replace(
      into,
      section(
        `Report ${s.strId}`,
        facts([
          ["Alert", mono(s.alertId)],
          ["Typology", s.typology],
          ["State", enumLabel(StrState, s.state)],
          ["Alert's reason when drafted", s.alertReason],
          ["Drafted by", who(ctx, s.draftedBy)],
          ["Drafted", ts(s.draftedAt)],
          ["Approved by", who(ctx, s.approvedBy)],
          ["Approved", ts(s.approvedAt)],
          ["Rejected or withdrawn by", who(ctx, s.decidedBy)],
          ["Reason", s.endReason ? enumLabel(StrEndReason, s.endReason) : ""],
          ["First exported", ts(s.exportedAt)],
        ]),
        h("h3", {}, "Narrative"),
        h("pre", { class: "narrative", id: "str-narrative-text" }, s.narrative),
        h("h3", {}, "Evidence (as drafted)"),
        table(["Movement"], s.evidenceEventIds.map((e) => [mono(e)]), "No evidence."),
        strActions(ctx, s, reload),
      ),
      section("Exports", exportsTable(ctx, res.exports)),
    );
  });
}

function exportsTable(ctx: Ctx, exports: StrExport[]): HTMLElement {
  return table(
    ["When", "By", "Bytes", "SHA-256"],
    exports.map((e) => [ts(e.exportedAt), who(ctx, e.exportedBy), String(e.xmlBytes), mono(e.xmlSha256)]),
    "Not exported.",
  );
}

/** reasoned is a select of end reasons and a button that needs one. */
function reasoned(ctx: Ctx, id: string, label: string, cls: string, act: (reason: StrEndReason) => Promise<void>): HTMLElement {
  const reason = enumSelect(id, "Reason", StrEndReason, END_REASONS);
  const button = h("button", { type: "button", class: cls }, label);
  button.addEventListener("click", () => {
    const r = Number(reason.value) as StrEndReason;
    if (!r) {
      reason.setAttribute("aria-invalid", "true");
      reason.focus();
      return;
    }
    void run(ctx, button, () => act(r));
  });
  return h("span", { class: "actions" }, reason, button);
}

function strActions(ctx: Ctx, s: StrCase, reload: () => void): HTMLElement | null {
  const mine = isSelf(s.draftedBy, ctx.staff().sub);
  const parts: (Node | string)[] = [];
  if (s.state === StrState.DRAFTED) {
    if (mine) {
      parts.push(h("span", { class: "self-note" }, "You drafted this report; another compliance officer must decide it."));
      if (ctx.can("withdrawStr")) {
        parts.push(
          reasoned(ctx, "str-withdraw-reason", "Withdraw draft", "", async (reason) => {
            await ctx.api.withdrawStr({ strId: s.strId, reason });
            ctx.notice("Draft withdrawn.");
            reload();
          }),
        );
      }
    } else if (ctx.can("decideStr")) {
      const approve = h("button", { type: "button", class: "approve" }, "Approve report");
      approve.addEventListener("click", () =>
        void run(ctx, approve, async () => {
          await ctx.api.approveStr({ strId: s.strId });
          ctx.notice("Report approved. Export it to file it.");
          reload();
        }),
      );
      parts.push(
        approve,
        reasoned(ctx, "str-reject-reason", "Reject report", "danger", async (reason) => {
          await ctx.api.rejectStr({ strId: s.strId, reason });
          ctx.notice("Report rejected.");
          reload();
        }),
      );
    }
  }
  if ((s.state === StrState.APPROVED || s.state === StrState.EXPORTED) && ctx.can("exportStr")) {
    const exp = h("button", { type: "button", class: "approve", id: "str-export" }, s.state === StrState.APPROVED ? "Export goAML XML" : "Export again (same file)");
    exp.addEventListener("click", () =>
      void run(ctx, exp, async () => {
        const res = await ctx.api.exportStr({ strId: s.strId });
        // The file must be the one the AML service recorded.
        const hash = await sha256Hex(res.xml);
        if (hash !== res.xmlSha256.toLowerCase()) throw new ConnectError("the file does not match the hash the AML service recorded; not saved", Code.DataLoss);
        saveFile(strFileName(s.strId), res.xml, "application/xml");
        ctx.notice(`Exported ${strFileName(s.strId)} (SHA-256 ${hash}). The file has references, not names: resolve parties before filing.`);
        reload();
      }),
    );
    parts.push(exp);
  }
  if (s.state === StrState.APPROVED && ctx.can("decideStr")) {
    parts.push(
      reasoned(ctx, "str-withdraw-reason", "Withdraw approved report", "danger", async (reason) => {
        await ctx.api.withdrawStr({ strId: s.strId, reason });
        ctx.notice("Report withdrawn.");
        reload();
      }),
    );
  }
  return parts.length ? h("div", { class: "actions", id: "str-actions" }, ...parts) : null;
}
