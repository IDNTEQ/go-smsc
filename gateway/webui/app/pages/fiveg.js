// 5G core: the 5G module (go-smsc as SMS-GMSC and SMS-IWMSC): its NRF registrations, the peer
// NFs it talks to (NRF, UDM, SMSF, IP-SM-GW), delivery order and counters. Settings come from
// the GW_5G_* environment (docs/5g.md); this page shows them and changes nothing.
import { k, h, section, live, or, productBase } from "../lib.js";

const when = (t) => (t ? k.datetime(t) : k.dim("–"));

/** Counters "mt|smsf|delivered" grouped into rows of a table. */
function counterRows(counters, prefix) {
  const rows = [];
  for (const [key, n] of Object.entries(counters ?? {})) {
    const parts = key.split("|");
    if (parts[0] !== prefix) continue;
    rows.push({ what: parts.slice(1).join(" · "), n });
  }
  return rows.sort((a, b) => a.what.localeCompare(b.what));
}

export default function fiveg(ctx) {
  const base = productBase();
  const head = h("div");
  const nfs = h("div");
  const peers = h("div");
  const counters = h("div");
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · 5G core",
      title: "5G core",
      lede: "go-smsc as SMS-GMSC and SMS-IWMSC of a 5G core (TS 23.540): the NRF registrations, the network functions it talks to and how MT messages are delivered. Settings are in the GW_5G_* environment.",
    }),
    head,
    h("div", { class: "kit-cols" },
      k.panel({ title: "Now" }, h("idnteq-smsc-core", { base, instance: "" })),
      k.panel({ title: "Delivery paths" }, h("idnteq-smsc-paths", { base, instance: "" }))),
    k.panel({ title: "NRF registrations" }, nfs),
    k.panel({ title: "Peers" }, peers),
    k.panel({ title: "Counters since the start" }, counters),
  );
  live(ctx, (d) => {
    for (const el of ctx.main.querySelectorAll("[instance='']")) el.setAttribute("instance", d.instance ?? "");
  });
  section(ctx, head, (s) => k.get("api/5g", s), (st) => {
    if (!st.enabled) {
      return k.empty("The 5G module is off. Set GW_5G_SBI_ADDR and the other GW_5G_* variables to turn it on (docs/5g.md).");
    }
    nfs.replaceChildren(k.table({
      label: "NRF registrations",
      rows: st.nfs ?? [],
      empty: "No NRF configured.",
      columns: [
        { key: "nf_type", label: "NF type" },
        { key: "instance_id", label: "Instance", mono: true },
        { key: "registered", label: "State", render: (n) => (n.registered ? k.chip("up", "registered") : st.nrf ? k.chip("down", "not registered") : k.dim("no NRF")) },
        { key: "heartbeat_sec", label: "Heartbeat", render: (n) => (n.heartbeat_sec ? `${n.heartbeat_sec} s` : k.dim("–")) },
        { key: "last_heartbeat", label: "Last heartbeat", render: (n) => when(n.last_heartbeat) },
        { key: "last_error", label: "Last error", render: (n) => or(n.last_error), wide: true },
      ],
    }));
    peers.replaceChildren(k.table({
      label: "Peers",
      rows: st.peers ?? [],
      sortBy: "nf_type",
      empty: "No request sent yet.",
      columns: [
        { key: "nf_type", label: "NF", sort: true },
        { key: "api_root", label: "apiRoot", mono: true },
        { key: "instance_id", label: "Instance", mono: true, wide: true, render: (p) => or(p.instance_id) },
        { key: "source", label: "Found by", render: (p) => ({ config: "configuration", nrf: "NRF discovery", udm: "UDM answer" })[p.source] ?? p.source },
        { key: "state", label: "State", render: (p) => (p.last_ok && (!p.last_error_at || p.last_ok >= p.last_error_at) ? k.chip("up", "answering") : k.chip("down", "no answer")) },
        { key: "requests", label: "Requests", align: "right", render: (p) => k.num(p.requests) },
        { key: "errors", label: "No answer", align: "right", render: (p) => k.num(p.errors) },
        { key: "latency_ms", label: "Latency", align: "right", render: (p) => (p.latency_ms ? `${p.latency_ms.toFixed(1)} ms` : k.dim("–")) },
        { key: "last_error", label: "Last error", wide: true, render: (p) => or(p.last_error) },
      ],
    }));
    const c = st.counters ?? {};
    counters.replaceChildren(h("div", { class: "kit-cols" },
      k.table({ label: "MT", rows: counterRows(c, "mt"), empty: "No MT yet.", columns: [{ key: "what", label: "MT · node · outcome" }, { key: "n", label: "Count", align: "right", render: (r) => k.num(r.n) }] }),
      k.table({ label: "MO", rows: [...counterRows(c, "mo"), ...counterRows(c, "notify").map((r) => ({ ...r, what: `UDM notification · ${r.what}` }))], empty: "No MO yet.", columns: [{ key: "what", label: "MO and notifications" }, { key: "n", label: "Count", align: "right", render: (r) => k.num(r.n) }] })));
    return k.panel({ title: "Configuration" }, k.kv([
      ["apiRoot", `${st.api_root}${st.tls ? " · TLS" : " · h2c"}`],
      ["Requests to go-smsc", (st.auth ?? []).includes("open") ? k.chip("degraded", "open: no access token, no client certificate") : (st.auth ?? []).map((a) => ({ oauth2: "access token", mtls: "client certificate" })[a] ?? a).join(" and ")],
      ["Service centre", st.sc_address],
      ["PLMN", or(st.plmn)],
      ["NRF", st.nrf ? `${st.nrf}${st.oauth2 ? " · OAuth2" : ""}` : k.dim("none, static peers")],
      ["UDM", st.udm || k.dim("by NRF discovery")],
      ["Domain order", (st.domain_order ?? []).join(" → ")],
      ["SMSF access order", (st.access_order ?? []).join(" → ")],
      ["Next pool of the route on", (st.fallback_on ?? []).join(", ") || k.dim("never")],
      ["MT payload", st.mt_payload === "cp" ? "CP-DATA around RP-DATA" : "RP-DATA"],
      ["Window", k.num(st.window)],
      ["Static peers", (st.static_peers ?? []).length ? st.static_peers.map((p) => `${p.nf_type}${p.instance_id ? "/" + p.instance_id : ""} = ${p.api_root}`).join(", ") : k.dim("none")],
    ]));
  }, 10000);
}
