// Messages: the message log, filtered by account, status, numbers and time. The filter is kept
// in the address, so a filtered list can be linked to.
import { k, h, section } from "../lib.js";
import { messageTable } from "./accounts.js";

const FILTERS = ["conn_id", "status", "from", "to", "after", "before", "limit"];

export default function messages(ctx) {
  const slot = h("div");
  const q = ctx.query;
  const f = k.form({
    fields: [
      { name: "conn_id", label: "Account" },
      { name: "status", label: "Status", type: "select", options: ["", "accepted", "forwarded", "delivered", "failed", "rejected", "purged"].map((s) => ({ value: s, label: s || "any" })) },
      { name: "from", label: "From contains" },
      { name: "to", label: "To contains" },
      { name: "after", label: "After", help: "2026-12-12T08:00:00Z" },
      { name: "before", label: "Before" },
      { name: "limit", label: "Rows", type: "select", options: ["50", "100", "200"] },
    ],
    values: Object.fromEntries(FILTERS.map((n) => [n, q.get(n) ?? (n === "limit" ? "50" : "")])),
    submit: "Search",
    onSubmit: (v) => {
      const p = new URLSearchParams();
      for (const n of FILTERS) if (v[n]) p.set(n, String(v[n]));
      k.navigate(`messages${p.size ? "?" + p : ""}`);
    },
  });
  k.mount(ctx.main,
    k.pageHead({ kicker: "go-smsc · Messages", title: "Messages", lede: "Every message an account or the REST API submitted, newest first, with its status and receipt. A refused message (rejected) shows why." }),
    k.panel({ title: "Search" }, f),
    k.panel({ title: "Messages" }, slot),
  );
  const p = new URLSearchParams();
  for (const n of FILTERS) if (q.get(n)) p.set(n, q.get(n));
  section(ctx, slot, (s) => k.get(`api/messages?${p}`, s), (rows) => messageTable(rows, true));
}
