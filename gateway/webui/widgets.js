// The go-smsc dashboard widgets (IDNTEQ integration contract, section 3), served at
// /ui/widgets.js without sign-in. They read the live snapshot at <base>admin/api/live (server-sent
// events) and draw board 04 "session orbit": ESMEs above go-smsc, next-hop network elements
// below, never handsets; the queue as a glass tower; throttling per account; session events.
// The same elements make go-smsc's own dashboard and its screen in the IDNTEQ console.
import { IdnteqWidget, define, esc, plural, nodata } from "./kit/widget.js";

const PATH = "admin/api/live";
const num = (n) => (n == null ? "–" : Math.round(n).toLocaleString("en-US"));
/** Messages per second: one decimal below 10. */
const tps = (v) => (v == null ? "–" : !v ? "0" : v >= 10 ? Math.round(v).toLocaleString("en-US") : v.toFixed(1));
/** A round scale above n: 1, 2 or 5 times a power of ten. */
function nice(n) {
  const p = 10 ** Math.floor(Math.log10(Math.max(1, n)));
  return [1, 2, 5, 10].map((m) => m * p).find((x) => x >= n);
}
const clamp = (v) => (v == null || !isFinite(v) ? 0 : Math.max(0, Math.min(1, v)));
const time = (iso) => {
  const d = new Date(iso);
  return isNaN(d.getTime()) ? "" : d.toLocaleTimeString("en-GB", { hour12: false });
};

class SmscWidget extends IdnteqWidget {
  path = PATH;
}

// ---- session orbit ----

const CX = 320, CY = 300, R = 228, TRACK = 214;

/** The device gateway with no handset connected, or the 5G core before it talked to a peer: waiting, not down. */
export const idleDevice = (e) => (e.kind === "device" || e.kind === "5g") && !e.connections;

/** Positions of n nodes on the upper (sign -1) or lower (sign 1) arc. */
function arc(n, sign) {
  if (!n) return [];
  const span = n === 1 ? 0 : Math.min(130, 34 * (n - 1));
  return Array.from({ length: n }, (_, i) => {
    const a = ((-90 + (n === 1 ? 0 : -span / 2 + (span * i) / (n - 1))) * Math.PI) / 180;
    return { x: CX + R * Math.cos(a), y: CY + sign * -R * Math.sin(a) };
  });
}

function node(p, o) {
  const r = o.small ? 28 : 34;
  const c = 2 * Math.PI * r;
  const ring = o.down
    ? `<circle cx="${p.x}" cy="${p.y}" r="${r}" fill="var(--c-panel-solid)" stroke="var(--c-crit)" stroke-width="2"/>`
    : `<circle cx="${p.x}" cy="${p.y}" r="${r}" fill="var(--c-panel-solid)" stroke="var(--c-track)" stroke-width="6" ${o.idle ? `stroke-dasharray="3 5"` : ""}/>
<circle cx="${p.x}" cy="${p.y}" r="${r}" fill="none" stroke="${o.fill > 0.9 ? "var(--c-warn)" : o.color}" stroke-width="6" stroke-dasharray="${(clamp(o.fill) * c).toFixed(1)} ${c.toFixed(1)}" transform="rotate(-90 ${p.x} ${p.y})"/>`;
  const dot = o.live ? `<circle class="pulse" cx="${p.x + r * 0.75}" cy="${p.y - r * 0.75}" r="4" fill="var(--c-ok)"/>` : "";
  const ty = o.sign > 0 ? p.y + r + 18 : p.y - r - 12;
  return `<g class="nd" ${o.attrs}>${ring}${dot}
<text x="${p.x}" y="${p.y + 4}" text-anchor="middle" fill="${o.down ? "var(--c-crit-2)" : o.idle ? "var(--c-text-3)" : "var(--c-text)"}" font-size="12">${esc(o.name.length > 11 ? o.name.slice(0, 10) + "…" : o.name)}</text>
<text x="${p.x}" y="${ty}" text-anchor="middle" fill="${o.down ? "var(--c-crit-2)" : "var(--c-text-2)"}" font-size="11">${esc(o.sub)}</text></g>`;
}

/** <idnteq-smsc-orbit>: go-smsc in the centre, bound ESMEs above, next-hop pools below. Selecting a node dispatches idnteq-select {kind: "esme" | "pool"}. */
class Orbit extends SmscWidget {
  render(d) {
    const inst = this.getAttribute("instance") || d.instance || "";
    const many = (d.instances ?? []).length;
    const centre = many > 1 ? plural(many, "instance") : inst;
    const esmes = (d.esmes ?? []).filter((e) => e.sessions > 0).sort((a, b) => a.id.localeCompare(b.id));
    const idle = (d.esmes ?? []).filter((e) => !e.sessions && e.enabled !== false).length;
    const els = [...(d.elements ?? [])].sort((a, b) => a.name.localeCompare(b.name));
    const MAX = 7;
    const shownE = esmes.slice(0, MAX), shownP = els.slice(0, MAX);
    const up = arc(shownE.length, -1), down = arc(shownP.length, 1);
    const links = [];
    const nodes = [];
    shownE.forEach((e, i) => {
      const p = up[i];
      const fill = e.max_tps ? e.tps / e.max_tps : 0;
      const moving = e.tps > 0.01;
      links.push(`<path d="M${p.x} ${p.y + 34} L${CX + (p.x - CX) * 0.3} ${CY - 66 + Math.abs(p.x - CX) * 0.05}" stroke="var(--c-accent)" stroke-width="2" class="${moving ? "flow" : "flow-slow"}" opacity="${moving ? 1 : 0.45}"/>`);
      const sub = `ESME · ${tps(e.tps)}/s${e.max_tps ? ` of ${num(e.max_tps)}` : ""}${e.sessions > 1 ? ` · ${e.sessions} binds` : ""}`;
      const label = `${e.id}: ESME, ${plural(e.sessions, "session")}, ${tps(e.tps)} messages per second${e.max_tps ? ` of ${e.max_tps}` : ""}${e.paused ? ", queue paused" : ""}`;
      nodes.push(node(p, { name: e.id, sub: e.paused ? "queue paused" : sub, fill, color: "var(--c-accent)", live: true, sign: -1, small: shownE.length > 5, attrs: this.selectable({ kind: "esme", id: e.id, instance: inst, label: e.id }, label) }));
    });
    shownP.forEach((e, i) => {
      const p = down[i];
      const waiting = idleDevice(e);
      const isDown = !waiting && (!e.healthy || !e.active);
      const fill = e.window_size ? e.window_used / e.window_size : 0;
      const moving = e.tps > 0.01;
      links.push(isDown
        ? `<path d="M${CX + (p.x - CX) * 0.3} ${CY + 66} L${p.x} ${p.y - 34}" stroke="var(--c-crit)" stroke-width="2" stroke-dasharray="4 6"/>`
        : `<path d="M${CX + (p.x - CX) * 0.3} ${CY + 66} L${p.x} ${p.y - 34}" stroke="var(--c-violet)" stroke-width="2" class="${moving ? "flow" : "flow-slow"}" opacity="${moving ? 1 : 0.45}"/>`);
      const sub = waiting ? (e.kind === "5g" ? "5G core · no peer yet" : "no device connected") : e.kind === "5g" ? `5G core · ${e.active} of ${e.connections} peers · ${tps(e.tps)}/s` : isDown ? `down · ${e.active} of ${e.connections}` : e.kind === "device" ? `${plural(e.active, "device")} · ${tps(e.tps)}/s` : e.window_size ? `${num(e.window_used)}/${num(e.window_size)} · ${tps(e.tps)}/s` : `${tps(e.tps)}/s`;
      const label = `${e.name}: next hop ${e.kind === "device" ? "device gateway" : e.kind === "5g" ? "5G core (SMSF, IP-SM-GW)" : `${e.host}${e.kind !== "smpp" ? ` (${e.kind})` : ""}`}, ${waiting ? "no device connected" : isDown ? "down" : `${e.active} of ${e.connections} connections up`}, window ${e.window_used} of ${e.window_size}, ${tps(e.tps)} messages per second`;
      nodes.push(node(p, { name: e.name, sub, fill, color: "var(--c-violet)", live: !isDown && !waiting && e.active === e.connections, down: isDown, idle: waiting, sign: 1, small: shownP.length > 5, attrs: this.selectable({ kind: "pool", id: e.name, instance: inst, label: e.name }, label) }));
    });
    const more = [];
    if (esmes.length > MAX) more.push(`<text x="${CX}" y="22" text-anchor="middle" class="note">+ ${esmes.length - MAX} more ESMEs bound</text>`);
    if (els.length > MAX) more.push(`<text x="${CX}" y="598" text-anchor="middle" class="note">+ ${els.length - MAX} more pools</text>`);
    if (!esmes.length) more.push(`<text x="${CX}" y="92" text-anchor="middle" class="note">no ESME bound</text>`);
    if (!els.length) more.push(`<text x="${CX}" y="520" text-anchor="middle" class="note">no next-hop pool</text>`);
    const anyDown = els.some((e) => !idleDevice(e) && (!e.healthy || !e.active));
    return `<svg class="orbit" viewBox="0 0 640 610" role="group" aria-label="go-smsc ${esc(centre)}: ${plural(esmes.length, "ESME")} bound above, ${plural(els.length, "next-hop pool")} below">
<circle class="spin" cx="${CX}" cy="${CY}" r="${TRACK + 16}" fill="none" stroke="var(--c-line)" stroke-dasharray="2 8"/>
<circle cx="${CX}" cy="${CY}" r="150" fill="none" stroke="var(--c-track)"/>
<text x="16" y="24" class="lane">ESMES</text><text x="16" y="596" class="lane">NETWORK ELEMENTS</text>
<g fill="none">${links.join("")}</g>
<circle cx="${CX}" cy="${CY}" r="66" fill="var(--c-panel-solid)" stroke="${anyDown ? "var(--c-warn)" : "var(--c-accent)"}" stroke-width="2"/>
<circle class="pulse" cx="${CX}" cy="${CY}" r="80" fill="none" stroke="var(--c-accent)" stroke-width="1"/>
<text x="${CX}" y="${CY - 4}" text-anchor="middle" fill="var(--c-text)" font-size="18" font-family="var(--f-display)" font-weight="600">go-smsc</text>
<text x="${CX}" y="${CY + 16}" text-anchor="middle" fill="var(--c-text-2)" font-size="12" font-family="var(--f-mono)">${esc(centre)}</text>
<text x="${CX}" y="${CY + 34}" text-anchor="middle" fill="var(--c-text-3)" font-size="11" font-family="var(--f-mono)">${idle ? esc(`${idle} not bound`) : ""}</text>
<g font-family="var(--f-body)">${nodes.join("")}</g>${more.join("")}</svg>`;
  }
}

// ---- queue tower ----

const LAYERS = [
  { key: "ready", label: "ready to send", color: "var(--c-accent)", op: 0.55 },
  { key: "retry", label: "waiting to retry", color: "var(--c-warn)", op: 0.55 },
  { key: "coverage", label: "waiting for coverage", color: "var(--c-violet)", op: 0.6 },
];

/** <idnteq-smsc-queue-tower>: the queue as a glass tower in three layers, with rates in and out. */
class QueueTower extends SmscWidget {
  hist = [];
  render(d) {
    const q = d.queue ?? {};
    const total = (q.ready ?? 0) + (q.retry ?? 0) + (q.coverage ?? 0);
    this.hist.push(total);
    if (this.hist.length > 15) this.hist.shift();
    const first = this.hist[0];
    const trend = this.hist.length < 4 ? "" : total > first * 1.05 + 5 ? "rising" : total < first * 0.95 - 5 ? "falling" : "steady";
    // the tower is the limit when there is one, else it scales with the queue
    const cap = q.limit > 0 ? q.limit : Math.max(100, nice(total * 1.25));
    const top = 20, bottom = 280, hgt = bottom - top;
    let y = bottom;
    const layers = LAYERS.map((l) => {
      const n = q[l.key] ?? 0;
      if (!n) return "";
      const lh = Math.max(3, (n / cap) * hgt);
      const y2 = Math.max(top, y - lh);
      const part = `<path d="M20 ${y2} L20 ${y} A55 12 0 0 0 130 ${y} L130 ${y2} A55 12 0 0 1 20 ${y2} Z" fill="${l.color}" opacity="${l.op}"/>`;
      y = y2;
      return part;
    }).join("");
    const surface = total ? `<ellipse class="pulse" cx="75" cy="${y}" rx="55" ry="12" fill="none" stroke="var(--c-accent-2)"/>` : "";
    const limit = q.limit > 0 ? `<line x1="134" y1="${top}" x2="146" y2="${top}" stroke="var(--c-crit)"/><text x="4" y="${top - 6}" fill="var(--c-crit-2)" font-size="13" font-family="var(--f-mono)">limit ${esc(num(q.limit))}</text>` : `<text x="4" y="${top - 6}" fill="var(--c-text-3)" font-size="13" font-family="var(--f-mono)">scale ${esc(num(cap))}</text>`;
    const rows = LAYERS.map((l) => `<div class="qrow"><span><i style="background:${l.color}"></i>${esc(l.label)}</span><span class="mono">${num(q[l.key] ?? 0)}</span></div>`).join("");
    const tone = trend === "rising" ? "warn" : trend === "falling" ? "ok" : "muted";
    return `<div class="tower">
<svg viewBox="0 -8 150 308" role="img" aria-label="Queue: ${num(total)} messages; ${LAYERS.map((l) => `${num(q[l.key] ?? 0)} ${l.label}`).join(", ")}">
<defs><linearGradient id="glass" x1="0" x2="1"><stop offset="0" stop-color="var(--c-accent)" stop-opacity="0.10"/><stop offset="0.5" stop-color="var(--c-accent)" stop-opacity="0.02"/><stop offset="1" stop-color="var(--c-accent)" stop-opacity="0.12"/></linearGradient></defs>
<path d="M20 ${top} L20 ${bottom} A55 12 0 0 0 130 ${bottom} L130 ${top}" fill="url(#glass)" stroke="var(--c-line-2)"/>
<ellipse cx="75" cy="${top}" rx="55" ry="12" fill="none" stroke="var(--c-line-2)"/>${layers}${surface}${limit}</svg>
<div class="qside">
<span class="sub">Queue · kept in the database</span>
<span class="big">${num(total)}</span>
${rows}
<div class="qrow qfoot"><span class="muted">in ${tps(q.in_rate ?? 0)}/s · out ${tps(q.out_rate ?? 0)}/s</span><span class="${tone}">${trend}</span></div>
<div class="sub">${q.receipts ? `Receipts waiting for their client: ${num(q.receipts)}` : "No receipts waiting"}</div>
</div></div>`;
  }
}

// ---- throttling ----

/** <idnteq-smsc-throttle>: submit rate per ESME against its limit, and what was throttled. */
class Throttle extends SmscWidget {
  render(d) {
    const t = d.throttle ?? {};
    const rows = [...(t.accounts ?? [])].sort((a, b) => (b.max_tps ? b.tps / b.max_tps : 0) - (a.max_tps ? a.tps / a.max_tps : 0) || b.tps - a.tps).slice(0, 8);
    const body = rows.length
      ? `<table><thead><tr><th>ESME</th><th>Rate</th><th style="text-align:right">Per second</th></tr></thead><tbody>${rows.map((a) => {
        const f = a.max_tps ? a.tps / a.max_tps : 0;
        const tone = f >= 0.98 ? "crit" : f >= 0.8 ? "warn" : "";
        return `<tr><td><span ${this.selectable({ kind: "esme", id: a.id, instance: this.getAttribute("instance") || d.instance, label: a.id }, `${a.id}: ${tps(a.tps)} of ${a.max_tps || "no limit"} per second`)}>${esc(a.id)}</span></td>
<td style="width:45%"><div class="bar ${tone}" role="meter" aria-label="${esc(a.id)} rate" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${Math.round(clamp(f) * 100)}"><i style="width:${(clamp(f) * 100).toFixed(1)}%"></i></div></td>
<td class="mono" style="text-align:right">${tps(a.tps)}${a.max_tps ? ` / ${num(a.max_tps)}` : ' <span class="dim">no limit</span>'}</td></tr>`;
      }).join("")}</tbody></table>`
      : nodata("no ESME bound");
    const thr = t.throttled_rate ?? 0;
    return `<div class="stack">
<div class="stats three">
<div class="tile"><div class="stat-l">Ceiling</div><div class="stat-v ${t.ceiling ? "" : "none"}">${t.ceiling ? num(t.ceiling) : "none"}<small>${t.ceiling ? "per s" : ""}</small></div></div>
<div class="tile"><div class="stat-l">Global limit</div><div class="stat-v ${t.global_tps ? "" : "none"}">${t.global_tps ? num(t.global_tps) : "none"}<small>${t.global_tps ? "per s" : ""}</small></div></div>
<div class="tile"><div class="stat-l">Throttled now</div><div class="stat-v ${thr > 0 ? "warn" : "ok"}">${tps(thr)}<small>per s</small></div></div>
</div>${body}
<div class="sub">${num(t.throttled_total ?? 0)} submits throttled since the start. A throttled client gets ESME_RTHROTTLED and sends again.</div></div>`;
  }
}

// ---- delivery paths ----

const PATHS = {
  smpp: "SMPP (SMSC)", map: "MAP (ss7-gateway)", diameter: "Diameter", smsf: "5G SMSF (NAS)", ipsmgw: "5G IP-SM-GW (IMS)",
  smsrouter: "5G SMS Router", "5g": "5G core lookup", device: "Device", none: "Before a path",
};
const GOOD = ["delivered", "forwarded"];
const BAD = ["failed", "unknown_subscriber", "rejected", "throttled"];

/** <idnteq-smsc-paths>: attempts per second on each delivery path, split into delivered, away and failed. */
class Paths extends SmscWidget {
  render(d) {
    const paths = (d.paths ?? []).filter((p) => p.path !== "none");
    if (!paths.length) return nodata("no message has left go-smsc yet");
    const max = nice(Math.max(1, ...paths.map((p) => p.rate)));
    const rows = paths.sort((a, b) => b.rate - a.rate || b.total - a.total).map((p) => {
      const o = p.outcomes ?? {};
      const sum = (keys) => keys.reduce((n, k) => n + (o[k] ?? 0), 0);
      const good = sum(GOOD), away = o.absent_subscriber ?? 0, bad = sum(BAD);
      const seg = (v, c) => (v > 0 ? `<i style="width:${((v / max) * 100).toFixed(1)}%;background:${c}"></i>` : "");
      const label = `${PATHS[p.path] ?? p.path}: ${tps(p.rate)} attempts per second, ${tps(good)} delivered or forwarded, ${tps(away)} handset away, ${tps(bad)} failed; ${num(p.total)} since the start`;
      return `<tr><td><span ${this.selectable({ kind: "path", id: p.path, instance: this.getAttribute("instance") || d.instance, label: PATHS[p.path] ?? p.path }, label)}>${esc(PATHS[p.path] ?? p.path)}</span></td>
<td style="width:48%"><div class="pbar" role="img" aria-label="${esc(label)}">${seg(good, "var(--c-ok)")}${seg(away, "var(--c-warn)")}${seg(bad, "var(--c-crit)")}</div></td>
<td class="mono" style="text-align:right">${tps(p.rate)}/s</td><td class="mono dim" style="text-align:right">${num(p.total)}</td></tr>`;
    }).join("");
    return `<div class="stack"><table><thead><tr><th>Path</th><th>Now</th><th style="text-align:right">Rate</th><th style="text-align:right">Total</th></tr></thead><tbody>${rows}</tbody></table>
<div class="legendrow"><span><i style="background:var(--c-ok)"></i>delivered or forwarded</span><span><i style="background:var(--c-warn)"></i>handset away</span><span><i style="background:var(--c-crit)"></i>failed</span><span class="dim">scale ${num(max)}/s</span></div></div>`;
  }
}

// ---- 5G core ----

/** <idnteq-smsc-core>: the 5G module: NRF registrations, peers answering, deliveries in progress and alert subscriptions. */
class Core extends SmscWidget {
  render(d) {
    const c = d.core;
    if (!c) return nodata("the 5G module is off (GW_5G_SBI_ADDR)");
    const nfs = (c.nfs ?? []).map((n) => {
      const ok = n.registered;
      const known = n.registered || n.last_error || n.since;
      return `<div class="qrow"><span>${esc(n.nf_type)}</span><span class="${ok ? "ok" : known ? "crit" : "muted"}">${ok ? "registered" : known ? "not registered" : "no NRF"}</span></div>`;
    }).join("");
    const fl = c.in_flight ?? {};
    const used = (fl.smsf ?? 0) + (fl.ipsmgw ?? 0) + (fl.smsrouter ?? 0);
    const fill = c.window ? used / c.window : 0;
    return `<div class="stack">
<div class="stats three">
<div class="tile"><div class="stat-l">Peers answering</div><div class="stat-v ${c.peers && !c.peers_up ? "crit" : c.peers_up ? "ok" : "none"}">${num(c.peers_up)}<small>of ${num(c.peers)}</small></div></div>
<div class="tile"><div class="stat-l">In progress</div><div class="stat-v ${fill > 0.9 ? "warn" : ""}">${num(used)}<small>of ${num(c.window)}</small></div></div>
<div class="tile"><div class="stat-l">Waiting for UE</div><div class="stat-v">${num(c.subscriptions)}<small>alerts</small></div></div>
</div>
<div class="bar ${fill > 0.9 ? "warn" : ""}" role="meter" aria-label="5G deliveries in progress" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${Math.round(clamp(fill) * 100)}"><i style="width:${(clamp(fill) * 100).toFixed(1)}%"></i></div>
<div class="qrow"><span class="muted">SMSF ${num(fl.smsf ?? 0)} · IP-SM-GW ${num(fl.ipsmgw ?? 0)} · SMS Router ${num(fl.smsrouter ?? 0)}</span><span class="muted">order ${esc((c.domain_order ?? []).join(" → "))}</span></div>
${nfs}</div>`;
  }
}

// ---- session events ----

const LEVEL = { ok: "ok", warn: "warn", crit: "crit", info: "accent" };

/** <idnteq-smsc-events>: the last session events (binds, unbinds, kicks, pools up and down). */
class Events extends SmscWidget {
  render(d) {
    const ev = (d.events ?? []).slice(0, Number(this.getAttribute("limit")) || 8);
    if (!ev.length) return nodata("no session events since the start");
    return `<ul class="events">${ev.map((e) => `<li><time class="${LEVEL[e.level] ?? "muted"}" datetime="${esc(e.ts)}">${esc(time(e.ts))}</time>${esc(e.text)}</li>`).join("")}</ul>`;
  }
}

// Styles of these widgets, added to the shared widget sheet of each shadow root.
const extra = new CSSStyleSheet();
extra.replaceSync(`
svg.orbit { width: 100%; height: auto; display: block; max-height: 640px; }
.orbit .lane { font: 500 10px var(--f-mono); letter-spacing: 0.12em; fill: var(--c-text-3); }
.orbit .note { font: 11px var(--f-mono); fill: var(--c-text-3); }
.orbit .nd:hover circle:first-child { stroke: var(--c-line-2); }
.orbit .nd[aria-pressed="true"] circle:first-child { stroke: var(--c-accent); filter: drop-shadow(0 0 6px var(--c-accent)); }
.spin { transform-box: fill-box; transform-origin: center; animation: spin 30s linear infinite; }
@keyframes spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .spin { animation: none; } }
.tower { display: flex; gap: 18px; align-items: stretch; }
.tower svg { width: 104px; height: 220px; flex: none; }
.qside { display: flex; flex-direction: column; gap: 8px; min-width: 0; flex: 1; }
.qside .big { font: 600 28px var(--f-display); }
.qrow { display: flex; justify-content: space-between; gap: 8px; font-size: 13px; white-space: nowrap; }
.qrow i { display: inline-block; width: 9px; height: 9px; border-radius: 2px; margin-right: 8px; }
.qfoot { border-top: 1px solid var(--c-line); padding-top: 8px; }
.stats.three { grid-template-columns: repeat(auto-fit, minmax(150px, 1fr)); }
.events li { display: flex; gap: 8px; }
.pbar { display: flex; height: 10px; border-radius: 5px; background: var(--c-track); overflow: hidden; }
.pbar i { display: block; height: 100%; }
.legendrow { display: flex; flex-wrap: wrap; gap: 14px; font-size: 12px; color: var(--c-text-2); }
.legendrow i { display: inline-block; width: 9px; height: 9px; border-radius: 2px; margin-right: 6px; }
`);

function withExtra(cls) {
  return class extends cls {
    constructor() {
      super();
      this.root.adoptedStyleSheets = [...this.root.adoptedStyleSheets, extra];
    }
  };
}

define("idnteq-smsc-orbit", withExtra(Orbit));
define("idnteq-smsc-queue-tower", withExtra(QueueTower));
define("idnteq-smsc-throttle", withExtra(Throttle));
define("idnteq-smsc-events", withExtra(Events));
define("idnteq-smsc-paths", withExtra(Paths));
define("idnteq-smsc-core", withExtra(Core));
