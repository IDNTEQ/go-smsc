// Dashboard: board 04 "session orbit" from the same widgets the IDNTEQ console shows, the
// headline numbers, and the object picked in the orbit with links to its management page.
import { k, h, seg, live, productBase, perSec, rate } from "../lib.js";
import { idleDevice } from "../../widgets.js";
import { heldBy } from "./pools.js";

export default function dashboard(ctx) {
  const base = productBase();
  const w = (tag) => h(tag, { base, instance: "" });
  const setup = h("div"); // what a new gateway still lacks
  const instances = h("div"); // when there are several
  const limits = h("div"); // which limit holds the throughput back now
  const tiles = h("div");
  const picked = h("div", { class: "kit-stack" });
  const orbit = w("idnteq-smsc-orbit");
  const core = h("div"); // the 5G core panel, when the module runs
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · Dashboard",
      title: "Session orbit",
      lede: "go-smsc with only systems around it: ESMEs above, next-hop network elements below. Each ring fills with its rate or open window; the tower shows the queue. Select a ring for its details.",
    }),
    setup,
    tiles,
    limits,
    instances,
    h("div", { class: "kit-cols smsc-dash" },
      k.panel({ title: "Sessions", class: "smsc-orbit" }, orbit),
      h("div", { class: "kit-stack" },
        picked,
        k.panel({ title: "Queue", actions: h("a", { href: k.href("queues") }, "Queues ›") }, w("idnteq-smsc-queue-tower")),
        k.panel({ title: "Session events", actions: h("a", { href: k.href("sessions") }, "Sessions ›") }, w("idnteq-smsc-events")))),
    h("div", { class: "kit-cols" },
      k.panel({ title: "Delivery paths", actions: h("a", { href: k.href("pools") }, "Pools ›") }, w("idnteq-smsc-paths")),
      k.panel({ title: "Throttling", actions: h("a", { href: k.href("accounts") }, "ESME accounts ›") }, w("idnteq-smsc-throttle"))),
    core,
  );

  let snap = null;
  let sel = null;
  const showPick = () => {
    if (!sel || !snap) return picked.replaceChildren();
    if (sel.kind === "esme") {
      const e = (snap.esmes ?? []).find((x) => x.id === sel.id);
      if (!e) return picked.replaceChildren();
      picked.replaceChildren(k.panel({ title: "ESME" },
        h("h2", { class: "smsc-pick" }, e.id),
        k.kv([
          ["Sessions", e.sessions ? `${e.sessions} · ${(e.bind_modes ?? []).join(", ")}` : "not bound"],
          ["From", e.remote || "–"],
          ["Bound since", k.datetime(e.since) || "–"],
          ["Rate", `${perSec(e.tps)}${e.max_tps ? ` of ${k.num(e.max_tps)}` : ""}`],
          ["In flight", k.num(e.in_flight)],
          ["Queue", e.paused ? "paused" : "sending"],
        ]),
        h("div", { class: "kit-toolbar" }, h("a", { href: k.href(`accounts/${seg(e.id)}`) }, "Open account ›"), h("a", { href: k.href(`messages?conn_id=${seg(e.id)}`) }, "Messages ›"))));
    } else {
      const p = (snap.elements ?? []).find((x) => x.name === sel.id);
      if (!p) return picked.replaceChildren();
      picked.replaceChildren(k.panel({ title: "Next hop" },
        h("h2", { class: "smsc-pick" }, p.name),
        k.kv([
          ["State", idleDevice(p) ? "no device connected" : p.healthy && p.active ? (p.active < p.connections ? "partial" : "up") : "down"],
          ["Address", p.kind === "device" ? "device gateway" : p.kind === "5g" ? "5G core: SMSF, IP-SM-GW" : p.host],
          ["Path", p.kind],
          [p.kind === "5g" ? "Peers answering" : "Connections up", `${p.active} of ${p.connections}`],
          ["Window in use", p.window_size ? `${k.num(p.window_used)} of ${k.num(p.window_size)}` : "–"],
          ["Sent", `${perSec(p.tps)}${p.max_tps ? ` of ${k.num(p.max_tps)}` : ""}`],
          ["Waiting", `${k.num(p.waiting)}${heldBy(p) ? ` · ${heldBy(p)}` : ""}`],
        ]),
        p.kind === "device" ? h("a", { href: k.href("devices") }, "Devices ›") : p.kind === "5g" ? h("a", { href: k.href("5g") }, "5G core ›") : h("a", { href: k.href(`pools/${seg(p.name)}`) }, "Open pool ›")));
    }
  };
  ctx.main.addEventListener("idnteq-select", (e) => { sel = e.detail.id == null ? null : e.detail; showPick(); });

  live(ctx, (d) => {
    snap = d;
    if (d.core && !core.firstChild) core.replaceChildren(k.panel({ title: "5G core", actions: h("a", { href: k.href("5g") }, "5G core ›") }, h("idnteq-smsc-core", { base, instance: d.instance ?? "" })));
    for (const el of ctx.main.querySelectorAll("[instance='']")) el.setAttribute("instance", d.instance ?? "");
    const missing = d.setup ?? [];
    setup.replaceChildren(...(missing.length ? [
      k.alertBox(missing.includes("no_pools")
        ? "No next-hop pool is connected. Messages cannot be sent on: they get a failure receipt after their retries."
        : "There is no MT route. Messages cannot be sent on: they get a failure receipt after their retries."),
      h("p", {}, missing.includes("no_pools") ? h("a", { href: k.href("pools") }, "Add a pool ›") : h("a", { href: k.href("routes") }, "Add a route ›")),
    ] : []));
    const poolLink = (e) => h("a", { href: k.href(e.kind === "5g" ? "5g" : `pools/${seg(e.name)}`) }, e.name);
    limits.replaceChildren(...(d.elements ?? []).flatMap((e) => [
      e.rate_unset ? h("p", {}, k.chip("warn", "rate not set"), " ", poolLink(e), " sends without a limit. Enter the messages per second agreed with the operator.") : null,
      heldBy(e) ? h("p", {}, k.chip("warn", "limit reached"), " ", poolLink(e), ` is ${heldBy(e)}: ${e.limited_by === "rate" ? `${k.num(e.max_tps)} per s` : `${k.num(e.window_used)} of ${k.num(e.window_size)}`}, ${k.num(e.waiting)} waiting.`) : null,
    ].filter(Boolean)));
    const all = d.instances ?? [];
    instances.replaceChildren(...(all.length > 1 ? [k.panel({ title: "Instances" }, k.table({
      label: "Instances",
      rows: all,
      columns: [
        { key: "name", label: "Name", mono: true },
        { key: "version", label: "Version" },
        { key: "started", label: "Running since", render: (i) => k.datetime(i.started) },
        { key: "sessions", label: "Sessions", align: "right" },
        { key: "in_rate", label: "In per s", align: "right", render: (i) => rate(i.in_rate) },
        { key: "out_rate", label: "Out per s", align: "right", render: (i) => rate(i.out_rate) },
      ],
    }))] : []));
    const q = d.queue ?? {};
    const els = d.elements ?? [];
    const hops = els.filter((e) => !idleDevice(e));
    const down = hops.filter((e) => !e.healthy || !e.active).length;
    tiles.replaceChildren(k.stats([
      { label: "ESMEs bound", value: k.num((d.esmes ?? []).filter((e) => e.sessions).length), sub: `${k.num((d.esmes ?? []).length)} accounts` },
      { label: "Next hops up", value: `${hops.length - down} of ${hops.length}`, tone: down ? "crit" : hops.length ? "ok" : "none" },
      { label: "In", value: rate(q.in_rate), unit: "per s" },
      { label: "Out", value: rate(q.out_rate), unit: "per s" },
      { label: "Queued", value: k.num((q.ready ?? 0) + (q.retry ?? 0) + (q.coverage ?? 0)), tone: q.retry ? "warn" : "" },
    ]));
    showPick();
  });
}
