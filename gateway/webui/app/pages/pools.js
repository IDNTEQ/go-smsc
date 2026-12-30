// Next-hop pools: the SMPP binds go-smsc opens to the next network element (an SMSC, the SS7
// gateway, the Diameter gateway), and the built-in next hops (device gateway, 5G core).
// pools/<name> shows one pool with its live window and its routes.
import { k, h, seg, section, act, live, or, perSec, rate } from "../lib.js";

const sections = (edit) => [
  {
    title: "Connection",
    fields: [
      { name: "name", label: "Name", required: true, readonly: edit },
      { name: "host", label: "Host", required: true },
      { name: "port", label: "Port", type: "number", required: true, min: 1, max: 65535 },
      { name: "system_id", label: "System ID", required: true },
      { name: "password", label: "Password", type: "password", autocomplete: "new-password", help: edit ? "Leave empty to keep the current one" : "Or name an environment variable below" },
      { name: "password_env", label: "Password from environment variable", help: "Keeps the password out of the store" },
      { name: "bind_mode", label: "Bind mode", type: "select", options: ["transceiver", "transmitter", "receiver"] },
      { name: "interface_version", label: "SMPP version", type: "select", options: ["3.4", "5.0"] },
      { name: "path", label: "Delivery path", type: "select", options: ["smpp", "map", "diameter"], help: "smpp: an SMSC; map: ss7-gateway; diameter: diameter-gateway. map and diameter answer after the delivery" },
      { name: "fallback_on", label: "Hand over to the route's next pool on", type: "list", full: true, help: "Paths map and diameter: unknown_user, absent, no_lookup, not_diameter (diameter only). Empty: never. A message that may have reached the handset is never handed over" },
      { name: "connections", label: "Connections", type: "number", min: 1, help: "Default 1. Not more than the operator allows for the account" },
      { name: "window_size", label: "Window per connection", type: "number", min: 1, help: "Messages in flight per connection, as agreed with the operator. Default 10, or 5000 when it answers after the delivery" },
      { name: "max_tps", label: "Messages per second", type: "number", min: 0, help: "The rate agreed with the operator, for all connections together. 0: no limit. Required unless it answers after the delivery" },
      { name: "enquire_link_sec", label: "Keep-alive in seconds", type: "number", min: 5, max: 600, help: "Time between two enquire_link per connection, as the operator asks. Default 15. Without an answer within 10 seconds the pool connects again" },
      { name: "tls_enabled", label: "TLS", type: "checkbox" },
      { name: "tls_insecure_skip_verify", label: "Accept any certificate (lab only)", type: "checkbox" },
    ],
  },
  {
    title: "Source address",
    fields: [
      { name: "source_addr", label: "Source address", help: "Used when a message has none" },
      { name: "source_addr_ton", label: "TON", type: "number", min: 0, max: 6, help: "Empty: from the address" },
      { name: "source_addr_npi", label: "NPI", type: "number", min: 0, max: 18, help: "Empty: from the address" },
    ],
  },
  {
    title: "Delivery and retries",
    fields: [
      { name: "response_after_delivery", label: "Answers after the delivery (no retries in the next hop)", type: "checkbox", full: true },
      { name: "response_timeout_sec", label: "Answer timeout in seconds", type: "number", min: 1, help: "Default 30, or 120 when it answers after the delivery" },
      { name: "request_alert", label: "Ask for an alert when an absent handset is back", type: "checkbox" },
      { name: "retry_schedule_sec", label: "Retry schedule in seconds", type: "list", help: "Default 60, 120, 300, 600, 1800, 3600; the last repeats" },
      { name: "retry_max_age_min", label: "Give up after minutes", type: "number", min: 1, help: "Default 1440" },
      { name: "alert_fallback_min", label: "Retry without an alert after minutes", type: "number", min: 1, help: "Default 60" },
    ],
  },
];

function body(v) {
  const out = { ...v };
  for (const n of ["port", "connections", "window_size", "enquire_link_sec", "response_timeout_sec", "retry_max_age_min", "alert_fallback_min"]) out[n] = v[n] ?? 0;
  for (const n of ["source_addr_ton", "source_addr_npi"]) if (v[n] == null) delete out[n];
  out.retry_schedule_sec = (v.retry_schedule_sec ?? []).map(Number).filter((x) => x > 0);
  if (!out.retry_schedule_sec.length) delete out.retry_schedule_sec;
  if (!out.fallback_on?.length) delete out.fallback_on;
  if (v.max_tps == null || v.max_tps === "") delete out.max_tps;
  if (!out.password) delete out.password;
  if (!out.password_env) delete out.password_env;
  return out;
}

export function editPool(pool, done) {
  const edit = Boolean(pool);
  return k.formDialog({
    title: edit ? `Edit ${pool.name}` : "New next-hop pool",
    sections: sections(edit),
    values: { bind_mode: "transceiver", interface_version: "3.4", path: "smpp", ...pool },
    submit: edit ? "Save and reconnect" : "Create and connect",
    intro: edit ? "Saving connects the pool with the new settings first; if that fails, the running pool stays as it is." : "The pool connects when it is created; it is only saved if a connection works.",
    wide: true,
    onSubmit: async (v) => {
      const b = body(v);
      const r = edit ? await k.put(`api/pools/${seg(pool.name)}`, b) : await k.post("api/pools", b);
      k.toast(edit ? `${pool.name} saved` : `${b.name} created`);
      done?.(r);
      return r;
    },
  });
}

async function deletePool(name, done) {
  const ok = await k.confirm({ title: `Delete ${name}`, text: "The pool disconnects now. Routes that name it skip it; a route with no other pool stops delivering.", confirm: "Delete pool", danger: true });
  if (ok) await act(() => k.del(`api/pools/${seg(name)}`), `${name} deleted`, done);
}

// What makes messages wait for this next hop, null for nothing.
export function heldBy(e) {
  if (e.limited_by === "rate") return "held back by its messages per second";
  if (e.limited_by === "window") return e.kind === "5g" ? "held back by GW_5G_WINDOW" : "held back by its window";
  return null;
}

const builtIn = { device: "devices", "5g": "5g" };
const state = (p) => (p.name === "5g" ? (p.healthy ? k.chip("up", `${p.active_connections} peers answering`) : k.chip("down")) : !p.host && !p.connections ? k.dim("no device connected") : p.name === "device" ? k.chip("up", k.plural(p.active_connections, "device")) : p.healthy ? (p.active_connections < p.connections ? k.chip("partial", `${p.active_connections} of ${p.connections} up`) : k.chip("up")) : k.chip("down"));

function list(ctx) {
  const slot = h("div");
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · Next-hop pools",
      title: "Next-hop pools",
      lede: "The SMPP binds to the next network element (an SMSC, the SS7 gateway, the Diameter gateway) and the built-in 5G core. Routes send each destination to one or more pools; with failover a pool that does not serve a subscriber hands the message to the next one.",
      actions: ctx.can("admin") ? k.button("New pool", () => editPool(null, reload), { tone: "primary" }) : null,
    }),
    k.panel({ title: "Pools" }, slot),
  );
  let win = new Map();
  let rows = [];
  const draw = () => k.table({
    label: "Pools",
    rows,
    sortBy: "name",
    // the device gateway and the 5G core are not SMPP pools: they have pages of their own
    href: (p) => k.href(p.host ? `pools/${seg(p.name)}` : builtIn[p.name] ?? "devices"),
    empty: "No pools yet. Without a pool no message leaves go-smsc.",
    columns: [
      { key: "name", label: "Name", sort: true },
      { key: "state", label: "State", render: state },
      { key: "host", label: "Address", mono: true, render: (p) => (p.host ? `${p.host}:${p.port}` : k.dim("built in")) },
      { key: "path", label: "Path", render: (p) => (p.name === "5g" ? "5G SBI" : p.name === "device" ? "device" : p.path || "smpp") },
      { key: "system_id", label: "System ID", wide: true },
      { key: "window", label: "Window", align: "right", render: (p) => { const e = win.get(p.name); return e && e.window_size ? `${k.num(e.window_used)} of ${k.num(e.window_size)}` : k.dim("–"); } },
      { key: "tps", label: "Out", align: "right", render: (p) => perSec(win.get(p.name)?.tps) },
      { key: "bind_mode", label: "Bind", wide: true },
    ],
    actions: ctx.can("admin") ? (p) => (p.host ? [k.button("Edit", () => k.get(`api/pools/${seg(p.name)}`).then((full) => editPool(full, reload)).catch((e) => k.toast(e.message, "crit")), { small: true }), k.button("Delete", () => deletePool(p.name, reload), { small: true, tone: "danger" })] : null) : undefined,
  });
  const reload = () => run();
  const run = section(ctx, slot, (s) => k.get("api/pools", s), (p) => { rows = p ?? []; return draw(); }, 10000);
  live(ctx, (d) => { win = new Map((d.elements ?? []).map((e) => [e.name, e])); if (rows.length) slot.replaceChildren(draw()); });
}

function detail(ctx, name) {
  ctx.title(name);
  const head = h("div", { class: "smsc-stack" });
  const now = h("div");
  const used = h("div");
  k.mount(ctx.main, head, k.panel({ title: "Now" }, now), k.panel({ title: "Routes that use it" }, used));
  const reload = () => load();
  const load = section(ctx, head, (s) => k.get(`api/pools/${seg(name)}`, s), (p) => [
    k.pageHead({
      kicker: "go-smsc · Next-hop pool",
      title: p.name,
      lede: `${p.host}:${p.port} as ${p.system_id}`,
      actions: ctx.can("admin") ? [k.button("Edit", () => editPool(p, reload)), k.button("Delete", () => deletePool(p.name, () => k.navigate("pools")), { tone: "danger" })] : null,
    }),
    k.panel({ title: "Settings" }, k.kv([
      ["Bind", `${p.bind_mode || "transceiver"} · SMPP ${p.interface_version || "3.4"}`],
      ["Delivery path", p.path || "smpp"],
      ["Hands over on", p.fallback_on?.length ? p.fallback_on.join(", ") : "never"],
      ["Connections", `${p.connections} × window ${p.window_size}`],
      ["Messages per second", p.max_tps ? `at most ${k.num(p.max_tps)}` : p.max_tps === 0 || p.response_after_delivery ? "no limit" : k.chip("warn", "not set: enter the operator's rate")],
      ["Keep-alive", `enquire_link every ${p.enquire_link_sec} s`],
      ["Password", p.password_env ? `from ${p.password_env}` : p.password_set ? "set" : "none"],
      ["TLS", p.tls_enabled ? (p.tls_insecure_skip_verify ? "on, any certificate" : "on") : "off"],
      ["Source address", or(p.source_addr)],
      ["Answers after delivery", p.response_after_delivery ? "yes" : "no"],
      ["Answer timeout", p.response_timeout_sec ? `${p.response_timeout_sec} s` : "default"],
      ["Alert when back", p.request_alert ? "yes" : "no"],
      ["Retry schedule", p.retry_schedule_sec?.length ? p.retry_schedule_sec.map((s) => k.dur(s)).join(", ") : "default"],
      ["Give up after", p.retry_max_age_min ? k.dur(p.retry_max_age_min * 60) : "default (24 h)"],
    ])),
  ]);
  live(ctx, (d) => {
    const e = (d.elements ?? []).find((x) => x.name === name);
    now.replaceChildren(e ? k.stats([
      { label: "State", value: e.healthy ? (e.active < e.connections ? "partial" : "up") : "down", tone: e.healthy ? (e.active < e.connections ? "warn" : "ok") : "crit" },
      { label: "Connections up", value: `${e.active} of ${e.connections}` },
      { label: "Window in use", value: e.window_size ? `${k.num(e.window_used)} of ${k.num(e.window_size)}` : "–" },
      { label: "Sent", value: rate(e.tps), unit: e.max_tps ? `of ${k.num(e.max_tps)} per s` : "per s" },
      { label: "Waiting", value: k.num(e.waiting), sub: heldBy(e) ?? "", tone: e.limited_by ? "warn" : "" },
    ]) : k.empty("This pool is not running."));
  });
  section(ctx, used, (s) => k.get("api/routes/mt", s), (routes) => k.table({
    label: "MT routes",
    rows: (routes ?? []).filter((r) => (r.pools ?? []).some((p) => p.name === name)),
    empty: "No MT route sends to this pool.",
    columns: [
      { key: "prefix", label: "Prefix", mono: true, render: (r) => h("a", { href: k.href("routes") }, r.prefix) },
      { key: "strategy", label: "Strategy" },
      { key: "pools", label: "Pools", render: (r) => r.pools.map((p) => p.name).join(" → ") },
    ],
  }));
}

export default function pools(ctx) {
  if (ctx.parts[1]) return detail(ctx, ctx.parts[1]);
  return list(ctx);
}
