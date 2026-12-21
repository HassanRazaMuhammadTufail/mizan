// Entry point: configuration, sign-in, and the console shell.

import { AmlNotBuilt } from "./api/aml.ts";
import { newStaffClient, toUiError } from "./api/client.ts";
import { LoginError, Oidc, type TokenSet } from "./auth/oidc.ts";
import { SessionManager, type SignOutReason } from "./auth/session.ts";
import { loadConfig, type ConsoleConfig } from "./config.ts";
import { allowed, type Permission } from "./roles.ts";
import type { Ctx, Route } from "./ui/context.ts";
import { h, replace } from "./ui/dom.ts";
import { amlAlertsView, strView } from "./ui/views/aml.ts";
import { changesView } from "./ui/views/changes.ts";
import { customersView } from "./ui/views/customers.ts";
import { ledgerView, paymentsView } from "./ui/views/money.ts";
import { screeningView } from "./ui/views/screening.ts";

const SIGNED_OUT_KEY = "mizan.console.signed-out";

const NAV: { route: Route; label: string; perm: Permission }[] = [
  { route: "customers", label: "Customers", perm: "readCustomer" },
  { route: "screening", label: "Screening cases", perm: "listScreeningCases" },
  { route: "changes", label: "Approvals queue", perm: "listCustomerChanges" },
  { route: "payments", label: "Payments", perm: "readPayments" },
  { route: "ledger", label: "Ledger", perm: "readLedger" },
  { route: "aml-alerts", label: "AML alerts", perm: "amlAlerts" },
  { route: "aml-str", label: "STR approvals", perm: "strApprovals" },
];

function root(): HTMLElement {
  const el = document.getElementById("app");
  if (!el) throw new Error("no #app");
  return el;
}

function landing(oidc: Oidc | null, message: string, cfg: ConsoleConfig | null): void {
  const button = h("button", { type: "button", id: "sign-in", disabled: oidc === null }, "Sign in with Keycloak");
  button.addEventListener("click", () => {
    if (!oidc) return;
    button.disabled = true;
    void oidc.loginUrl().then((url) => window.location.assign(url));
  });
  replace(
    root(),
    h(
      "main",
      { class: "landing" },
      h("h1", {}, "Mizan operations console"),
      message ? h("p", { id: "landing-message", role: "status" }, message) : null,
      button,
      cfg ? h("p", { class: "hint" }, `Staff sign-in with password and one-time code. Sessions end after ${Math.round(cfg.idleTimeoutSeconds / 60) || 1} minute(s) without activity.`) : null,
    ),
  );
}

/** submitLogout ends the Keycloak session with a form POST (no token in a URL). */
function submitLogout(oidc: Oidc, idToken: string | null): void {
  const { action, fields } = oidc.logoutForm(idToken);
  const form = document.createElement("form");
  form.method = "POST";
  form.action = action;
  for (const [name, value] of Object.entries(fields)) {
    const input = document.createElement("input");
    input.type = "hidden";
    input.name = name;
    input.value = value;
    form.appendChild(input);
  }
  document.body.appendChild(form);
  form.submit();
}

const SIGNED_OUT_TEXT: Record<SignOutReason, string> = {
  logout: "You have signed out.",
  idle: "You were signed out after a period without activity.",
  expired: "Your session has ended. Sign in again.",
};

function startShell(cfg: ConsoleConfig, oidc: Oidc, tokens: TokenSet): void {
  const aml = new AmlNotBuilt();
  let route: Route = "customers";
  let routeId: string | undefined;

  const session = new SessionManager(
    oidc,
    { now: Date.now, setTimeout: (fn, ms) => window.setTimeout(fn, ms), clearTimeout: (t) => window.clearTimeout(t as number) },
    cfg.idleTimeoutSeconds * 1000,
    (reason, idToken) => {
      for (const ev of ACTIVITY) window.removeEventListener(ev, onActivity, true);
      window.removeEventListener("hashchange", onHash);
      if (reason === "expired") {
        landing(oidc, SIGNED_OUT_TEXT.expired, cfg);
        return;
      }
      sessionStorage.setItem(SIGNED_OUT_KEY, reason);
      replace(root(), h("main", { class: "landing" }, h("p", { role: "status" }, "Signing out…")));
      submitLogout(oidc, idToken);
    },
    () => renderUser(),
  );
  const api = newStaffClient(cfg.apiBaseUrl, session);

  const messages = h("div", { id: "messages" });
  const view = h("div", { id: "view" });
  const nav = h("nav", { aria: { label: "Screens" } });
  const user = h("div", { class: "user", id: "acting-user" });

  const ctx: Ctx = {
    api,
    aml,
    staff: () => {
      const s = session.staff;
      if (!s) throw new Error("signed out");
      return s;
    },
    can: (p) => allowed(session.staff?.roles ?? [], p),
    fail: (e) => {
      if (!session.signedIn) return;
      const u = toUiError(e);
      if (u.signIn) {
        session.signOut("expired");
        return;
      }
      const head = u.reason ? `Refused (${u.code}, ${u.reason})` : `Refused (${u.code})`;
      replace(messages, h("div", { class: "error", role: "alert", data: { code: u.code, reason: u.reason ?? "" } }, h("strong", {}, head), " ", u.text, u.detail ? h("span", { class: "detail" }, ` Server: ${u.detail}`) : null));
    },
    notice: (text) => replace(messages, h("div", { class: "notice", role: "status" }, text)),
    clearMessages: () => replace(messages),
    go: (r, id) => {
      routeId = id;
      // pushState does not fire hashchange, so the screen is rendered once,
      // now; Back and Forward still work through the hashchange listener.
      if (window.location.hash !== `#/${r}`) window.history.pushState(null, "", `#/${r}`);
      render(r);
    },
  };

  function renderUser(): void {
    const s = session.staff;
    if (!s) return;
    const signOut = h("button", { type: "button", id: "sign-out" }, "Sign out");
    signOut.addEventListener("click", () => session.signOut("logout"));
    replace(
      user,
      h("span", { class: "who" }, "Acting as ", h("strong", { id: "acting-username" }, s.username)),
      h("span", { class: "roles", id: "acting-roles" }, s.roles.length ? s.roles.join(", ") : "no console role"),
      signOut,
    );
    replace(
      nav,
      ...NAV.filter((n) => ctx.can(n.perm)).map((n) =>
        h(
          "button",
          { type: "button", class: n.route === route ? "nav active" : "nav", data: { route: n.route }, aria: n.route === route ? { current: "page" } : {}, onClick: () => ctx.go(n.route) },
          n.label,
        ),
      ),
    );
  }

  function render(r: Route): void {
    route = r;
    const id = routeId;
    routeId = undefined;
    ctx.clearMessages();
    renderUser();
    let v: HTMLElement;
    switch (r) {
      case "screening":
        v = screeningView(ctx);
        break;
      case "changes":
        v = changesView(ctx);
        break;
      case "payments":
        v = paymentsView(ctx, id);
        break;
      case "ledger":
        v = ledgerView(ctx, id);
        break;
      case "aml-alerts":
        v = amlAlertsView(ctx);
        break;
      case "aml-str":
        v = strView(ctx);
        break;
      default:
        v = customersView(ctx, id);
    }
    replace(view, v);
  }

  const ROUTES = new Set<Route>(NAV.map((n) => n.route));
  function onHash(): void {
    const r = window.location.hash.replace(/^#\//, "") as Route;
    render(ROUTES.has(r) ? r : "customers");
  }
  const ACTIVITY = ["keydown", "pointerdown", "wheel", "touchstart"] as const;
  function onActivity(): void {
    session.activity();
  }

  session.start(tokens);
  for (const ev of ACTIVITY) window.addEventListener(ev, onActivity, { capture: true, passive: true });
  window.addEventListener("hashchange", onHash);
  replace(
    root(),
    h("header", { class: "top" }, h("span", { class: "brand" }, "Mizan console"), nav, user),
    h("main", {}, messages, view),
  );
  onHash();
}

async function boot(): Promise<void> {
  let cfg: ConsoleConfig;
  try {
    cfg = await loadConfig();
  } catch {
    landing(null, "The console's configuration could not be loaded.", null);
    return;
  }
  const oidc = new Oidc(cfg.issuer, cfg.clientId, {
    fetch: (i, init) => window.fetch(i, init),
    storage: window.sessionStorage,
    now: Date.now,
    redirectUri: `${window.location.origin}/`,
  });
  const params = new URLSearchParams(window.location.search);
  // Never leave the authorization code (or anything else) in the address bar
  // or history.
  if (window.location.search) window.history.replaceState(null, "", "/");

  if (Oidc.isCallback(params)) {
    try {
      const tokens = await oidc.completeLogin(params);
      sessionStorage.removeItem(SIGNED_OUT_KEY);
      startShell(cfg, oidc, tokens);
    } catch (e) {
      landing(oidc, e instanceof LoginError ? `Sign-in failed: ${e.message}.` : "Sign-in failed.", cfg);
    }
    return;
  }
  const reason = sessionStorage.getItem(SIGNED_OUT_KEY) as SignOutReason | null;
  sessionStorage.removeItem(SIGNED_OUT_KEY);
  landing(oidc, reason && reason in SIGNED_OUT_TEXT ? SIGNED_OUT_TEXT[reason] : "", cfg);
}

void boot();
