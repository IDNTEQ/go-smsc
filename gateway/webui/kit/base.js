/* IDNTEQ admin kit 1.1.1. Apache License 2.0 (LICENSE). Built from the kit of the IDNTEQ console. */
// ../ui/src/widgets/fmt.ts
/** Escapes text for HTML and SVG markup. */
function esc(v) {
	return String(v ?? "").replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
}
/** Joins markup, dropping false, null and undefined. */
var h = (...parts) => parts.filter(Boolean).join("");
var pct = (x, digits = 0) => x == null ? "–" : `${(x * 100).toFixed(digits)}%`;
function rate(x) {
	if (x == null) return "–";
	if (x >= 100) return x.toFixed(0);
	if (x >= 10) return x.toFixed(1);
	return x.toFixed(2);
}
function gb(b) {
	const g = b / 2 ** 30;
	return `${Number.isInteger(g) || g >= 100 ? Math.round(g) : g.toFixed(1)} GB`;
}
function hhmm(iso) {
	if (!iso) return "";
	const d = new Date(iso);
	return isNaN(d.getTime()) ? "" : d.toLocaleTimeString([], {
		hour: "2-digit",
		minute: "2-digit",
		hour12: false
	});
}
function dur(s) {
	if (s < 60) return `${Math.round(s)} s`;
	if (s < 3600) return `${Math.floor(s / 60)} min`;
	return `${Math.floor(s / 3600)} h ${Math.floor(s % 3600 / 60)} min`;
}
var mmss = (s) => `${Math.floor(s / 60)}:${String(Math.round(s % 60)).padStart(2, "0")}`;
function ago(iso) {
	if (!iso) return "";
	const t = new Date(iso).getTime();
	return isNaN(t) ? "" : dur(Math.max(0, (Date.now() - t) / 1e3)) + " ago";
}
var plural = (n, one, many = one + "s") => `${n} ${n === 1 ? one : many}`;
var clamp01 = (v) => v == null || isNaN(v) ? 0 : Math.max(0, Math.min(1, v));
/** A fill bar, value 0..1. */
function bar(value, label, tone = "") {
	const v = clamp01(value);
	return `<div class="bar ${tone}" role="meter" aria-label="${esc(label)}" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${Math.round(v * 100)}"><i style="width:${(v * 100).toFixed(1)}%"></i></div>`;
}
function legend(items) {
	return `<ul class="legend">${items.map((i) => `<li><i style="background:${i.color}" aria-hidden="true"></i>${esc(i.label)}</li>`).join("")}</ul>`;
}
var TONE = {
	ok: "var(--c-ok)",
	warn: "var(--c-warn)",
	crit: "var(--c-crit)",
	none: "var(--c-text-3)",
	"": "var(--c-accent)"
};
/** Ring gauge with the value in the middle. */
function ring(value, text, label, tone = "", size = 110) {
	const r = 48, c = 2 * Math.PI * r, v = clamp01(value);
	return `<svg class="ring" viewBox="0 0 120 120" width="${size}" height="${size}" role="img" aria-label="${esc(label)}">
<circle cx="60" cy="60" r="${r}" fill="none" stroke="var(--c-track)" stroke-width="12"/>
<circle cx="60" cy="60" r="${r}" fill="none" stroke="${TONE[tone] ?? TONE[""]}" stroke-width="12" stroke-linecap="round" stroke-dasharray="${(v * c).toFixed(1)} ${c.toFixed(1)}" transform="rotate(-90 60 60)"/>
<text x="60" y="67" text-anchor="middle" fill="var(--c-text)" font-size="22" font-family="var(--f-display)">${esc(text)}</text></svg>`;
}
var nodata = (text = "no data") => `<span class="nodata">${esc(text)}</span>`;
// ../ui/src/widgets/widget.css?inline
var widget_default = "/* Copyright (c) 2026 IDNTEQ. Licensed under the Apache License, Version 2.0 (kit/LICENSE): part of\n * the admin kit, which products vendor.\n * Shadow-root styles shared by every widget. Only the shared tokens (lab-tokens.css) are used:\n * custom properties inherit into the shadow root, so a widget takes the host page's theme. */\n:host { display: block; min-width: 0; color: var(--c-text); font: 400 var(--fs-body)/1.5 var(--f-body); }\n:host([hidden]) { display: none; }\n:host([stale]) { opacity: 0.55; transition: opacity 400ms; }\n*, *::before, *::after { box-sizing: border-box; }\na { color: var(--c-accent); text-decoration: none; }\na:hover { color: var(--c-accent-2); }\n:focus-visible { outline: none; box-shadow: var(--focus-ring); border-radius: 6px; }\nsvg :focus-visible { outline: 2px solid var(--c-accent); outline-offset: 3px; box-shadow: none; }\n[role=\"button\"] { cursor: pointer; }\n.mono { font-family: var(--f-mono); }\n.muted { color: var(--c-text-2); } .dim { color: var(--c-text-3); }\n.ok { color: var(--c-ok); } .warn { color: var(--c-warn); } .crit { color: var(--c-crit-2); } .accent { color: var(--c-accent); }\n.sub { font-size: var(--fs-small); color: var(--c-text-2); }\n.label { font: 500 var(--fs-tiny) var(--f-mono); letter-spacing: 0.08em; color: var(--c-text-3); text-transform: uppercase; }\n.nodata { color: var(--c-text-3); font: var(--fs-small) var(--f-mono); }\n.alert { margin: 0; border: 1px solid var(--c-warn); color: var(--c-warn); background: var(--c-warn-bg); border-radius: var(--r-tile); padding: 8px 12px; font-size: var(--fs-small); }\n.stack { display: flex; flex-direction: column; gap: 14px; }\n.row { display: flex; justify-content: space-between; gap: 12px; flex-wrap: wrap; align-items: baseline; }\n\n/* tiles and stats */\n.tile { border: 1px solid var(--c-line); border-radius: var(--r-tile); padding: 10px 14px; background: var(--c-well); min-width: 0; display: block; color: inherit; }\na.tile:hover { border-color: var(--c-line-2); color: inherit; }\n.tile.crit-line { border-color: var(--c-crit); }\n.stats { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: var(--s-3); }\n@media (max-width: 760px) { .stats { grid-template-columns: repeat(2, minmax(0, 1fr)); } }\n.stat-l { font-size: var(--fs-small); color: var(--c-text-2); }\n.stat-v { font: 600 var(--fs-stat)/1.25 var(--f-display); color: var(--c-accent); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }\n.stat-v small { font: 400 14px var(--f-body); color: var(--c-text-2); margin-left: 4px; }\n.stat-v.ok { color: var(--c-ok); } .stat-v.warn { color: var(--c-warn); } .stat-v.crit { color: var(--c-crit); } .stat-v.none { color: var(--c-text-3); }\n\n/* bars, legends */\n.bar { height: 8px; border-radius: 4px; background: var(--c-track); overflow: hidden; min-width: 40px; }\n.bar > i { display: block; height: 100%; border-radius: 4px; background: var(--c-accent); transition: width 600ms ease; }\n.bar.warn > i { background: var(--c-warn); } .bar.crit > i { background: var(--c-crit); } .bar.ok > i { background: var(--c-ok); }\n.legend { display: flex; flex-wrap: wrap; gap: 4px 14px; margin: 0; padding: 0; list-style: none; font: var(--fs-small) var(--f-mono); color: var(--c-text-2); }\n.legend i { display: inline-block; width: 9px; height: 9px; border-radius: 2px; margin-right: 6px; }\n\n/* tables and lists */\ntable { width: 100%; border-collapse: collapse; font-size: var(--fs-body); }\nth { text-align: left; font: 500 var(--fs-tiny) var(--f-mono); letter-spacing: 0.08em; color: var(--c-text-3); text-transform: uppercase; padding: 0 12px 6px 0; }\ntd { padding: 5px 12px 5px 0; vertical-align: middle; }\ntr.warn td { color: var(--c-warn); } tr.dim td { color: var(--c-text-3); }\ntd .linkish { color: var(--c-accent); }\n.events { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 4px; font: var(--fs-small)/1.45 var(--f-mono); color: var(--c-text-2); }\n.events time { margin-right: 8px; }\ndl.kv { margin: 0; display: grid; grid-template-columns: max-content 1fr; gap: 3px 10px; font-size: 12.5px; }\ndl.kv dt { color: var(--c-text-3); } dl.kv dd { margin: 0; color: var(--c-text-2); }\n\n/* motion */\n.flow { stroke-dasharray: 3 11; animation: flow var(--t-flow) linear infinite; }\n.flow-slow { stroke-dasharray: 2 16; animation: flow var(--t-flow-slow) linear infinite; }\n@keyframes flow { to { stroke-dashoffset: -56; } }\n.pulse { animation: pulse var(--t-pulse) ease-in-out infinite; }\n@keyframes pulse { 0%, 100% { opacity: 0.35; } 50% { opacity: 1; } }\n.beat { stroke-dasharray: 1; stroke-dashoffset: 1; animation: beat 2.4s ease-in-out infinite; }\n@keyframes beat { 0% { stroke-dashoffset: 1; opacity: 0.35; } 45% { stroke-dashoffset: 0; opacity: 1; } 100% { stroke-dashoffset: -1; opacity: 0.35; } }\n@media (prefers-reduced-motion: reduce) {\n  .flow, .flow-slow, .pulse, .beat { animation: none !important; }\n  .beat { stroke-dashoffset: 0; }\n  .bar > i { transition: none; }\n}\n\n/* overview map */\nsvg.topo, svg.sankey { width: 100%; height: auto; display: block; }\n.topo .node:hover .ring-o { stroke-width: 3; }\n.topo .node[aria-pressed=\"true\"] .ring-o { filter: drop-shadow(0 0 6px var(--c-accent)); stroke-width: 3; }\n.sankey .lane:hover rect.box { stroke: var(--c-accent); }\n\n/* ops: suites */\n.suites { display: grid; grid-template-columns: repeat(6, minmax(0, 1fr)); gap: 10px; }\n@media (max-width: 1300px) { .suites { grid-template-columns: repeat(4, minmax(0, 1fr)); } }\n@media (max-width: 760px) { .suites { grid-template-columns: repeat(2, minmax(0, 1fr)); } }\n.suite { display: flex; flex-direction: column; gap: 8px; }\n.suite-h { display: flex; justify-content: space-between; gap: 6px; }\n.suite-h span:last-child { font: var(--fs-tiny) var(--f-mono); color: var(--c-text-2); }\n.ticks { display: flex; gap: 3px; }\n.ticks i { flex: 1; height: 16px; border-radius: 3px; background: var(--c-track); }\n.ticks i.pass { background: var(--c-ok); } .ticks i.fail { background: var(--c-crit); } .ticks i.running { background: var(--c-accent); }\n\n/* ops: lock */\n.lockrow { display: flex; align-items: center; gap: 10px; }\n.lockrow .who { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }\n.lockrow .t { font-family: var(--f-mono); white-space: nowrap; }\n.lamp { width: 10px; height: 10px; border-radius: 50%; flex: none; background: var(--c-accent); }\n.lamp.hollow { background: none; border: 1px solid var(--c-text-2); }\n\n/* ops: release train */\n.train { display: grid; grid-template-columns: 110px minmax(0, 1fr) 70px; gap: 8px; align-items: center; }\n.steps { display: flex; align-items: center; gap: 4px; }\n.st { width: 10px; height: 10px; border-radius: 50%; border: 1px solid var(--c-line-2); background: var(--c-track); flex: none; }\n.st.done { background: var(--c-ok); border-color: var(--c-ok); }\n.st.partial, .st.running { background: var(--c-warn); border-color: var(--c-warn); }\n.st.pending { border-color: var(--c-warn); }\n.st.failed { background: var(--c-crit); border-color: var(--c-crit); }\n.st.unknown { border-style: dashed; }\n.steps .ln { flex: 1; height: 1px; background: var(--c-line-2); }\n.train-big { display: grid; grid-template-columns: 140px repeat(4, minmax(0, 1fr)); }\n.train-big [role=\"columnheader\"], .train-big [role=\"rowheader\"], .train-big [role=\"cell\"] { padding: 12px 10px; border-bottom: 1px solid var(--c-line); min-width: 0; }\n.train-big [role=\"columnheader\"] { padding-bottom: 8px; }\n.train-big .stp { display: flex; flex-direction: column; gap: 4px; position: relative; }\n.train-big .stp::before { content: \"\"; position: absolute; left: calc(-100% + 18px); right: calc(100% - 18px); top: 19px; height: 2px; background: var(--c-line-2); }\n.train-big .stp.after-done::before { background: var(--c-ok-line); }\n.train-big [role=\"rowheader\"] + .stp::before { display: none; }\n.train-big .stp .st { width: 16px; height: 16px; position: relative; z-index: 1; }\n\n/* ops: heartbeat wall */\n.hb { display: flex; flex-direction: column; gap: var(--s-4); }\n.hb-group { display: grid; grid-template-columns: repeat(auto-fill, minmax(168px, 1fr)); gap: 6px; }\n.hb-tile { border: 1px solid var(--c-line); border-radius: var(--r-tile); background: var(--c-well); padding: 7px 10px; display: grid; grid-template-columns: minmax(0, 1fr) 48px; align-items: center; column-gap: 8px; min-width: 0; }\n.hb-tile .s { grid-column: 1 / -1; font-size: 10px; }\n.hb-tile.down { border-color: var(--c-crit); background: var(--c-crit-bg); }\n.hb-tile .n { font: var(--fs-tiny) var(--f-mono); color: var(--c-text-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }\n.hb-tile svg { width: 48px; height: 15px; display: block; }\n.scroll { overflow-x: auto; }\n.scroll > table { min-width: 560px; }\n@media (max-width: 760px) {\n  :host(idnteq-chain-sankey), :host(idnteq-overview-map) { overflow-x: auto; }\n  svg.sankey, svg.topo { min-width: 680px; }\n}\n";
// ../ui/src/widgets/base.ts
/** Without a word from the server for this long, the data counts as stale (servers send at least every 10 s). */
var STALE_MS = 25e3;
var SSEFeed = class {
	url;
	state = {
		data: null,
		status: "connecting",
		heard: null
	};
	subs = /* @__PURE__ */ new Set();
	es = null;
	retry;
	linger;
	watch;
	backoff = 3e3;
	constructor(url) {
		this.url = url;
	}
	subscribe(fn) {
		this.subs.add(fn);
		clearTimeout(this.linger);
		if (!this.es && !document.hidden) this.open();
		fn(this.state);
		return () => {
			this.subs.delete(fn);
			if (!this.subs.size) this.linger = setTimeout(() => this.close(), 2e3);
		};
	}
	set(p) {
		const next = {
			...this.state,
			...p
		};
		if (next.data === this.state.data && next.status === this.state.status && next.heard === this.state.heard) return;
		this.state = next;
		for (const fn of this.subs) fn(next);
	}
	open() {
		clearTimeout(this.retry);
		this.es?.close();
		this.set({ status: this.state.heard ? "stale" : "connecting" });
		const es = new EventSource(this.url);
		this.es = es;
		const onData = (e) => {
			try {
				const data = JSON.parse(e.data);
				this.backoff = 3e3;
				this.set({
					data,
					status: "live",
					heard: Date.now()
				});
			} catch {}
		};
		es.addEventListener("snapshot", onData);
		es.addEventListener("message", onData);
		es.addEventListener("alive", () => this.set({
			status: "live",
			heard: Date.now()
		}));
		es.onerror = () => {
			this.set({ status: this.state.heard ? "stale" : "offline" });
			if (es.readyState === EventSource.CLOSED && this.es === es) {
				this.retry = setTimeout(() => this.open(), this.backoff);
				this.backoff = Math.min(this.backoff * 2, 6e4);
			}
		};
		clearInterval(this.watch);
		this.watch = setInterval(() => {
			if (this.state.heard && Date.now() - this.state.heard > 25e3 && this.state.status === "live") this.set({ status: "stale" });
		}, 2e3);
	}
	close() {
		clearTimeout(this.retry);
		clearInterval(this.watch);
		this.es?.close();
		this.es = null;
	}
	/** Pauses while the page is hidden. */
	visibility(hidden) {
		if (hidden) this.close();
		else if (this.subs.size && !this.es) this.open();
	}
};
/** The page-wide feed registry: the first module to load installs it, later copies reuse it. */
function registry() {
	if (!globalThis.idnteq?.feed) {
		const feeds = /* @__PURE__ */ new Map();
		document.addEventListener("visibilitychange", () => feeds.forEach((f) => f.visibility(document.hidden)));
		globalThis.idnteq = {
			...globalThis.idnteq,
			feed(url) {
				const abs = new URL(url, location.href).href;
				let f = feeds.get(abs);
				if (!f) feeds.set(abs, f = new SSEFeed(abs));
				return f;
			}
		};
	}
	return globalThis.idnteq;
}
var sheet = null;
function widgetSheet() {
	if (!sheet) {
		sheet = new CSSStyleSheet();
		sheet.replaceSync(widget_default);
	}
	return sheet;
}
/**
* A dashboard widget. Subclasses set `path` (the data URL relative to `base`) and implement
* render(). Markup is rebuilt on every snapshot; an element with `data-k` keeps focus across
* updates, and an element with `data-select` (JSON of a Selection) is clickable and keyboard
* operable and dispatches "idnteq-select".
*/
var IdnteqWidget = class extends HTMLElement {
	static observedAttributes = [
		"base",
		"instance",
		"src",
		"selected",
		"view"
	];
	/** Markup while there is no data yet. */
	empty(state) {
		return `<span class="nodata">${state.status === "offline" ? "not reachable" : "loading"}</span>`;
	}
	root;
	state = {
		data: null,
		status: "connecting",
		heard: null
	};
	unsub;
	feedUrl = "";
	constructor() {
		super();
		this.root = this.attachShadow({ mode: "open" });
		this.root.adoptedStyleSheets = [widgetSheet()];
		this.root.addEventListener("click", (e) => this.pick(e));
		this.root.addEventListener("keydown", (e) => {
			const k = e.key;
			if (k === "Enter" || k === " ") this.pick(e);
		});
	}
	/** URL of the data feed: `src`, or `path` under `base`. */
	url() {
		const src = this.getAttribute("src");
		if (src) return src;
		let base = this.getAttribute("base") ?? "/";
		if (!base.endsWith("/")) base += "/";
		return base + this.path;
	}
	connectedCallback() {
		this.subscribe();
	}
	disconnectedCallback() {
		this.unsub?.();
		this.unsub = void 0;
	}
	attributeChangedCallback(name) {
		if (!this.isConnected) return;
		if (name === "base" || name === "src") this.subscribe();
		else this.update();
	}
	subscribe() {
		const url = this.url();
		if (url === this.feedUrl && this.unsub) return;
		this.unsub?.();
		this.feedUrl = url;
		let held = this.state.data;
		this.unsub = registry().feed(url).subscribe((s) => {
			if (s.data) held = null;
			else if (held) s = {
				...s,
				data: held
			};
			const changed = s.data !== this.state.data;
			this.state = s;
			this.toggleAttribute("stale", s.status === "stale" || s.status === "offline");
			if (changed || !s.data) this.update();
		});
	}
	/** Rebuilds the markup, keeping focus on the element with the same data-k. */
	update() {
		const key = this.root.activeElement?.dataset?.k;
		const d = this.state.data;
		this.root.innerHTML = d ? this.render(d) : this.empty(this.state);
		if (key) this.root.querySelector(`[data-k="${CSS.escape(key)}"]`)?.focus({ preventScroll: true });
	}
	pick(e) {
		const el = e.target.closest?.("[data-select]");
		if (!el || !this.root.contains(el)) return;
		e.preventDefault();
		const sel = JSON.parse(el.dataset.select);
		const key = `${sel.kind}:${sel.stage ?? ""}:${sel.id}`;
		const on = this.getAttribute("selected") !== key;
		if (on) this.setAttribute("selected", key);
		else this.removeAttribute("selected");
		this.dispatchEvent(new CustomEvent("idnteq-select", {
			bubbles: true,
			composed: true,
			detail: on ? sel : {
				kind: sel.kind,
				id: null
			}
		}));
	}
	/** The current selection key ("kind:stage:id"), for aria-pressed. */
	isSelected(kind, id, stage = "") {
		return this.getAttribute("selected") === `${kind}:${stage}:${id}`;
	}
	/** Attributes of a clickable element. */
	selectable(sel, label) {
		const k = `${sel.kind}:${sel.stage ?? ""}:${sel.id}`;
		const json = JSON.stringify(sel).replace(/&/g, "&amp;").replace(/'/g, "&#39;");
		return `tabindex="0" role="button" data-k="${k.replace(/"/g, "&quot;")}" data-select='${json}' aria-pressed="${this.isSelected(sel.kind, sel.id ?? "", sel.stage)}" aria-label="${label.replace(/&/g, "&amp;").replace(/"/g, "&quot;")}"`;
	}
};
/**
* The members of a widget class that clash with its attributes. A host page that renders
* with a framework (Preact in the console) passes `instance="…"` as the property
* `el.instance` when the element has a member of that name: a method or a read-only getter
* named after an attribute is then overwritten or throws, and the attribute never arrives.
* A property with a setter is fine.
*/
function attributeClashes(cls) {
	const attrs = cls.observedAttributes ?? [];
	const out = [];
	for (const a of attrs) {
		const prop = a.replace(/-([a-z])/g, (_, c) => c.toUpperCase());
		for (let p = cls.prototype; p && p !== HTMLElement.prototype; p = Object.getPrototypeOf(p)) {
			const d = Object.getOwnPropertyDescriptor(p, prop);
			if (!d) continue;
			if (!d.set) out.push(prop);
			break;
		}
	}
	return out;
}
/**
* Registers a widget once, so two copies of a module never clash. Refuses a class with a
* method or a read-only getter named after one of its attributes (attributeClashes).
*/
function define(tag, cls) {
	const bad = attributeClashes(cls);
	if (bad.length) throw new Error(`${tag}: ${bad.join(", ")} names an attribute the host page sets; give the member another name`);
	if (!customElements.get(tag)) customElements.define(tag, cls);
}
export { plural as _, ago as a, dur as c, h as d, hhmm as f, pct as g, nodata as h, registry as i, esc as l, mmss as m, STALE_MS as n, bar as o, legend as p, define as r, clamp01 as s, IdnteqWidget as t, gb as u, rate as v, ring as y };
