// Customer lookup: masked profile, KYC, accounts, limits, and the maker's
// change request form.

import { create } from "@bufbuild/protobuf";
import {
  ChangeKind,
  CustomerStatus,
  KycState,
  LimitKind,
  ScreeningStatus,
  type Customer,
} from "../../gen/mizan/customers/v1/customers_pb.ts";
import { RequestCustomerChangeRequestSchema } from "../../gen/mizan/staff/v1/staff_pb.ts";
import { makerKindsFor } from "../../roles.ts";
import { facts, h, replace, table } from "../dom.ts";
import { enumLabel, money, parseMoney, REASON_RE, UUID_RE } from "../format.ts";
import type { Ctx } from "../context.ts";
import { changesTable } from "./changes.ts";
import { lookupForm, run, section } from "./common.ts";

export function customersView(ctx: Ctx, initialId?: string): HTMLElement {
  const out = h("div", { id: "customer-result" });
  const load = (id: string, button: HTMLButtonElement | null) =>
    run(ctx, button, async () => {
      replace(out, h("p", { class: "loading" }, "Loading…"));
      const [c, kyc, limits] = await Promise.all([
        ctx.api.getCustomer({ customerId: id }),
        ctx.api.getKycStatus({ customerId: id }),
        ctx.api.getCustomerLimits({ customerId: id }),
      ]);
      if (!c.customer) throw new Error("empty response");
      const parts: (Node | null)[] = [
        profile(c.customer),
        section(
          "Accounts",
          table(
            ["Ledger account", "IBAN (masked)", "Currency", "Product", ""],
            kyc.accounts.map((a) => [
              a.ledgerAccountId,
              a.ibanMasked,
              a.currency,
              a.productCode,
              h("button", { type: "button", class: "link", onClick: () => ctx.go("ledger", a.ledgerAccountId) }, "Entries"),
            ]),
            "No accounts.",
          ),
          facts([
            ["KYC state", enumLabel(KycState, kyc.state)],
            ["Customer status", enumLabel(CustomerStatus, kyc.customerStatus)],
          ]),
        ),
        section(
          `Limits (tier ${limits.tier})`,
          table(
            ["Limit", "Amount", "Overridden", "Tier amount"],
            limits.limits.map((l) => [
              enumLabel(LimitKind, l.kind),
              money(l.amountMinor, l.currency),
              l.overridden ? "yes" : "no",
              money(l.tierAmountMinor, l.currency),
            ]),
            "No limits.",
          ),
        ),
        h("p", {}, h("button", { type: "button", class: "link", onClick: () => ctx.go("payments", id) }, "Payments for this customer")),
      ];
      if (ctx.can("listCustomerChanges")) {
        const list = await ctx.api.listCustomerChanges({ customerId: id, pageSize: 50 });
        parts.push(section("Change requests", changesTable(ctx, list.changes, () => void load(id, null))));
      }
      const kinds = makerKindsFor(ctx.staff().roles);
      if (kinds.length > 0) parts.push(changeForm(ctx, id, kinds, () => void load(id, null)));
      replace(out, ...parts);
    });
  if (initialId) void load(initialId, null);
  return h("div", {}, h("h1", {}, "Customer lookup"), lookupForm("Customer id", "customer", UUID_RE, (v, b) => void load(v, b), initialId ?? ""), out);
}

function profile(c: Customer): HTMLElement {
  return section(
    "Customer (masked)",
    facts([
      ["Id", c.id],
      ["Name", c.fullNameMasked],
      ["Mobile", c.mobileMasked],
      ["Email", c.emailMasked],
      ["Nationality", c.nationality],
      ["Status", enumLabel(CustomerStatus, c.status)],
      ["Tier", c.tier],
      ["KYC", enumLabel(KycState, c.kycState)],
      ["Screening", enumLabel(ScreeningStatus, c.screeningStatus)],
      ["Enhanced due diligence", c.enhancedDueDiligence ? "yes" : "no"],
    ]),
  );
}

const KIND_LABEL: Record<number, string> = {
  [ChangeKind.LIMIT_OVERRIDE]: "Limit override",
  [ChangeKind.TIER_CHANGE]: "Tier change",
  [ChangeKind.CONTACT_CHANGE]: "Contact change",
  [ChangeKind.FREEZE_LIFT]: "Lift sanctions freeze",
  [ChangeKind.EDD_CLEAR]: "Clear enhanced due diligence",
};

/** The maker's form. Only the kinds the person's role may request are offered. */
function changeForm(ctx: Ctx, customerId: string, kinds: ChangeKind[], done: () => void): HTMLElement {
  const kind = h("select", { id: "change-kind", name: "kind" }, ...kinds.map((k) => h("option", { value: String(k) }, KIND_LABEL[k] ?? String(k))));
  const fields = h("div", { class: "fields" });
  const reason = h("input", { id: "change-reason", name: "reason", maxlength: 64, autocomplete: "off", placeholder: "e.g. customer_request", required: true });
  const msg = h("span", { class: "hint", role: "status" });
  const submit = h("button", { type: "submit" }, "Request change");

  const inputs: Record<string, HTMLInputElement | HTMLSelectElement> = {};
  const field = (id: string, label: string, el: HTMLInputElement | HTMLSelectElement) => {
    inputs[id] = el;
    el.id = `change-${id}`;
    return h("label", { for: `change-${id}` }, label, el);
  };
  const render = () => {
    const k = Number(kind.value) as ChangeKind;
    for (const key of Object.keys(inputs)) delete inputs[key];
    switch (k) {
      case ChangeKind.LIMIT_OVERRIDE:
        replace(
          fields,
          field("limit-kind", "Limit", h("select", {}, ...[LimitKind.SINGLE_PAYMENT, LimitKind.DAILY_OUTFLOW, LimitKind.MONTHLY_OUTFLOW, LimitKind.MAX_BALANCE].map((l) => h("option", { value: String(l) }, enumLabel(LimitKind, l))))),
          field("currency", "Currency", h("input", { value: "AED", maxlength: 3, autocomplete: "off" })),
          field("amount", "Amount", h("input", { maxlength: 20, autocomplete: "off", placeholder: "10,000.00" })),
        );
        break;
      case ChangeKind.TIER_CHANGE:
        replace(fields, field("tier", "New tier", h("input", { maxlength: 32, autocomplete: "off" })));
        break;
      case ChangeKind.CONTACT_CHANGE:
        replace(
          fields,
          field("mobile", "New mobile (E.164)", h("input", { maxlength: 16, autocomplete: "off", type: "tel" })),
          field("email", "New email", h("input", { maxlength: 254, autocomplete: "off", type: "email" })),
        );
        break;
      default:
        replace(fields, h("p", { class: "hint" }, "No details needed."));
    }
  };
  kind.addEventListener("change", render);
  render();

  const val = (id: string) => (inputs[id]?.value ?? "").trim();
  const form = h(
    "form",
    {
      class: "change-form",
      onSubmit: (ev) => {
        ev.preventDefault();
        msg.textContent = "";
        const k = Number(kind.value) as ChangeKind;
        const reasonCode = reason.value.trim();
        if (!REASON_RE.test(reasonCode)) {
          msg.textContent = "Reason: a code, lower case letters, digits and _.";
          return;
        }
        let change: ReturnType<typeof create<typeof RequestCustomerChangeRequestSchema>>["change"];
        switch (k) {
          case ChangeKind.LIMIT_OVERRIDE: {
            const currency = val("currency").toUpperCase();
            const amount = parseMoney(val("amount"), currency);
            if (!/^[A-Z]{3}$/.test(currency) || amount === null) {
              msg.textContent = "Enter a currency and an amount.";
              return;
            }
            change = { case: "limitOverride", value: { $typeName: "mizan.customers.v1.LimitOverride", kind: Number(val("limit-kind")) as LimitKind, currency, amountMinor: amount, remove: false } };
            break;
          }
          case ChangeKind.TIER_CHANGE:
            change = { case: "tierChange", value: { $typeName: "mizan.customers.v1.TierChange", newTier: val("tier") } };
            break;
          case ChangeKind.CONTACT_CHANGE:
            change = { case: "contactChange", value: { $typeName: "mizan.customers.v1.ContactChange", mobile: val("mobile"), email: val("email") } };
            break;
          case ChangeKind.FREEZE_LIFT:
            change = { case: "freezeLift", value: { $typeName: "mizan.customers.v1.FreezeLift" } };
            break;
          case ChangeKind.EDD_CLEAR:
            change = { case: "eddClear", value: { $typeName: "mizan.customers.v1.EddClear" } };
            break;
          default:
            return;
        }
        const req = create(RequestCustomerChangeRequestSchema, {
          idempotencyKey: crypto.randomUUID(),
          customerId,
          change,
          reasonCode,
        });
        void run(ctx, submit, async () => {
          const res = await ctx.api.requestCustomerChange(req);
          ctx.notice(`Change requested (${res.change?.id ?? ""}). A supervisor must approve it.`);
          done();
        });
      },
    },
    h("label", { for: "change-kind" }, "Change"),
    kind,
    fields,
    h("label", { for: "change-reason" }, "Reason code", reason),
    submit,
    msg,
  );
  return section("Request a change (maker)", h("p", { class: "hint" }, "Nothing changes until a different person approves the request."), form);
}
