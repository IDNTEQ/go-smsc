// CDRs for billing: one record per submit (accepted, refused or failed) and per delivery
// receipt, with the account, route, next-hop pool and cost. The filter is kept in the address.
// Viewers and the billing role read them; admins set how long they are kept and what is charged.
import { k, h, section, accountLink, poolLink } from "../lib.js";

const FILTERS = ["from", "until", "account", "event", "outcome"];
const OUTCOME = { accepted: "ok", delivered: "ok", rejected: "crit", failed: "crit" };

const money = (v) => (v ? Number(v).toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 6 }) : k.dim("0"));

/** The API query: until is a day that is included, the API's to is not. */
function apiQuery(q) {
  const p = new URLSearchParams();
  if (q.get("from")) p.set("from", q.get("from"));
  if (q.get("until")) {
    const d = new Date(`${q.get("until")}T00:00:00Z`);
    if (!isNaN(d.getTime())) p.set("to", new Date(d.getTime() + 86400000).toISOString().slice(0, 10));
  }
  for (const n of ["account", "event", "outcome"]) if (q.get(n)) p.set(n, q.get(n));
  return p;
}

function settingsPanel(ctx) {
  const slot = h("div");
  const reload = () => run();
  const run = section(ctx, slot, (s) => k.get("api/settings", s), (s) => [
    k.kv([
      ["Kept for", s.cdr_retention_days ? `${k.num(s.cdr_retention_days)} days` : "not written"],
      ["Cost charged on", s.cdr_charge_on === "delivery" ? "delivery receipt" : "accepted submit"],
    ]),
    ctx.can("admin") ? h("div", { class: "kit-form-actions" }, k.button("Change", () => k.formDialog({
      title: "CDR settings",
      fields: [
        { name: "cdr_retention_days", label: "Keep CDRs for (days)", type: "number", min: 0, max: 3650, required: true, help: "Older ones are deleted every hour. 0: no CDRs are written and the ones there are deleted." },
        { name: "cdr_charge_on", label: "Charge the account's cost per SMS on", type: "select", options: [{ value: "submit", label: "the accepted submit" }, { value: "delivery", label: "the delivery receipt" }] },
      ],
      values: s,
      submit: "Save",
      onSubmit: async (v) => {
        if (v.cdr_retention_days < s.cdr_retention_days && !(await k.confirm({ title: "Keep CDRs for less time", text: `CDRs older than ${v.cdr_retention_days} days are deleted now.`, confirm: "Save", danger: true }))) return null;
        await k.put("api/settings", v);
        k.toast("Settings saved");
        reload();
      },
    }))) : null,
  ]);
  return k.panel({ title: "Settings" }, slot);
}

export default function cdrs(ctx) {
  const q = ctx.query;
  const f = k.form({
    fields: [
      { name: "from", label: "From", type: "date" },
      { name: "until", label: "Until", type: "date", help: "The day itself included" },
      { name: "account", label: "Account", help: "system_id, or rest-api" },
      { name: "event", label: "Record", type: "select", options: [{ value: "", label: "any" }, { value: "submit", label: "submits" }, { value: "delivery", label: "deliveries" }] },
      { name: "outcome", label: "Outcome", type: "select", options: ["", "accepted", "rejected", "failed", "delivered"].map((s) => ({ value: s, label: s || "any" })) },
    ],
    values: Object.fromEntries(FILTERS.map((n) => [n, q.get(n) ?? ""])),
    submit: "Show",
    onSubmit: (v) => {
      const p = new URLSearchParams();
      for (const n of FILTERS) if (v[n]) p.set(n, String(v[n]));
      k.navigate(`cdrs${p.size ? "?" + p : ""}`);
    },
  });
  const api = apiQuery(q);
  // The billing role sees only this page: names without links to pages it cannot open.
  const acct = (a) => (a === "rest-api" ? "REST API" : ctx.can("viewer") ? accountLink(a) : a);
  const pool = (p) => (!p ? k.dim("–") : ctx.can("viewer") ? poolLink(p) : p);
  const sumSlot = h("div");
  const slot = h("div");
  const more = h("div");
  const download = h("a", { class: "kit-btn", href: k.url(`api/cdrs/export${api.size ? "?" + api : ""}`), download: "" }, "Download CSV");

  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · CDRs",
      title: "CDRs",
      lede: "A record for every submit and every delivery receipt, with the account, route, next-hop pool and cost. The filter's days are UTC days. The CSV holds every record that matches, oldest first, with UTC times.",
      actions: download,
    }),
    k.panel({ title: "Filter" }, f),
    k.panel({ title: "Per account" }, sumSlot),
    k.panel({ title: "Records" }, slot, more),
    settingsPanel(ctx),
  );

  section(ctx, sumSlot, (s) => k.get(`api/cdrs/summary?${api}`, s), (r) => k.table({
    label: "Per account",
    rows: r.accounts ?? [],
    sortBy: "account",
    empty: "No records.",
    columns: [
      { key: "account", label: "Account", sort: true, render: (a) => acct(a.account) },
      { key: "accepted", label: "Accepted", align: "right", sort: true, render: (a) => k.num(a.accepted) },
      { key: "rejected", label: "Refused", align: "right", sort: true, render: (a) => k.num(a.rejected) },
      { key: "failed", label: "Failed", align: "right", sort: true, render: (a) => k.num(a.failed) },
      { key: "delivered", label: "Delivered", align: "right", sort: true, render: (a) => k.num(a.delivered) },
      { key: "cost", label: "Cost", align: "right", sort: true, render: (a) => money(a.cost) },
    ],
  }));

  let rows = [];
  const draw = () => k.table({
    label: "CDRs",
    rows,
    empty: "No records.",
    columns: [
      { key: "time", label: "Time", mono: true, render: (c) => k.datetime(c.time) },
      { key: "event", label: "Record" },
      { key: "account", label: "Account", render: (c) => acct(c.account) },
      { key: "dest", label: "To", mono: true },
      { key: "source", label: "From", mono: true, wide: true },
      { key: "route", label: "Route", mono: true, wide: true },
      { key: "pool", label: "Pool", render: (c) => pool(c.pool) },
      { key: "outcome", label: "Outcome", render: (c) => h("span", null, k.chip(OUTCOME[c.outcome] ?? "none", c.outcome), c.status ? k.dim(` ${c.status}`) : "", c.reason ? k.dim(` ${c.reason}`) : "") },
      { key: "cost", label: "Cost", align: "right", render: (c) => money(c.cost) },
      { key: "msg_id", label: "Message", mono: true, wide: true },
    ],
  });
  const page = async (before) => {
    const p = new URLSearchParams(api);
    p.set("limit", "200");
    if (before) p.set("before", before);
    const r = await k.get(`api/cdrs?${p}`, ctx.signal);
    rows = rows.concat(r.records ?? []);
    more.replaceChildren(r.next ? k.button("Older records", async (e) => {
      e.target.disabled = true;
      try { await page(r.next); slot.replaceChildren(draw()); } catch (x) { k.toast(x.message, "crit"); }
    }) : "");
    return rows;
  };
  section(ctx, slot, () => page(""), draw);
}
