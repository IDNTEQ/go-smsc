// ESME accounts: the northbound SMPP clients (system_id, password, limits, source address
// policy). accounts/<system_id> shows one account with its sessions, queue and messages.
import { k, h, seg, section, act, or, accountLink } from "../lib.js";
import { kickSession, queueActions } from "./queues.js";

const NUM = ["max_tps", "max_binds", "cost_per_sms", "default_source_ton", "default_source_npi", "force_source_ton", "force_source_npi"];

function sections(edit) {
  return [
    {
      title: "Account",
      fields: [
        { name: "system_id", label: "System ID", required: true, readonly: edit, autocomplete: "off" },
        { name: "password", label: "Password", type: "password", required: !edit, autocomplete: "new-password", help: edit ? "Leave empty to keep the current one" : "At most 9 characters for SMPP 3.4 clients" },
        { name: "description", label: "Description", full: true },
        { name: "enabled", label: "Enabled (may bind)", type: "checkbox" },
      ],
    },
    {
      title: "Limits",
      fields: [
        { name: "max_tps", label: "Messages per second", type: "number", min: 0, help: "Over all its sessions. 0 or empty: no limit" },
        { name: "max_binds", label: "Sessions at once", type: "number", min: 0, help: "Binds past this are refused. 0 or empty: no limit" },
        { name: "allowed_bind_modes", label: "Bind modes", type: "list", help: "transceiver, transmitter, receiver; empty: all" },
        { name: "allowed_ips", label: "Allowed addresses", type: "list", help: "IP or CIDR, one per line; empty: any" },
        { name: "allowed_prefixes", label: "Allowed destination prefixes", type: "list", help: "Empty: any destination" },
        { name: "cost_per_sms", label: "Cost per message", type: "number", min: 0, step: 0.0001 },
      ],
    },
    {
      title: "Source address",
      fields: [
        { name: "source_addr_mode", label: "Policy", type: "select", options: [
          { value: "passthrough", label: "Pass through what the client sends" },
          { value: "default", label: "Default when the client sends none" },
          { value: "override", label: "Always replace" },
          { value: "whitelist", label: "Only the allowed addresses" },
        ] },
        { name: "default_source_addr", label: "Default address" },
        { name: "default_source_ton", label: "Default TON", type: "number", min: 0, max: 6 },
        { name: "default_source_npi", label: "Default NPI", type: "number", min: 0, max: 18 },
        { name: "force_source_addr", label: "Replacement address" },
        { name: "force_source_ton", label: "Replacement TON", type: "number", min: 0, max: 6 },
        { name: "force_source_npi", label: "Replacement NPI", type: "number", min: 0, max: 18 },
        { name: "allowed_source_addrs", label: "Allowed addresses", type: "list" },
      ],
    },
    {
      title: "Delivery",
      fields: [
        { name: "request_alert", label: "Alert when an absent handset is back", type: "select", options: [
          { value: "", label: "As the pool says" }, { value: "true", label: "Yes" }, { value: "false", label: "No" },
        ], help: "Only for pools that answer after the delivery" },
      ],
    },
  ];
}

function body(v) {
  const out = { ...v };
  for (const n of NUM) out[n] = v[n] ?? 0;
  out.request_alert = v.request_alert === "" ? null : v.request_alert === "true";
  if (!out.password) delete out.password;
  return out;
}

function formValues(a) {
  return { source_addr_mode: "passthrough", enabled: true, ...a, request_alert: a?.request_alert == null ? "" : String(a.request_alert) };
}

export function editAccount(acc, done) {
  const edit = Boolean(acc);
  return k.formDialog({
    title: edit ? `Edit ${acc.system_id}` : "New ESME account",
    sections: sections(edit),
    values: formValues(acc),
    submit: edit ? "Save" : "Create account",
    wide: true,
    onSubmit: async (v) => {
      const b = body(v);
      const r = edit ? await k.put(`api/connconfigs/${seg(acc.system_id)}`, b) : await k.post("api/connconfigs", b);
      k.toast(edit ? `${acc.system_id} saved` : `${b.system_id} created`);
      done?.(r);
      return r;
    },
  });
}

async function deleteAccount(id, done) {
  const ok = await k.confirm({ title: `Delete ${id}`, text: "The client can no longer bind. Its queued messages stay until they expire or are purged.", confirm: "Delete account", danger: true });
  if (ok) await act(() => k.del(`api/connconfigs/${seg(id)}`), `${id} deleted`, done);
}

function list(ctx) {
  const slot = h("div");
  const reload = () => run();
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · ESME accounts",
      title: "ESME accounts",
      lede: "The applications that bind to go-smsc over SMPP: their password, limits and source address policy.",
      actions: ctx.can("admin") ? k.button("New account", () => editAccount(null, reload), { tone: "primary" }) : null,
    }),
    k.panel({ title: "Accounts" }, slot),
  );
  const run = section(ctx, slot, async (signal) => {
    const [accs, conns, q] = await Promise.all([k.get("api/connconfigs", signal), k.get("api/connections", signal), k.get("api/queues", signal).catch(() => ({ accounts: [] }))]);
    const bound = new Map();
    for (const c of conns ?? []) bound.set(c.system_id, (bound.get(c.system_id) ?? 0) + 1);
    const queued = new Map((q.accounts ?? []).map((a) => [a.account, a]));
    return (accs ?? []).map((a) => ({ ...a, sessions: bound.get(a.system_id) ?? 0, queue: queued.get(a.system_id) }));
  }, (rows) => k.table({
    label: "ESME accounts",
    rows,
    sortBy: "system_id",
    href: (a) => k.href(`accounts/${seg(a.system_id)}`),
    empty: "No accounts yet. A client needs an account to bind.",
    columns: [
      { key: "system_id", label: "System ID", sort: true },
      { key: "description", label: "Description", wide: true },
      { key: "state", label: "State", render: (a) => (!a.enabled ? k.chip("disabled") : a.sessions ? k.chip("bound", a.sessions > 1 ? `bound · ${a.sessions}` : "bound") : k.chip("not bound")), sort: (a) => (a.enabled ? a.sessions : -1) },
      { key: "max_tps", label: "Per second", align: "right", render: (a) => (a.max_tps ? k.num(a.max_tps) : k.dim("no limit")), sort: true },
      { key: "queued", label: "Queued", align: "right", render: (a) => {
        const q = a.queue;
        if (!q) return "0";
        const n = q.ready + q.retry + q.coverage;
        return q.paused ? h("span", null, k.num(n), " ", k.chip("paused")) : k.num(n);
      }, sort: (a) => (a.queue ? a.queue.ready + a.queue.retry + a.queue.coverage : 0) },
      { key: "source_addr_mode", label: "Source", wide: true },
    ],
    actions: ctx.can("admin") ? (a) => [k.button("Edit", () => editAccount(a, reload), { small: true }), k.button("Delete", () => deleteAccount(a.system_id, reload), { small: true, tone: "danger" })] : undefined,
  }), 10000);
}

async function detail(ctx, id) {
  ctx.title(id);
  const head = h("div", { class: "smsc-stack" });
  const sess = h("div");
  const queue = h("div");
  const msgs = h("div");
  k.mount(ctx.main, head,
    h("div", { class: "kit-split" },
      k.panel({ title: "Sessions" }, sess),
      k.panel({ title: "Queue" }, queue)),
    k.panel({ title: "Recent messages", actions: h("a", { href: k.href(`messages?conn_id=${seg(id)}`) }, "All messages of this account ›") }, msgs),
  );
  let acc;
  const reload = () => { load(); loadLive(); };
  const load = section(ctx, head, (s) => k.get(`api/connconfigs/${seg(id)}`, s), (a) => {
    acc = a;
    return [
      k.pageHead({
        kicker: "go-smsc · ESME account",
        title: a.system_id,
        lede: a.description || undefined,
        actions: [
          a.enabled ? k.chip("enabled") : k.chip("disabled"),
          ctx.can("admin") ? k.button("Edit", () => editAccount(acc, reload)) : null,
          ctx.can("admin") ? k.button(a.enabled ? "Disable" : "Enable", () => act(() => k.put(`api/connconfigs/${seg(id)}`, { ...acc, enabled: !acc.enabled }), a.enabled ? `${id} disabled` : `${id} enabled`, reload)) : null,
          ctx.can("admin") ? k.button("Delete", () => deleteAccount(id, () => k.navigate("accounts")), { tone: "danger" }) : null,
        ],
      }),
      k.panel({ title: "Settings" }, k.kv([
        ["Messages per second", a.max_tps ? k.num(a.max_tps) : "no limit"],
        ["Sessions at once", a.max_binds ? k.num(a.max_binds) : "no limit"],
        ["Bind modes", or(a.allowed_bind_modes)],
        ["Allowed addresses", or(a.allowed_ips)],
        ["Destination prefixes", or(a.allowed_prefixes)],
        ["Source address policy", a.source_addr_mode || "passthrough"],
        ["Default source", or(a.default_source_addr)],
        ["Replacement source", or(a.force_source_addr)],
        ["Allowed sources", or(a.allowed_source_addrs)],
        ["Alert when back", a.request_alert == null ? "as the pool says" : a.request_alert ? "yes" : "no"],
        ["Cost per message", a.cost_per_sms ? String(a.cost_per_sms) : or("")],
        ["Changed", k.datetime(a.updated_at) || k.datetime(a.created_at)],
      ])),
    ];
  });
  const loadLive = () => {
    section(ctx, sess, (s) => k.get("api/connections", s), (conns) => k.table({
      label: "Sessions",
      rows: (conns ?? []).filter((c) => c.system_id === id),
      empty: "Not bound now.",
      columns: [
        { key: "remote_addr", label: "From", mono: true },
        { key: "bind_mode", label: "Mode" },
        { key: "bound_since", label: "Since", render: (c) => k.datetime(c.bound_since) },
        { key: "current_tps", label: "Per second", align: "right" },
        { key: "in_flight", label: "In flight", align: "right" },
      ],
      actions: ctx.can("operator") ? (c) => k.button("Kick", () => kickSession(c.id, reload), { small: true, tone: "danger" }) : undefined,
    }));
    section(ctx, queue, (s) => k.get("api/queues", s), (q) => {
      const a = (q.accounts ?? []).find((x) => x.account === id) ?? { account: id, ready: 0, retry: 0, coverage: 0, receipts: 0, paused: false };
      return [
        k.stats([
          { label: "Ready", value: k.num(a.ready) },
          { label: "Waiting to retry", value: k.num(a.retry), tone: a.retry ? "warn" : "" },
          { label: "Waiting for coverage", value: k.num(a.coverage) },
          { label: "Receipts to deliver", value: k.num(a.receipts) },
        ]),
        h("div", { class: "kit-toolbar" }, a.paused ? k.chip("paused") : k.chip("live", "sending"), ctx.can("operator") ? queueActions(a, reload) : null),
      ];
    });
  };
  loadLive();
  ctx.every(5000, loadLive);
  section(ctx, msgs, (s) => k.get(`api/messages?conn_id=${seg(id)}&limit=20`, s), (rows) => messageTable(rows));
}

export function messageTable(rows, withAccount = false) {
  return k.table({
    label: "Messages",
    rows: rows ?? [],
    empty: "No messages.",
    columns: [
      { key: "created_at", label: "Time", render: (m) => k.datetime(m.created_at), mono: true },
      withAccount ? { key: "conn_id", label: "Account", render: (m) => accountLink(m.conn_id) } : null,
      { key: "source_addr", label: "From", mono: true },
      { key: "dest_addr", label: "To", mono: true },
      { key: "status", label: "Status", render: (m) => k.chip(m.status) },
      { key: "dlr_status", label: "Receipt", wide: true },
      { key: "reason", label: "Reason", wide: true },
      (rows ?? []).some((m) => m.callback)
        ? { key: "callback", label: "Callback", wide: true, render: (m) => m.callback ? [k.chip(m.callback), m.callback_reason ? k.dim(` ${m.callback_reason}`) : ""] : "" }
        : null,
      { key: "gw_msg_id", label: "ID", mono: true, wide: true },
    ].filter(Boolean),
  });
}

export default function accounts(ctx) {
  if (ctx.parts[1]) return detail(ctx, ctx.parts[1]);
  return list(ctx);
}
