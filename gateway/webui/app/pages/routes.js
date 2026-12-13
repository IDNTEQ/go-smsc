// Routes: MT routes (destination prefix → pools) with a route test, and MO routes (destination
// pattern → an ESME account or an HTTP callback).
import { k, h, seg, section, act, accountLink, poolLink } from "../lib.js";

const STRATEGY = [
  { value: "failover", label: "Failover: the first healthy pool" },
  { value: "round_robin", label: "Round robin over healthy pools" },
  { value: "least_cost", label: "Least cost among healthy pools" },
];

const poolsText = (r) => (r.pools ?? []).map((p) => (p.cost ? `${p.name}:${p.cost}` : p.name));
const parsePools = (lines) => lines.map((l) => {
  const [name, cost] = l.split(":").map((s) => s.trim());
  return cost ? { name, cost: Number(cost) } : { name };
});

function editMT(route, poolNames, done) {
  const edit = Boolean(route);
  return k.formDialog({
    title: edit ? `Edit MT route ${route.prefix}` : "New MT route",
    fields: [
      { name: "prefix", label: "Destination prefix", required: true, help: "Digits without +; * for every destination" },
      { name: "strategy", label: "Strategy", type: "select", options: STRATEGY },
      { name: "pools", label: "Pools in order", type: "list", required: true, help: `One per line; name:cost for least cost. Pools: ${poolNames.join(", ") || "none yet"}` },
    ],
    values: { strategy: "failover", ...route, pools: route ? poolsText(route) : [] },
    submit: edit ? "Save" : "Create route",
    onSubmit: async (v) => {
      const b = { prefix: v.prefix.replace(/^\+/, ""), strategy: v.strategy, pools: parsePools(v.pools) };
      const r = edit ? await k.put(`api/routes/mt/${seg(route.prefix)}`, b) : await k.post("api/routes/mt", b);
      k.toast(`MT route ${b.prefix} saved`);
      done();
      return r;
    },
  });
}

const moID = (r) => (r.source_prefix ? `${r.dest_pattern}:${r.source_prefix}` : r.dest_pattern);

function editMO(route, accounts, done) {
  const edit = Boolean(route);
  return k.formDialog({
    title: edit ? `Edit MO route ${route.dest_pattern}` : "New MO route",
    fields: [
      { name: "dest_pattern", label: "Destination", required: true, help: "Exact number, or a prefix ending in *" },
      { name: "source_prefix", label: "Only from senders starting with", help: "Empty: any sender" },
      { name: "priority", label: "Priority", type: "number", help: "Higher is checked first" },
      { name: "type", label: "Deliver to", type: "select", options: [{ value: "smpp", label: "An ESME account over SMPP" }, { value: "http", label: "An HTTP callback" }] },
      { name: "conn_id", label: "ESME account", type: "select", options: [{ value: "", label: "(any bound client)" }, ...accounts.map((a) => a.system_id)] },
      { name: "callback_url", label: "Callback URL", type: "url", full: true, help: "For HTTP delivery" },
    ],
    values: route ? { ...route, ...route.target } : { type: "smpp", priority: 0 },
    submit: edit ? "Save" : "Create route",
    onSubmit: async (v) => {
      const b = { dest_pattern: v.dest_pattern, source_prefix: v.source_prefix, priority: v.priority ?? 0, target: { type: v.type, conn_id: v.type === "smpp" ? v.conn_id : "", callback_url: v.type === "http" ? v.callback_url : "" } };
      const r = edit ? await k.put(`api/routes/mo/${seg(moID(route))}`, b) : await k.post("api/routes/mo", b);
      k.toast(`MO route ${b.dest_pattern} saved`);
      done();
      return r;
    },
  });
}

async function remove(what, path, done) {
  const ok = await k.confirm({ title: `Delete ${what}`, text: "Messages that matched it use the next route that matches.", confirm: "Delete route", danger: true });
  if (ok) await act(() => k.del(path), `${what} deleted`, done);
}

function routeTest() {
  const input = h("input", { class: "kit-input", name: "msisdn", inputmode: "tel", placeholder: "for example 4917012345678", required: true, "aria-label": "Destination number" });
  const out = h("div", { role: "status", "aria-live": "polite" });
  const f = h("form", { class: "kit-toolbar" }, input, k.button("Find route", undefined, { type: "submit" }));
  f.addEventListener("submit", async (e) => {
    e.preventDefault();
    try {
      const r = await k.get(`api/routes/mt/resolve?msisdn=${encodeURIComponent(input.value.trim())}`);
      out.replaceChildren(r.route == null
        ? k.alertBox(`No route matches ${r.msisdn}: the message would be refused.`, "warn")
        : k.kv([
          ["Route", h("span", { class: "kit-mono" }, r.route)],
          ["Strategy", r.strategy],
          ["Pools", (r.pools ?? []).join(" → ") || "–"],
          ["Would use now", r.pool ? poolLink(r.pool) : h("span", { class: "kit-crit" }, "no healthy pool")],
        ]));
    } catch (x) {
      out.replaceChildren(k.alertBox(x));
    }
  });
  return [h("p", { class: "kit-dim kit-small", style: { margin: 0 } }, "Which route and pool a destination takes now."), f, out];
}

export default function routes(ctx) {
  const mt = h("div");
  const mo = h("div");
  const admin = ctx.can("admin");
  let poolNames = [];
  let accounts = [];
  k.mount(ctx.main,
    k.pageHead({ kicker: "go-smsc · Routes", title: "Routes", lede: "MT routes pick the pools for a destination; MO routes pick the client for a message from a handset." }),
    h("div", { class: "kit-cols" },
      k.panel({ title: "MT routes", actions: admin ? k.button("New MT route", () => editMT(null, poolNames, loadMT), { tone: "primary", small: true }) : null }, mt),
      k.panel({ title: "Route test" }, routeTest())),
    k.panel({ title: "MO routes", actions: admin ? k.button("New MO route", () => editMO(null, accounts, loadMO), { tone: "primary", small: true }) : null }, mo),
  );
  k.get("api/pools", ctx.signal).then((p) => { poolNames = (p ?? []).map((x) => x.name); }).catch(() => undefined);
  k.get("api/connconfigs", ctx.signal).then((a) => { accounts = a ?? []; }).catch(() => undefined);
  const loadMT = section(ctx, mt, (s) => k.get("api/routes/mt", s), (rows) => k.table({
    label: "MT routes",
    rows: rows ?? [],
    empty: "No MT routes: no message has a way out.",
    columns: [
      { key: "prefix", label: "Prefix", mono: true },
      { key: "strategy", label: "Strategy" },
      { key: "pools", label: "Pools in order", render: (r) => h("span", null, ...(r.pools ?? []).flatMap((p, i) => [i ? " → " : "", poolLink(p.name), p.cost ? k.dim(` (${p.cost})`) : ""])) },
    ],
    actions: admin ? (r) => [k.button("Edit", () => editMT(r, poolNames, loadMT), { small: true }), k.button("Delete", () => remove(`MT route ${r.prefix}`, `api/routes/mt/${seg(r.prefix)}`, loadMT), { small: true, tone: "danger" })] : undefined,
  }));
  const loadMO = section(ctx, mo, (s) => k.get("api/routes/mo", s), (rows) => k.table({
    label: "MO routes",
    rows: rows ?? [],
    empty: "No MO routes: messages from handsets go to the client that last sent to them.",
    columns: [
      { key: "dest_pattern", label: "Destination", mono: true },
      { key: "source_prefix", label: "From", mono: true },
      { key: "priority", label: "Priority", align: "right" },
      { key: "target", label: "Deliver to", render: (r) => (r.target?.type === "http" ? h("span", { class: "kit-mono" }, r.target.callback_url) : r.target?.conn_id ? accountLink(r.target.conn_id) : k.dim("any bound client")) },
    ],
    actions: admin ? (r) => [k.button("Edit", () => editMO(r, accounts, loadMO), { small: true }), k.button("Delete", () => remove(`MO route ${r.dest_pattern}`, `api/routes/mo/${seg(moID(r))}`, loadMO), { small: true, tone: "danger" })] : undefined,
  }));
}
