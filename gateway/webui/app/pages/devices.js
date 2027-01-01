// Devices: tokens of the handset apps that deliver through the device gateway (the "device"
// pool), with their live connection.
import { k, h, seg, section, act } from "../lib.js";

function showToken(r) {
  const d = k.dialog({
    title: `Token for ${r.name || r.msisdn}`,
    body: [
      h("p", { class: "kit-dialog-text" }, "Enter it in the app on the handset. It is not shown again."),
      h("input", { class: "kit-input kit-mono", readonly: true, value: r.token, "aria-label": "Device token", onFocus: (e) => e.target.select() }),
    ],
    actions: [k.button("Done", () => d.close(), { tone: "primary" })],
  });
}

export default function devices(ctx) {
  const slot = h("div");
  const reload = () => run();
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · Devices",
      title: "Devices",
      lede: "Handsets whose app delivers messages for their own number. Each has a token; revoking it disconnects the app.",
      actions: ctx.can("admin") ? k.button("New device", () => k.formDialog({
        title: "New device",
        fields: [
          { name: "name", label: "Name", required: true },
          { name: "msisdn", label: "Number", required: true, help: "Digits only" },
          { name: "iccid", label: "ICCID" },
          { name: "imsi", label: "IMSI" },
          { name: "tunnel", label: "SIM tunnel (OTA through the app)", type: "checkbox" },
        ],
        submit: "Create device",
        onSubmit: async (v) => {
          const r = await k.post("api/devices", { name: v.name, msisdn: v.msisdn, iccid: v.iccid || undefined, imsi: v.imsi || undefined, tunnel: v.tunnel });
          reload();
          setTimeout(() => showToken(r));
          return r;
        },
      }), { tone: "primary" }) : null,
    }),
    k.panel({ title: "Devices" }, slot),
  );
  const run = section(ctx, slot, (s) => k.get("api/devices", s), (rows) => k.table({
    label: "Devices",
    rows: rows ?? [],
    sortBy: "name",
    empty: "No devices.",
    columns: [
      { key: "name", label: "Name", sort: true },
      { key: "msisdn", label: "Number", mono: true, sort: true },
      { key: "connected", label: "State", render: (d) => (d.connected ? k.chip("up", d.instance ? `connected to ${d.instance}` : "connected") : k.chip("not bound", "not connected")) },
      { key: "remote", label: "From", mono: true, wide: true },
      { key: "queued", label: "Queued", align: "right" },
      { key: "tunnel", label: "SIM tunnel", render: (d) => (d.tunnel ? "yes" : "no"), wide: true },
      { key: "expires_at", label: "Expires", render: (d) => k.datetime(d.expires_at) || k.dim("never"), wide: true },
    ],
    actions: ctx.can("admin") ? (d) => k.button("Revoke", async () => {
      if (await k.confirm({ title: `Revoke ${d.name}`, text: "The app is disconnected and its token stops working.", confirm: "Revoke device", danger: true })) await act(() => k.del(`api/devices/${seg(d.id)}`), `${d.name} revoked`, reload);
    }, { small: true, tone: "danger" }) : undefined,
  }), 10000);
}
