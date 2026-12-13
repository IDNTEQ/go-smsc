// Queues: what is waiting per ESME account, and pause, resume and purge per account.
import { k, h, seg, section, act, accountLink } from "../lib.js";

export async function kickSession(id, done) {
  const ok = await k.confirm({ title: `Kick ${id}`, text: "The session is closed now. A client that is still enabled binds again by itself; disable the account first to keep it out.", confirm: "Kick session", danger: true });
  if (ok) await act(() => k.del(`api/connections/${seg(id)}`), `${id} kicked`, done);
}

async function purge(a, done) {
  const n = a.ready + a.retry + a.coverage;
  const ok = await k.confirm({
    title: `Purge the queue of ${a.account}`,
    text: `${k.num(n)} queued ${n === 1 ? "message is" : "messages are"} removed and end as failed; the client gets a failure receipt where it asked for one. Messages already sent to a pool are not affected.`,
    confirm: "Purge queue",
    danger: true,
  });
  if (ok) await act(() => k.post(`api/queues/${seg(a.account)}/purge`), (r) => `${k.num(r?.purged ?? 0)} messages purged`, done);
}

/** Pause or resume, and purge, for one account's queue. */
export function queueActions(a, done) {
  return [
    a.paused
      ? k.button("Resume queue", () => act(() => k.post(`api/queues/${seg(a.account)}/resume`), `${a.account} resumed`, done), { small: true, tone: "primary" })
      : k.button("Pause queue", () => act(() => k.post(`api/queues/${seg(a.account)}/pause`), `${a.account} paused`, done), { small: true }),
    k.button("Purge", () => purge(a, done), { small: true, tone: "danger", disabled: !(a.ready + a.retry + a.coverage) }),
  ];
}

export default function queues(ctx) {
  const totals = h("div");
  const slot = h("div");
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · Queues",
      title: "Queues",
      lede: "Accepted messages that wait for a next hop, per ESME account. A paused account still has its messages accepted and stored; none are sent until it is resumed.",
    }),
    totals,
    k.panel({ title: "Per account" }, slot),
  );
  const reload = () => run();
  const run = section(ctx, slot, (s) => k.get("api/queues", s), (q) => {
    const t = q.totals ?? {};
    totals.replaceChildren(k.stats([
      { label: "Ready", value: k.num(t.ready ?? 0) },
      { label: "Waiting to retry", value: k.num(t.retry ?? 0), tone: t.retry ? "warn" : "" },
      { label: "Waiting for coverage", value: k.num(t.coverage ?? 0) },
      { label: "Receipts to deliver", value: k.num(t.receipts ?? 0), sub: "receipts and MO for clients that are not bound" },
    ]));
    return k.table({
      label: "Queues per account",
      rows: q.accounts ?? [],
      sortBy: "-total",
      empty: "Nothing is queued.",
      columns: [
        { key: "account", label: "Account", render: (a) => accountLink(a.account), sort: true },
        { key: "state", label: "State", render: (a) => (a.paused ? k.chip("paused") : k.chip("live", "sending")) },
        { key: "ready", label: "Ready", align: "right", render: (a) => k.num(a.ready), sort: true },
        { key: "retry", label: "Retry", align: "right", render: (a) => k.num(a.retry), sort: true },
        { key: "coverage", label: "Coverage", align: "right", render: (a) => k.num(a.coverage), sort: true },
        { key: "receipts", label: "Receipts", align: "right", render: (a) => k.num(a.receipts), sort: true },
        { key: "total", label: "Total", align: "right", render: (a) => k.num(a.ready + a.retry + a.coverage), sort: (a) => a.ready + a.retry + a.coverage },
      ],
      actions: ctx.can("operator") ? (a) => queueActions(a, reload) : undefined,
    });
  }, 5000);
}
