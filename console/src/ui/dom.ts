// The only way the console builds DOM. Text always goes in through text
// nodes, never as markup: there is no innerHTML, outerHTML,
// insertAdjacentHTML or document.write anywhere in src/ (a unit test checks),
// and the CSP's Trusted Types rule (`require-trusted-types-for 'script';
// trusted-types 'none'`) makes the browser refuse them anyway. Attributes are
// limited to a fixed list: no event-handler, href, src or style attributes.

type Child = Node | string | number | null | undefined | false;

export interface Props {
  class?: string;
  id?: string;
  type?: string;
  name?: string;
  value?: string;
  placeholder?: string;
  for?: string;
  role?: string;
  pattern?: string;
  autocomplete?: string;
  maxlength?: number;
  disabled?: boolean;
  required?: boolean;
  selected?: boolean;
  title?: string;
  data?: Record<string, string>;
  aria?: Record<string, string>;
  onClick?: (ev: MouseEvent) => void;
  onSubmit?: (ev: SubmitEvent) => void;
  onChange?: (ev: Event) => void;
}

const ATTRS = ["class", "id", "type", "name", "placeholder", "for", "role", "pattern", "autocomplete", "title"] as const;

export function h<K extends keyof HTMLElementTagNameMap>(tag: K, props: Props = {}, ...children: Child[]): HTMLElementTagNameMap[K] {
  const el = document.createElement(tag);
  for (const a of ATTRS) {
    const v = props[a];
    if (v !== undefined) el.setAttribute(a, v);
  }
  if (props.maxlength !== undefined) el.setAttribute("maxlength", String(props.maxlength));
  if (props.value !== undefined) (el as HTMLInputElement).value = props.value;
  if (props.disabled) el.setAttribute("disabled", "");
  if (props.required) el.setAttribute("required", "");
  if (props.selected) (el as HTMLOptionElement).selected = true;
  for (const [k, v] of Object.entries(props.data ?? {})) if (/^[a-z-]+$/.test(k)) el.setAttribute(`data-${k}`, v);
  for (const [k, v] of Object.entries(props.aria ?? {})) if (/^[a-z]+$/.test(k)) el.setAttribute(`aria-${k}`, v);
  if (props.onClick) el.addEventListener("click", props.onClick as EventListener);
  if (props.onSubmit) el.addEventListener("submit", props.onSubmit as EventListener);
  if (props.onChange) el.addEventListener("change", props.onChange);
  append(el, ...children);
  return el;
}

export function append(el: Node, ...children: Child[]): void {
  for (const c of children) {
    if (c === null || c === undefined || c === false) continue;
    el.appendChild(typeof c === "string" || typeof c === "number" ? document.createTextNode(String(c)) : c);
  }
}

export function clear(el: Node): void {
  while (el.firstChild) el.removeChild(el.firstChild);
}

export function replace(el: Node, ...children: Child[]): void {
  clear(el);
  append(el, ...children);
}

/** A two-column list of label/value pairs. */
export function facts(pairs: [string, Child][]): HTMLDListElement {
  const dl = h("dl", { class: "facts" });
  for (const [k, v] of pairs) append(dl, h("dt", {}, k), h("dd", {}, v === "" ? "—" : v));
  return dl;
}

export function table(headers: string[], rows: Child[][], emptyText: string): HTMLElement {
  if (rows.length === 0) return h("p", { class: "empty" }, emptyText);
  return h(
    "table",
    {},
    h("thead", {}, h("tr", {}, ...headers.map((x) => h("th", { }, x)))),
    h("tbody", {}, ...rows.map((r) => h("tr", {}, ...r.map((c) => h("td", {}, c))))),
  );
}
