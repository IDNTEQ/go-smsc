// Filters every submit passes, SMPP and REST alike: blocked numbers (operators keep the list),
// sender IDs and keywords (admins keep the rules). A refused message is in Messages with the reason.
import { k, h, seg, section, act } from "../lib.js";

const KINDS = {
  senders: {
    title: "Sender IDs",
    one: "sender ID rule",
    help: "A sender ID (BANK), or digits ending in * for every number that starts with them (4480*). Case and a leading + do not count.",
    empty: "No sender ID is blocked.",
  },
  keywords: {
    title: "Keywords",
    one: "keyword rule",
    help: "A word or phrase. Case and the spaces between words do not count.",
    empty: "No keyword is blocked.",
  },
};

const MATCH = [
  { value: "word", label: "Whole words" },
  { value: "contains", label: "Anywhere in the text" },
];

function ruleDialog(kind, rule, reload) {
  const K = KINDS[kind];
  const fields = [
    { name: "pattern", label: kind === "senders" ? "Sender ID" : "Keyword", required: true, help: K.help, full: true },
    kind === "keywords" ? { name: "match", label: "Match", type: "select", options: MATCH } : null,
    { name: "except", label: "Accounts it does not apply to", type: "list", help: "One system_id per line; rest-api for the REST API" },
    { name: "note", label: "Note", full: true },
  ].filter(Boolean);
  return k.formDialog({
    title: rule ? `Change ${K.one}` : `New ${K.one}`,
    fields,
    values: rule ?? { match: "word" },
    submit: rule ? "Save" : "Create rule",
    onSubmit: async (v) => {
      const body = { pattern: v.pattern, match: v.match, except: v.except, note: v.note };
      if (rule) await k.put(`api/filters/${kind}/${seg(rule.pattern.toLowerCase())}`, body);
      else await k.post(`api/filters/${kind}`, body);
      k.toast(rule ? "Rule saved" : "Rule created");
      reload();
    },
  });
}

function rulesPanel(ctx, kind) {
  const K = KINDS[kind];
  const slot = h("div");
  const reload = () => run();
  const admin = ctx.can("admin");
  const run = section(ctx, slot, (s) => k.get(`api/filters/${kind}`, s), (rows) => k.table({
    label: K.title,
    rows: rows ?? [],
    sortBy: "pattern",
    empty: K.empty,
    columns: [
      { key: "pattern", label: kind === "senders" ? "Sender ID" : "Keyword", sort: true, mono: kind === "senders" },
      kind === "keywords" ? { key: "match", label: "Match", render: (r) => (r.match === "contains" ? "anywhere" : "whole words") } : null,
      { key: "except", label: "Not for", render: (r) => (r.except?.length ? r.except.join(", ") : k.dim("–")) },
      { key: "note", label: "Note", wide: true },
    ].filter(Boolean),
    actions: admin ? (r) => [
      k.button("Change", () => ruleDialog(kind, r, reload), { small: true }),
      k.button("Delete", async () => {
        if (await k.confirm({ title: `Delete ${r.pattern}`, text: "Messages that match it pass again.", confirm: "Delete rule", danger: true })) await act(() => k.del(`api/filters/${kind}/${seg(r.pattern.toLowerCase())}`), `${r.pattern} deleted`, reload);
      }, { small: true, tone: "danger" }),
    ] : undefined,
  }));
  return k.panel({ title: K.title, actions: admin ? k.button(`New ${K.one}`, () => ruleDialog(kind, null, reload)) : null }, slot);
}

function numbersPanel(ctx) {
  const slot = h("div");
  const more = h("div");
  const operator = ctx.can("operator");
  let search = "";
  let rows = [];
  const draw = (total) => [
    h("p", { class: "kit-dim kit-small" }, `${k.num(total)} ${total === 1 ? "number" : "numbers"} blocked`),
    k.table({
      label: "Blocked numbers",
      rows,
      empty: search ? "No blocked number contains that." : "No number is blocked.",
      columns: [
        { key: "number", label: "Number", mono: true },
        { key: "note", label: "Note" },
        { key: "added_by", label: "Added by" },
        { key: "added_at", label: "Added", render: (n) => k.datetime(n.added_at), wide: true },
      ],
      actions: operator ? (n) => k.button("Remove", async () => {
        if (await k.confirm({ title: `Remove ${n.number}`, text: "Messages to this number pass again.", confirm: "Remove", danger: true })) await act(() => k.del(`api/filters/numbers/${seg(n.number)}`), `${n.number} removed`, reload);
      }, { small: true, tone: "danger" }) : undefined,
    }),
  ];
  const page = async (after) => {
    const p = new URLSearchParams({ limit: "200" });
    if (search) p.set("q", search);
    if (after) p.set("after", after);
    const r = await k.get(`api/filters/numbers?${p}`, ctx.signal);
    rows = after ? rows.concat(r.numbers ?? []) : r.numbers ?? [];
    more.replaceChildren(r.next ? k.button("More numbers", async (e) => {
      e.target.disabled = true;
      try { slot.replaceChildren(...draw((await page(r.next)).total)); } catch (x) { k.toast(x.message, "crit"); }
    }) : "");
    return r;
  };
  const run = section(ctx, slot, () => page(""), (r) => draw(r.total));
  const reload = () => run();
  const input = h("input", { class: "kit-input", type: "search", placeholder: "digits", autocomplete: "off" });
  input.addEventListener("change", () => { search = input.value.replace(/\D/g, ""); reload(); });
  const add = () => k.formDialog({
    title: "Block numbers",
    fields: [
      { name: "numbers", label: "Numbers", type: "textarea", required: true, help: "One per line, or separated by commas or spaces. A leading + and spaces inside a number do not count. At most 10000 at a time." },
      { name: "note", label: "Note", full: true, help: "Why, for example a complaint or a court order" },
    ],
    submit: "Block",
    onSubmit: async (v) => {
      const numbers = v.numbers.split(/[\n,;]+/).map((s) => s.trim()).filter(Boolean);
      const r = await k.post("api/filters/numbers", { numbers, note: v.note });
      k.toast(`${k.num(r.added)} blocked${r.already ? ` · ${k.num(r.already)} already were` : ""}`);
      reload();
    },
  });
  return k.panel({ title: "Blocked numbers", actions: [k.inputRow("Search", input), operator ? k.button("Block numbers", add) : null] }, slot, more);
}

function checkPanel() {
  const out = h("div");
  const f = k.form({
    fields: [
      { name: "account", label: "Account", help: "system_id, or rest-api" },
      { name: "from", label: "From" },
      { name: "to", label: "To" },
      { name: "text", label: "Text", type: "textarea" },
    ],
    submit: "Check",
    onSubmit: async (v) => {
      const r = await k.post("api/filters/check", v);
      out.replaceChildren(h("p", { role: "status" }, r.passes
        ? k.chip("ok", "passes")
        : [k.chip("crit", "refused"), ` ${r.reason}`, r.rule ? k.dim(` · ${r.filter} rule ${r.rule}`) : ""]));
    },
  });
  return k.panel({ title: "Check a message" }, h("p", { class: "kit-dim" }, "Whether a message would pass the filters as they are now. Nothing is sent."), f, out);
}

export default function filters(ctx) {
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · Filters",
      title: "Filters",
      lede: "Every message an account or the REST API submits passes these filters. A refused message gets an error and is listed in Messages with the reason. Keywords are checked in text messages only.",
    }),
    h("div", { class: "smsc-stack" },
      numbersPanel(ctx),
      rulesPanel(ctx, "senders"),
      rulesPanel(ctx, "keywords"),
      checkPanel(),
    ),
  );
}
