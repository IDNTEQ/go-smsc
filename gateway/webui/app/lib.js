// Helpers the go-smsc pages share.
import * as k from "../kit/kit.js";

export { k };
export const h = k.h;

/** Path segment for an id. */
export const seg = (id) => encodeURIComponent(id);

/** Link to an ESME account page. */
export const accountLink = (id) => (id ? h("a", { href: k.href(`accounts/${seg(id)}`) }, id) : k.dim("–"));
/** A pool name linked to its page; the reserved "device" pool is the device gateway (Devices), "5g" the 5G core. */
export const poolLink = (name) => h("a", { href: k.href(name === "device" ? "devices" : name === "5g" ? "5g" : `pools/${seg(name)}`) }, name);

/**
 * Loads data and draws it into a slot, again every `every` ms if given. Errors replace the
 * content with the error. Returns the reload function.
 */
export function section(ctx, slot, load, draw, every) {
  let first = true;
  const run = async () => {
    try {
      const data = await load(ctx.signal);
      if (ctx.signal.aborted) return;
      slot.replaceChildren(...[draw(data)].flat().filter(Boolean));
    } catch (e) {
      if (ctx.signal.aborted || e.name === "AbortError") return;
      if (first || !slot.firstChild) slot.replaceChildren(k.alertBox(e));
      else k.toast(e.message, "crit");
    } finally {
      first = false;
    }
  };
  if (first) slot.replaceChildren(k.loading());
  run();
  if (every) ctx.every(every, run);
  return run;
}

/** Runs an action, shows a toast with its result, and reloads. Errors show as a red toast. */
export async function act(fn, okText, reload) {
  try {
    const r = await fn();
    if (okText) k.toast(typeof okText === "function" ? okText(r) : okText);
    reload?.();
    return r;
  } catch (e) {
    k.toast(e.message, "crit");
    return undefined;
  }
}

/** The live snapshot feed (server-sent events), shared with the widgets. */
export function live(ctx, fn) {
  const feed = k.registry().feed(k.url("api/live"));
  const off = feed.subscribe((s) => s.data && fn(s.data, s));
  ctx.signal.addEventListener("abort", off);
}

/** "–" for empty values, else the value. */
export const or = (v) => (v == null || v === "" || (Array.isArray(v) && !v.length) ? k.dim("–") : Array.isArray(v) ? v.join(", ") : v);

/** Messages per second: whole numbers from 10, one decimal below, 0 when idle. */
export const rate = (v) => (!v ? "0" : v >= 10 ? k.num(Math.round(v)) : v.toFixed(1));

/** Rate per second, "–" when unknown. */
export const perSec = (v) => (v == null ? "–" : `${rate(v)}/s`);

/** The product root URL (where /ui/widgets.js and /admin/api live), for the widgets' base. */
export const productBase = () => new URL("../", document.baseURI).pathname;
