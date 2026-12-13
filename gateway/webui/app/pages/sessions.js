// Sessions: the SMPP clients bound now, with a kick per session, and the session events.
import { k, h, section, live, accountLink } from "../lib.js";
import { kickSession } from "./queues.js";

export default function sessions(ctx) {
  const slot = h("div");
  const events = h("ul", { class: "smsc-events" });
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · Sessions",
      title: "Sessions",
      lede: "The ESME sessions bound now. Kicking a session closes it; an enabled client binds again by itself.",
    }),
    k.panel({ title: "Bound now" }, slot),
    k.panel({ title: "Session events" }, events),
  );
  const reload = () => run();
  const run = section(ctx, slot, (s) => k.get("api/connections", s), (conns) => k.table({
    label: "Bound sessions",
    rows: conns ?? [],
    sortBy: "system_id",
    empty: "No client is bound.",
    columns: [
      { key: "system_id", label: "Account", render: (c) => accountLink(c.system_id), sort: true },
      { key: "remote_addr", label: "From", mono: true },
      { key: "bind_mode", label: "Mode", sort: true },
      { key: "bound_since", label: "Bound since", render: (c) => k.datetime(c.bound_since), sort: true },
      { key: "current_tps", label: "Per second", align: "right", sort: true },
      { key: "in_flight", label: "In flight", align: "right", sort: true },
      { key: "total_submits", label: "Submitted", align: "right", render: (c) => k.num(c.total_submits), sort: true },
      { key: "has_config", label: "Account", render: (c) => (c.has_config ? k.dim("configured") : k.chip("unknown", "no account")), wide: true },
    ],
    actions: ctx.can("operator") ? (c) => k.button("Kick", () => kickSession(c.id, reload), { small: true, tone: "danger" }) : undefined,
  }), 5000);
  live(ctx, (d) => renderEvents(events, d.events));
}

const TONE = { ok: "kit-ok", warn: "kit-warn", crit: "kit-crit", info: "kit-muted" };
export function renderEvents(el, list) {
  if (!list?.length) {
    el.replaceChildren(h("li", { class: "kit-dim" }, "No events since the start."));
    return;
  }
  el.replaceChildren(...list.map((e) => h("li", null, h("time", { class: TONE[e.level] ?? "kit-muted", datetime: e.ts }, k.time(e.ts)), " ", e.text)));
}
