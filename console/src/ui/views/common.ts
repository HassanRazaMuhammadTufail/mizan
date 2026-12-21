import { h } from "../dom.ts";
import type { Ctx } from "../context.ts";

/**
 * run disables the control while a call is in flight and reports failures.
 * A call the person started (with a control) clears earlier messages; a
 * reload after an action (no control) keeps the action's message.
 */
export async function run(ctx: Ctx, control: HTMLButtonElement | null, fn: () => Promise<void>): Promise<void> {
  if (control) {
    ctx.clearMessages();
    control.disabled = true;
  }
  try {
    await fn();
  } catch (e) {
    ctx.fail(e);
  } finally {
    if (control) control.disabled = false;
  }
}

/** A one-field lookup form; the value never leaves memory except in the request body. */
export function lookupForm(label: string, name: string, pattern: RegExp, onLookup: (value: string, button: HTMLButtonElement) => void, initial = ""): HTMLFormElement {
  const input = h("input", { id: `lookup-${name}`, name, autocomplete: "off", maxlength: 64, value: initial, required: true });
  const button = h("button", { type: "submit" }, "Look up");
  const hint = h("span", { class: "hint", role: "status" });
  return h(
    "form",
    {
      class: "lookup",
      onSubmit: (ev) => {
        ev.preventDefault();
        const v = input.value.trim();
        if (!pattern.test(v)) {
          hint.textContent = "Not a valid id.";
          return;
        }
        hint.textContent = "";
        onLookup(v, button);
      },
    },
    h("label", { for: `lookup-${name}` }, label),
    input,
    button,
    hint,
  );
}

export function section(title: string, ...body: (Node | string | null)[]): HTMLElement {
  return h("section", { class: "panel" }, h("h2", {}, title), ...body);
}

/** Shown where the person's role does not include a screen (the server would refuse anyway). */
export function notForRole(what: string): HTMLElement {
  return h("p", { class: "role-note", role: "note" }, `${what} is not available for your role.`);
}
