/* IDNTEQ admin kit 1.1.1. Apache License 2.0 (LICENSE). Built from the kit of the IDNTEQ console. */
import { _ as plural, a as ago, c as dur, f as hhmm, g as pct, i as registry, l as esc, v as rate } from "./base.js";
// src/dom.ts
function isProps(v) {
	return typeof v === "object" && v !== null && !(v instanceof Node) && !Array.isArray(v);
}
/** Appends children, flattening arrays and skipping null, undefined and booleans. */
function append(parent, ...children) {
	for (const c of children) {
		if (c == null || c === false || c === true) continue;
		if (Array.isArray(c)) append(parent, ...c);
		else parent.appendChild(c instanceof Node ? c : document.createTextNode(String(c)));
	}
}
function h(tag, props, ...children) {
	const el = document.createElement(tag);
	if (isProps(props)) for (const [k, v] of Object.entries(props)) {
		if (v == null || v === false) continue;
		if (k === "class") el.className = Array.isArray(v) ? v.filter(Boolean).join(" ") : String(v);
		else if (k === "style") Object.assign(el.style, v);
		else if (k === "dataset") Object.assign(el.dataset, v);
		else if (k.startsWith("on") && typeof v === "function") el.addEventListener(k.slice(2).toLowerCase(), v);
		else if (k === "value" && "value" in el) el.value = String(v);
		else if (k === "checked" && "checked" in el) el.checked = Boolean(v);
		else el.setAttribute(k, v === true ? "" : String(v));
	}
	else if (props !== void 0) children.unshift(props);
	append(el, ...children);
	return el;
}
/** Replaces the children of parent. */
function mount(parent, ...children) {
	parent.replaceChildren();
	append(parent, ...children);
}
var ids = 0;
/** A page-unique id for label and aria wiring. */
var uid = (p = "kit") => `${p}-${++ids}`;
// src/api.ts
var ApiError = class extends Error {
	status;
	body;
	constructor(status, message, body) {
		super(message);
		this.status = status;
		this.body = body;
	}
};
var onAuth = null;
/** Called on 401 (not signed in) and on 403 answers the handler wants to see. */
function onAuthError(fn) {
	onAuth = fn;
}
/** Resolves a path against the page's base URL. */
var url = (path) => new URL(path, document.baseURI).href;
/**
* Sends a JSON request and returns the parsed answer (undefined for 204). Throws ApiError with
* the server's `error` text, or the HTTP status text.
*/
async function api(path, opts = {}) {
	const headers = { Accept: "application/json" };
	let body;
	if (opts.body !== void 0) {
		headers["Content-Type"] = "application/json";
		body = JSON.stringify(opts.body);
	}
	const res = await fetch(url(path), {
		method: opts.method ?? (body ? "POST" : "GET"),
		headers,
		body,
		credentials: "same-origin",
		signal: opts.signal
	});
	const text = await res.text();
	let data = void 0;
	if (text) try {
		data = JSON.parse(text);
	} catch {
		data = text;
	}
	if (!res.ok) {
		let msg = "";
		if (data && typeof data === "object" && "error" in data) msg = String(data.error);
		else if (typeof data === "string") msg = data.trim();
		msg ||= res.statusText || `HTTP ${res.status}`;
		const err = new ApiError(res.status, msg, data);
		if (!opts.quiet && (res.status === 401 || res.status === 403) && onAuth) onAuth(err);
		throw err;
	}
	return data;
}
var get = (path, signal) => api(path, { signal });
var post = (path, body = {}) => api(path, {
	method: "POST",
	body
});
var put = (path, body) => api(path, {
	method: "PUT",
	body
});
var del = (path) => api(path, { method: "DELETE" });
// src/parts.ts
/**
* The status vocabulary, one tone each, the same in every product. A word not listed is shown
* without a tone.
*/
var STATUS = {
	delivered: "ok",
	up: "ok",
	bound: "ok",
	enabled: "ok",
	healthy: "ok",
	passed: "ok",
	live: "ok",
	waiting: "warn",
	retry: "warn",
	paused: "warn",
	partial: "warn",
	degraded: "warn",
	stale: "warn",
	failed: "crit",
	down: "crit",
	refused: "crit",
	expired: "crit",
	rejected: "crit",
	unknown: "none",
	disabled: "none",
	"not bound": "none",
	idle: "none"
};
/** A status chip: chip("down"), chip("ok", "3 of 3 up"). */
function chip(status, text, tone) {
	const t = tone ?? STATUS[status.toLowerCase()] ?? ([
		"ok",
		"warn",
		"crit",
		"accent",
		"none"
	].includes(status) ? status : "");
	return h("span", { class: ["kit-chip", t && `is-${t}`] }, h("span", {
		class: "kit-dot",
		"aria-hidden": "true"
	}), text ?? status);
}
/** The LAB or PRODUCTION badge every header shows. */
function badge(mode) {
	const m = mode.toUpperCase();
	return h("span", {
		class: ["kit-badge", m === "PRODUCTION" ? "is-prod" : "is-lab"],
		title: `${m.toLowerCase()} system`
	}, m);
}
/** Page head: kicker, title, one line, actions on the right. */
function pageHead(o) {
	return h("header", { class: "kit-head" }, h("div", { class: "kit-head-text" }, h("div", { class: "kit-kicker" }, o.kicker), h("h1", { class: "kit-title" }, o.title), o.lede ? h("p", { class: "kit-lede" }, o.lede) : null), o.actions ? h("div", { class: "kit-head-actions" }, o.actions) : null);
}
/** A panel: optional title row with actions, then the content. */
function panel(o, ...children) {
	const head = o.title || o.actions ? h("div", { class: "kit-panel-head" }, o.title ? h("h2", { class: "kit-panel-title" }, o.title) : h("span"), o.actions ? h("div", { class: "kit-toolbar" }, o.actions) : null) : null;
	return h("section", {
		class: ["kit-panel", o.class],
		"aria-label": o.label ?? o.title
	}, head, ...children);
}
/** A row of stat tiles. */
function stats(items) {
	return h("div", { class: "kit-stats" }, items.map((s) => h("div", { class: "kit-stat" }, h("div", { class: "kit-stat-l" }, s.label), h("div", { class: ["kit-stat-v", s.tone && `is-${s.tone}`] }, s.value, s.unit ? h("small", s.unit) : null), s.sub ? h("div", { class: "kit-stat-sub" }, s.sub) : null)));
}
function button(label, onClick, o = {}) {
	return h("button", {
		type: o.type ?? "button",
		class: [
			"kit-btn",
			o.tone && `is-${o.tone}`,
			o.small && "is-small"
		],
		disabled: o.disabled,
		title: o.title,
		onClick
	}, label);
}
/** A row of controls. */
var toolbar = (...children) => h("div", { class: "kit-toolbar" }, ...children);
/** Label and value pairs. */
function kv(pairs) {
	return h("dl", { class: "kit-kv" }, pairs.map(([k, v]) => [h("dt", k), h("dd", v == null || v === "" ? h("span", { class: "kit-dim" }, "–") : v)]));
}
/** What a list shows when it has nothing, with an optional action. */
function empty(text, action) {
	return h("div", { class: "kit-empty" }, h("p", text), action);
}
/** An error or warning box. */
function alertBox(err, tone = "crit") {
	const text = err instanceof Error ? err.message : String(err);
	return h("p", {
		class: ["kit-alert", `is-${tone}`],
		role: "alert"
	}, text);
}
/** "loading" while a page waits for data. */
var loading = (text = "loading") => h("p", {
	class: "kit-loading",
	role: "status"
}, text);
/** A small monospace value. */
var mono = (v) => h("span", { class: "kit-mono" }, v);
/** Secondary text. */
var dim = (v) => h("span", { class: "kit-dim" }, v);
/** Tabs that switch between views; the chosen one is kept by the caller. */
function tabs(views, value, onChange) {
	const list = h("div", {
		class: "kit-tabs",
		role: "tablist"
	});
	views.forEach((v, i) => {
		const b = h("button", {
			type: "button",
			role: "tab",
			class: "kit-tab",
			"aria-selected": String(v.id === value),
			tabindex: v.id === value ? "0" : "-1",
			onClick: () => onChange(v.id)
		}, v.label);
		b.addEventListener("keydown", (e) => {
			const d = e.key === "ArrowRight" ? 1 : e.key === "ArrowLeft" ? -1 : 0;
			if (!d) return;
			e.preventDefault();
			onChange(views[(i + d + views.length) % views.length].id);
		});
		list.append(b);
	});
	return list;
}
// src/table.ts
var value = (row, key) => row[key];
function table(o) {
	if (!o.rows.length) return empty(o.empty ?? "Nothing here yet.");
	let sortKey = o.sortBy?.replace(/^-/, "") ?? "";
	let desc = o.sortBy?.startsWith("-") ?? false;
	const wrap = h("div", { class: "kit-table-wrap" });
	const draw = () => {
		const col = o.columns.find((c) => c.key === sortKey && c.sort);
		let rows = o.rows;
		if (col) {
			const f = typeof col.sort === "function" ? col.sort : (r) => value(r, col.key);
			rows = [...rows].sort((a, b) => {
				const x = f(a), y = f(b);
				const c = typeof x === "number" && typeof y === "number" ? x - y : String(x ?? "").localeCompare(String(y ?? ""), void 0, { numeric: true });
				return desc ? -c : c;
			});
		}
		const head = h("tr", o.columns.map((c) => {
			const cls = [c.align === "right" && "is-right", c.wide && "is-wide"];
			if (!c.sort) return h("th", {
				scope: "col",
				class: cls
			}, c.label);
			const on = c.key === sortKey;
			return h("th", {
				scope: "col",
				class: cls,
				"aria-sort": on ? desc ? "descending" : "ascending" : "none"
			}, h("button", {
				type: "button",
				class: "kit-sort",
				onClick: () => {
					desc = on ? !desc : false;
					sortKey = c.key;
					draw();
				}
			}, c.label, h("span", { "aria-hidden": "true" }, on ? desc ? " ↓" : " ↑" : "")));
		}), o.actions ? h("th", {
			scope: "col",
			class: "is-right"
		}, h("span", { class: "kit-sr" }, "Actions")) : null);
		const body = rows.map((r) => h("tr", o.columns.map((c, i) => {
			let v = c.render ? c.render(r) : value(r, c.key);
			if (v == null || v === "") v = h("span", { class: "kit-dim" }, "–");
			if (i === 0 && o.href) v = h("a", { href: o.href(r) }, v);
			return h(i === 0 ? "th" : "td", {
				scope: i === 0 ? "row" : void 0,
				class: [
					c.align === "right" && "is-right",
					c.mono && "kit-mono",
					c.wide && "is-wide"
				]
			}, v);
		}), o.actions ? h("td", { class: "is-right kit-row-actions" }, o.actions(r)) : null));
		wrap.replaceChildren(h("table", {
			class: "kit-table",
			"aria-label": o.label
		}, h("thead", head), h("tbody", body)));
	};
	draw();
	return wrap;
}
// src/form.ts
function control(f, id, v) {
	const common = {
		id,
		name: f.name,
		required: f.required,
		readonly: f.readonly,
		placeholder: f.placeholder,
		autocomplete: f.autocomplete,
		"aria-describedby": f.help ? `${id}-h` : void 0
	};
	switch (f.type) {
		case "select": return h("select", {
			...common,
			class: "kit-input"
		}, (f.options ?? []).map((o) => {
			const val = typeof o === "string" ? o : o.value;
			return h("option", {
				value: val,
				selected: String(v ?? "") === val
			}, typeof o === "string" ? o : o.label);
		}));
		case "checkbox": return h("input", {
			...common,
			type: "checkbox",
			class: "kit-check",
			checked: Boolean(v)
		});
		case "textarea":
		case "list": return h("textarea", {
			...common,
			class: "kit-input",
			rows: f.type === "list" ? 3 : 4
		}, Array.isArray(v) ? v.join("\n") : v == null ? "" : String(v));
		default: return h("input", {
			...common,
			type: f.type ?? "text",
			class: "kit-input",
			value: v == null ? "" : String(v),
			min: f.min,
			max: f.max,
			step: f.step ?? (f.type === "number" ? "any" : void 0)
		});
	}
}
function fieldRow(f, v) {
	const id = uid("f");
	const c = control(f, id, v);
	const help = f.help ? h("small", {
		id: `${id}-h`,
		class: "kit-help"
	}, f.help) : null;
	if (f.type === "checkbox") return h("div", { class: [
		"kit-field",
		"is-check",
		f.full && "is-full"
	] }, h("label", { for: id }, c, " ", f.label), help);
	return h("div", { class: ["kit-field", (f.full || f.type === "textarea" || f.type === "list") && "is-full"] }, h("label", { for: id }, f.label, f.required ? h("span", {
		class: "kit-req",
		"aria-hidden": "true"
	}, " *") : null), c, help);
}
/** Reads the typed values of the fields from a form. */
function readForm(form, fields) {
	const out = {};
	for (const f of fields) {
		const el = form.elements.namedItem(f.name);
		if (!el) continue;
		if (f.type === "checkbox") out[f.name] = el.checked;
		else if (f.type === "number") out[f.name] = el.value.trim() === "" ? null : Number(el.value);
		else if (f.type === "list") out[f.name] = el.value.split(/[\n,]/).map((s) => s.trim()).filter(Boolean);
		else out[f.name] = el.value;
	}
	return out;
}
/** Builds a form. The submit button shows that it is busy; an error thrown by onSubmit is shown above the buttons. */
function form(o) {
	const sections = o.sections ?? [{ fields: o.fields ?? [] }];
	const all = sections.flatMap((s) => s.fields);
	const vals = o.values ?? {};
	const err = h("div", { class: "kit-form-err" });
	const submit = button(o.submit, void 0, {
		type: "submit",
		tone: o.danger ? "danger" : "primary"
	});
	const el = h("form", {
		class: "kit-form",
		novalidate: false
	}, sections.map((s) => {
		const grid = h("div", { class: "kit-grid" }, s.fields.map((f) => fieldRow(f, vals[f.name])));
		return s.title ? h("fieldset", { class: "kit-fieldset" }, h("legend", s.title), grid) : grid;
	}), err, h("div", { class: "kit-form-actions" }, o.cancel ? button("Cancel", o.cancel, { tone: "ghost" }) : null, submit));
	el.addEventListener("submit", async (e) => {
		e.preventDefault();
		err.replaceChildren();
		submit.disabled = true;
		submit.setAttribute("aria-busy", "true");
		try {
			await o.onSubmit(readForm(el, all));
		} catch (x) {
			err.replaceChildren(alertBox(x));
		} finally {
			submit.disabled = false;
			submit.removeAttribute("aria-busy");
		}
	});
	return el;
}
/** One labelled control outside a form (filters, search). */
function inputRow(label, control, extra) {
	const id = control.id || uid("i");
	control.id = id;
	return h("div", { class: "kit-field is-inline" }, h("label", { for: id }, label), control, extra);
}
// src/dialog.ts
function dialog(o) {
	const tid = uid("dlg");
	const el = h("dialog", {
		class: ["kit-dialog", o.wide && "is-wide"],
		"aria-labelledby": tid
	}, h("div", { class: "kit-dialog-head" }, h("h2", {
		id: tid,
		class: "kit-dialog-title"
	}, o.title), h("button", {
		type: "button",
		class: "kit-x",
		"aria-label": "Close",
		onClick: () => close()
	}, "×")), h("div", { class: "kit-dialog-body" }, o.body), o.actions ? h("div", { class: "kit-form-actions" }, o.actions) : null);
	let closed = false;
	const close = () => {
		if (closed) return;
		closed = true;
		el.close();
		el.remove();
		o.onClose?.();
	};
	el.addEventListener("close", close);
	el.addEventListener("click", (e) => {
		if (e.target === el) close();
	});
	document.body.append(el);
	el.showModal();
	return {
		el,
		close
	};
}
/** Asks before an action; resolves true when confirmed. */
function confirm(o) {
	return new Promise((resolve) => {
		let ok = false;
		const d = dialog({
			title: o.title,
			body: h("p", { class: "kit-dialog-text" }, o.text),
			actions: [button("Cancel", () => d.close(), { tone: "ghost" }), button(o.confirm, () => {
				ok = true;
				d.close();
			}, { tone: o.danger ? "danger" : "primary" })],
			onClose: () => resolve(ok)
		});
	});
}
/** A form in a dialog. Resolves with onSubmit's result, or null when cancelled. */
function formDialog(o) {
	return new Promise((resolve) => {
		let result = null;
		const f = form({
			fields: o.fields,
			sections: o.sections,
			values: o.values,
			submit: o.submit,
			danger: o.danger,
			cancel: () => d.close(),
			onSubmit: async (v) => {
				result = await o.onSubmit(v);
				if (result === void 0) result = true;
				d.close();
			}
		});
		const d = dialog({
			title: o.title,
			body: [o.intro ? h("div", { class: "kit-dialog-text" }, o.intro) : null, f],
			wide: o.wide,
			onClose: () => resolve(result)
		});
		f.querySelector("input:not([readonly]),select,textarea")?.focus();
	});
}
var region = null;
/** A short message at the bottom of the screen, read out by screen readers. */
function toast(text, tone = "ok", ms = 4e3) {
	if (!region || !region.isConnected) {
		region = h("div", {
			class: "kit-toasts",
			role: "status",
			"aria-live": "polite"
		});
		document.body.append(region);
	}
	const t = h("div", { class: ["kit-toast", `is-${tone}`] }, text);
	region.append(t);
	setTimeout(() => t.remove(), tone === "crit" ? ms * 2 : ms);
}
// src/shell.ts
var ROLES = [
	"viewer",
	"operator",
	"admin"
];
var RANK = {
	viewer: 1,
	operator: 2,
	admin: 3
};
/** Whether role `have` may do what needs role `need`. */
var can = (have, need) => (RANK[have] ?? 0) >= (RANK[need] ?? 9);
/** Whether the page is shown inside the console: the product set data-embed="1" on <html> (it saw the console's header), or ?embed=1. */
function embedded() {
	return document.documentElement.dataset.embed === "1" || new URLSearchParams(location.search).get("embed") === "1";
}
/** The base path of the product's pages (from <base>), with a trailing slash. */
var basePath = () => new URL(document.baseURI).pathname.replace(/[^/]*$/, "");
/** The current path under the base, without a leading slash, as it is in the address (percent-encoded). */
function currentPath() {
	const base = basePath();
	const p = location.pathname;
	return p.startsWith(base) ? p.slice(base.length) : "";
}
/** Goes to a path under the base ("accounts/ota1"), keeping ?embed=1 when it is in the address. */
function navigate(path, replace = false) {
	const u = new URL(path, document.baseURI);
	if (new URLSearchParams(location.search).get("embed") === "1" && !u.searchParams.has("embed")) u.searchParams.set("embed", "1");
	if (u.href === location.href) return;
	history[replace ? "replaceState" : "pushState"](null, "", u.href);
	dispatchEvent(new PopStateEvent("popstate"));
}
/** Path of the page for a link (adds ?embed=1 when the page is embedded through the URL). */
function href(path) {
	return new URLSearchParams(location.search).get("embed") === "1" ? path + (path.includes("?") ? "&" : "?") + "embed=1" : path;
}
/** The segments of a path, each decoded once; null when one is not valid percent-encoding. */
function decodeSegments(path) {
	try {
		return path ? path.split("/").map(decodeURIComponent) : [];
	} catch {
		return null;
	}
}
function startShell(o) {
	const emb = embedded();
	document.documentElement.classList.add("kit");
	const main = h("main", {
		id: "kit-main",
		class: ["kit-main", emb && "is-embedded"],
		tabindex: "-1"
	});
	const links = /* @__PURE__ */ new Map();
	const visible = o.nav.filter((n) => !n.role || can(o.user.role, n.role));
	const mode = o.mode ? badge(o.mode) : null;
	if (emb) mount(document.body, mode ? h("div", { class: "kit-embed-mode" }, mode) : null, main);
	else {
		const nav = h("ul", { class: "kit-nav" }, visible.map((n) => {
			const a = h("a", { href: href(n.path || "./") }, n.label);
			links.set(n.path, a);
			return h("li", a);
		}));
		const out = o.onSignOut ? h("button", {
			type: "button",
			class: "kit-linkbtn",
			onClick: async () => {
				await o.onSignOut();
			}
		}, "Sign out") : null;
		mount(document.body, h("a", {
			class: "kit-skip",
			href: "#kit-main",
			onClick: (e) => {
				e.preventDefault();
				main.focus();
			}
		}, "Skip to content"), h("div", { class: "kit-app" }, h("aside", { class: "kit-rail" }, h("div", { class: "kit-brand" }, h("a", { href: href("./") }, h("span", { class: "kit-brand-co" }, "IDNTEQ"), " ", h("span", { class: "kit-brand-p" }, o.product))), h("div", { class: "kit-rail-meta" }, o.instance ? h("span", {
			class: "kit-mono",
			title: "instance"
		}, o.instance) : null, mode), h("nav", { "aria-label": "Pages" }, nav), h("div", { class: "kit-rail-foot" }, h("div", { title: `signed in as ${o.user.name} (${o.user.role})` }, h("span", { class: "kit-user" }, o.user.name), " · ", h("span", { class: "kit-dim" }, o.user.role)), out, o.version ? h("div", { class: "kit-dim kit-mono" }, `v${o.version}`) : null)), main));
	}
	let ctl = null;
	const render = () => {
		ctl?.abort();
		const c = new AbortController();
		ctl = c;
		const path = currentPath().replace(/\/+$/, "");
		const segments = decodeSegments(path);
		const parts = segments ?? [];
		const key = parts[0] ?? "";
		for (const [p, a] of links) if (p === key) a.setAttribute("aria-current", "page");
		else a.removeAttribute("aria-current");
		const navItem = segments ? o.nav.find((n) => n.path === key) : void 0;
		const page = !segments || navItem && navItem.role && !can(o.user.role, navItem.role) ? null : o.pages[key] ?? null;
		mount(main);
		const ctx = {
			main,
			path,
			parts,
			query: new URLSearchParams(location.search),
			user: o.user,
			can: (need) => can(o.user.role, need),
			signal: c.signal,
			every(ms, fn) {
				if (c.signal.aborted) return;
				const t = setInterval(() => !document.hidden && fn(), ms);
				c.signal.addEventListener("abort", () => clearInterval(t));
			},
			title: (t) => {
				document.title = `${t} · ${o.product}`;
			}
		};
		ctx.title(navItem?.label ?? o.product);
		const run = page ?? o.notFound ?? notFound;
		new Promise((done) => done(run(ctx))).catch((e) => {
			if (!c.signal.aborted) mount(main, h("p", {
				class: "kit-alert is-crit",
				role: "alert"
			}, e instanceof Error ? e.message : String(e)));
		});
	};
	document.addEventListener("click", (e) => {
		if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
		const a = e.composedPath().find((n) => n instanceof HTMLAnchorElement);
		if (!a || !a.href || a.target || a.hasAttribute("download")) return;
		const u = new URL(a.href);
		if (u.origin !== location.origin || !u.pathname.startsWith(basePath()) || u.pathname.startsWith(basePath() + "api/")) return;
		e.preventDefault();
		if (u.href !== location.href) history.pushState(null, "", u.href);
		render();
		if (!emb) main.focus({ preventScroll: true });
		scrollTo(0, 0);
	});
	addEventListener("popstate", render);
	render();
	return { render };
}
var notFound = (ctx) => {
	mount(ctx.main, h("header", { class: "kit-head" }, h("div", { class: "kit-head-text" }, h("div", { class: "kit-kicker" }, "Not found"), h("h1", { class: "kit-title" }, "No page here"), h("p", { class: "kit-lede" }, h("a", { href: href("./") }, "Back to the dashboard ›")))));
};
/** A centred card on its own page: sign-in, password change, an error before the shell starts. */
function gate(kicker, title, ...body) {
	document.documentElement.classList.add("kit");
	const el = h("main", { class: "kit-gate" }, h("section", { class: "kit-panel kit-gate-card" }, h("div", { class: "kit-kicker" }, kicker), h("h1", { class: "kit-title" }, title), ...body));
	mount(document.body, el);
	return el;
}
/** The sign-in page, the same in every product. */
function signIn(o) {
	const f = form({
		fields: [{
			name: "name",
			label: "Name",
			required: true,
			autocomplete: "username",
			full: true
		}, {
			name: "password",
			label: "Password",
			type: "password",
			required: true,
			autocomplete: "current-password",
			full: true
		}],
		submit: "Sign in",
		onSubmit: (v) => o.onSubmit(String(v.name), String(v.password))
	});
	const el = gate(o.product, "Sign in", o.mode ? h("div", null, badge(o.mode)) : null, f, o.note ? h("p", { class: "kit-dim kit-small" }, o.note) : null);
	f.querySelector("input")?.focus();
	return el;
}
// src/fmt.ts
/** 18402 → "18,402"; null → "–". */
function num(n) {
	return n == null || isNaN(n) ? "–" : Math.round(n).toLocaleString("en-US");
}
var two = (n) => String(n).padStart(2, "0");
/** ISO time → "2026-12-12 17:21:04" in local time; "" for none or the zero time. */
function datetime(iso) {
	if (!iso || iso.startsWith("0001-")) return "";
	const d = new Date(iso);
	if (isNaN(d.getTime())) return "";
	return `${d.getFullYear()}-${two(d.getMonth() + 1)}-${two(d.getDate())} ${two(d.getHours())}:${two(d.getMinutes())}:${two(d.getSeconds())}`;
}
/** ISO time → "17:21:04" local. */
function time(iso) {
	return datetime(iso).slice(11);
}
// src/kit.ts
var KIT_VERSION = "1.1.1";
export { ApiError, KIT_VERSION, ROLES, STATUS, ago, alertBox, api, append, badge, basePath, button, can, chip, confirm, currentPath, datetime, del, dialog, dim, dur, embedded, empty, esc, form, formDialog, gate, get, h, hhmm, href, inputRow, kv, loading, mono, mount, navigate, num, onAuthError, pageHead, panel, pct, plural, post, put, rate, readForm, registry, signIn, startShell, stats, table, tabs, time, toast, toolbar, uid, url };
