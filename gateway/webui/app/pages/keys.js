// API keys of the REST API. A key is shown once, when it is created.
import { k, h, seg, section, act } from "../lib.js";

function showKey(r) {
  const d = k.dialog({
    title: `Key for ${r.label || "a new client"}`,
    body: [
      h("p", { class: "kit-dialog-text" }, "Copy it now: it is not shown again. Clients send it as Authorization: Bearer <key>."),
      h("input", { class: "kit-input kit-mono", readonly: true, value: r.key, "aria-label": "API key", onFocus: (e) => e.target.select() }),
    ],
    actions: [
      k.button("Copy", () => navigator.clipboard?.writeText(r.key).then(() => k.toast("Copied")).catch(() => k.toast("Copy it by hand", "warn"))),
      k.button("Done", () => d.close(), { tone: "primary" }),
    ],
  });
}

export default function keys(ctx) {
  const slot = h("div");
  const reload = () => run();
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · API keys",
      title: "API keys",
      lede: "Keys for the REST API (/api/v1/sms). A client sees only the messages it sent with its own key.",
      actions: k.button("New key", () => k.formDialog({
        title: "New API key",
        fields: [
          { name: "label", label: "Label", required: true, help: "Who uses it" },
          { name: "rate_limit", label: "Requests per second", type: "number", min: 0, help: "0 or empty: no limit" },
        ],
        submit: "Create key",
        onSubmit: async (v) => {
          const r = await k.post("api/apikeys", { label: v.label, rate_limit: v.rate_limit ?? 0 });
          reload();
          setTimeout(() => showKey(r));
          return r;
        },
      }), { tone: "primary" }),
    }),
    k.panel({ title: "Keys" }, slot),
  );
  const run = section(ctx, slot, (s) => k.get("api/apikeys", s), (rows) => k.table({
    label: "API keys",
    rows: rows ?? [],
    sortBy: "label",
    empty: "No keys yet.",
    columns: [
      { key: "label", label: "Label", sort: true },
      { key: "id", label: "ID", mono: true },
      { key: "rate_limit", label: "Per second", align: "right", render: (r) => (r.rate_limit ? k.num(r.rate_limit) : k.dim("no limit")) },
      { key: "created_at", label: "Created", render: (r) => k.datetime(r.created_at), sort: true },
      { key: "last_used", label: "Last used", render: (r) => k.datetime(r.last_used) || k.dim("never"), sort: true },
    ],
    actions: (r) => k.button("Revoke", async () => {
      if (await k.confirm({ title: `Revoke ${r.label}`, text: "Requests with this key are refused from now on.", confirm: "Revoke key", danger: true })) await act(() => k.del(`api/apikeys/${seg(r.id)}`), `${r.label} revoked`, reload);
    }, { small: true, tone: "danger" }),
  }));
}
