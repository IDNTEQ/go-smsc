// Audit log: who changed what, and when, newest first. Sign-ins are listed too.
import { k, h, section } from "../lib.js";

/** Audit actions in words. */
const ACTIONS = {
  "account.create": "account created", "account.update": "account changed", "account.delete": "account deleted",
  "apikey.create": "API key created", "apikey.revoke": "API key revoked",
  "cdr.export": "CDRs downloaded",
  "config.export": "configuration exported", "config.import": "configuration imported",
  "device.create": "device created", "device.revoke": "device revoked",
  "filter.number.add": "numbers blocked", "filter.number.remove": "number unblocked",
  "filter.sender.create": "sender ID rule created", "filter.sender.update": "sender ID rule changed", "filter.sender.delete": "sender ID rule deleted",
  "filter.keyword.create": "keyword rule created", "filter.keyword.update": "keyword rule changed", "filter.keyword.delete": "keyword rule deleted",
  "login": "signed in", "login.failed": "sign-in failed", "logout": "signed out",
  "pool.create": "pool created", "pool.update": "pool changed", "pool.delete": "pool deleted",
  "queue.pause": "queue paused", "queue.resume": "queue resumed", "queue.purge": "queue purged",
  "route.mt.create": "MT route created", "route.mt.update": "MT route changed", "route.mt.delete": "MT route deleted",
  "route.mo.create": "MO route created", "route.mo.update": "MO route changed", "route.mo.delete": "MO route deleted",
  "session.kick": "session kicked",
  "settings.update": "settings changed",
  "user.create": "user created", "user.update": "user changed", "user.delete": "user deleted",
  "user.password": "password changed", "user.password.reset": "password reset",
};

export default function audit(ctx) {
  const slot = h("div");
  const more = h("div");
  const q = ctx.query;
  const f = k.form({
    fields: [
      { name: "user", label: "User" },
      { name: "q", label: "Contains", help: "In the action, the object or the change" },
    ],
    values: { user: q.get("user") ?? "", q: q.get("q") ?? "" },
    submit: "Filter",
    onSubmit: (v) => {
      const p = new URLSearchParams();
      if (v.user) p.set("user", v.user);
      if (v.q) p.set("q", v.q);
      k.navigate(`audit${p.size ? "?" + p : ""}`);
    },
  });
  k.mount(ctx.main,
    k.pageHead({ kicker: "go-smsc · Audit log", title: "Audit log", lede: "Every change to accounts, pools, routes, filters, settings, keys, users and queues, every configuration import and export, every CDR download, every kicked session and every sign-in. Entries cannot be edited." }),
    k.panel({ title: "Filter" }, f),
    k.panel({ title: "Entries" }, slot, more),
  );
  let rows = [];
  const draw = () => k.table({
    label: "Audit log",
    rows,
    empty: "No entries.",
    columns: [
      { key: "ts", label: "Time", render: (e) => k.datetime(e.ts), mono: true },
      { key: "user", label: "User", render: (e) => h("span", null, e.user || "–", " ", k.dim(`${e.role || ""}${e.via && e.via !== "local" ? ` · ${e.via}` : ""}`)) },
      { key: "action", label: "Action", render: (e) => ACTIONS[e.action] ?? e.action },
      { key: "target", label: "Object", mono: true },
      { key: "detail", label: "Change", render: (e) => (e.detail?.length ? h("div", { class: "kit-small smsc-lines" }, ...[].concat(e.detail).map((d) => h("div", {}, d))) : null) },
      { key: "remote", label: "From", mono: true, wide: true },
    ],
  });
  const page = async (before) => {
    const p = new URLSearchParams({ limit: "100" });
    for (const n of ["user", "q"]) if (q.get(n)) p.set(n, q.get(n));
    if (before) p.set("before", before);
    const r = await k.get(`api/audit?${p}`, ctx.signal);
    rows = rows.concat(r.entries ?? []);
    more.replaceChildren(r.next ? k.button("Older entries", async (e) => { e.target.disabled = true; await page(r.next).catch((x) => k.toast(x.message, "crit")); slot.replaceChildren(draw()); }) : "");
    return rows;
  };
  section(ctx, slot, () => page(""), draw);
}
