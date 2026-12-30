// The go-smsc admin UI: sign-in, then the shell of the admin kit with the pages below.
// Plain ES modules, no build step; the kit is vendored in ../kit (see its VERSION).
import * as k from "../kit/kit.js";
import dashboard from "./pages/dashboard.js";
import accounts from "./pages/accounts.js";
import sessions from "./pages/sessions.js";
import pools from "./pages/pools.js";
import routes from "./pages/routes.js";
import queues from "./pages/queues.js";
import messages from "./pages/messages.js";
import audit from "./pages/audit.js";
import keys from "./pages/keys.js";
import devices from "./pages/devices.js";
import users from "./pages/users.js";
import filters from "./pages/filters.js";
import config from "./pages/config.js";
import cdrs from "./pages/cdrs.js";
import password from "./pages/password.js";
import fiveg from "./pages/fiveg.js";

const nav = [
  { path: "", label: "Dashboard" },
  { path: "accounts", label: "ESME accounts" },
  { path: "sessions", label: "Sessions" },
  { path: "pools", label: "Next-hop pools" },
  { path: "routes", label: "Routes" },
  { path: "queues", label: "Queues" },
  { path: "messages", label: "Messages" },
  { path: "cdrs", label: "CDRs" },
  { path: "filters", label: "Filters" },
  { path: "audit", label: "Audit log" },
  { path: "keys", label: "API keys", role: "admin" },
  { path: "devices", label: "Devices" },
  { path: "5g", label: "5G core" },
  { path: "users", label: "Users", role: "admin" },
  { path: "config", label: "Configuration", role: "admin" },
];
const pages = { "": dashboard, accounts, sessions, pools, routes, queues, messages, cdrs, filters, audit, keys, devices, "5g": fiveg, users, config, password };
// The billing role (go-smsc's own, given by the console or to a local user) sees the CDRs only.
const billingNav = [{ path: "cdrs", label: "CDRs" }];
const billingPages = { "": cdrs, cdrs, password };
// Users signed in here have a password of their own; those the console signs in do not.
const ownPassword = { path: "password", label: "Your password" };

const modeOf = (me) => (me.mode ? me.mode.toUpperCase() : undefined);

function signIn(mode) {
  k.signIn({
    product: "go-smsc",
    mode,
    onSubmit: async (username, password) => {
      await k.api("api/login", { method: "POST", body: { username, password }, quiet: true });
      location.reload();
    },
  });
}

function passwordPage(me) {
  const f = k.form({
    fields: [
      { name: "old_password", label: "Current password", type: "password", required: true, autocomplete: "current-password", full: true },
      { name: "new_password", label: "New password", type: "password", required: true, autocomplete: "new-password", full: true, help: "At least 10 characters" },
      { name: "again", label: "New password again", type: "password", required: true, autocomplete: "new-password", full: true },
    ],
    submit: "Change password",
    onSubmit: async (v) => {
      if (v.new_password !== v.again) throw new Error("The two new passwords differ.");
      await k.api(`api/users/${encodeURIComponent(me.user)}/password`, { method: "PUT", body: { old_password: v.old_password, new_password: v.new_password }, quiet: true });
      location.reload();
    },
  });
  k.gate("go-smsc", "Choose a new password", k.h("p", { class: "kit-dim" }, `${me.user} must change the password before going on.`), f,
    k.button("Sign out", async () => { await k.post("api/logout").catch(() => undefined); location.reload(); }, { tone: "ghost" }));
}

async function boot() {
  let me;
  try {
    me = await k.api("api/me", { quiet: true });
  } catch (e) {
    if (e.status === 401) return signIn();
    return k.gate("go-smsc", "Not reachable", k.alertBox(e));
  }
  if (me.must_change) return passwordPage(me);
  // A session that ended (signed out elsewhere, password changed, user removed): start again.
  k.onAuthError((e) => { if (e.status === 401 || /password change/.test(e.message)) location.reload(); });
  k.startShell({
    product: "go-smsc",
    instance: me.instance,
    version: me.version,
    mode: modeOf(me),
    user: { name: me.user, role: me.role },
    onSignOut: me.via === "local" ? async () => { await k.post("api/logout").catch(() => undefined); location.reload(); } : undefined,
    nav: [...(me.role === "billing" ? billingNav : nav.filter((n) => n.path !== "5g" || me.fiveg)), ...(me.via === "local" ? [ownPassword] : [])],
    pages: me.role === "billing" ? billingPages : pages,
  });
}

boot();
