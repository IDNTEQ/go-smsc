// Configuration export and import (admin). The file holds settings, ESME accounts, next-hop pools,
// routes and filters. Passwords in it are sealed with this gateway's secret key, so they open only
// on a gateway with the same key. An import is previewed as a list of changes before it is applied.
import { k, h } from "../lib.js";

const SECTIONS = {
  settings: "Settings", accounts: "ESME accounts", pools: "Next-hop pools", mt_routes: "MT routes",
  mo_routes: "MO routes", numbers: "Blocked numbers", senders: "Sender ID rules", keywords: "Keyword rules",
};
const OPS = { create: ["ok", "new"], update: ["warn", "changed"], delete: ["crit", "deleted"] };

function exportPanel() {
  return k.panel({ title: "Export" },
    h("p", null, "Downloads the running configuration as a JSON file: settings, ESME accounts, next-hop pools, MT and MO routes and the filters. Users, API keys and devices are not in it."),
    h("p", { class: "kit-dim" }, "Passwords are sealed with this gateway's secret key (GW_SECRET_KEY_FILE). Another gateway opens them only with the same key; otherwise give the passwords in the file as password."),
    h("p", null, h("a", { class: "kit-btn is-primary", href: k.url("api/config/export"), download: "" }, "Download configuration")),
  );
}

function changesTable(plan) {
  return k.table({
    label: "Changes",
    rows: plan.changes,
    empty: "Nothing to change: the configuration is already the same as the file.",
    columns: [
      { key: "section", label: "Section", render: (c) => SECTIONS[c.section] ?? c.section },
      { key: "id", label: "Object", mono: true },
      { key: "op", label: "Change", render: (c) => k.chip(...OPS[c.op]) },
      { key: "detail", label: "Detail", render: (c) => (c.detail?.length ? h("div", { class: "kit-small smsc-lines" }, ...c.detail.map((d) => h("div", {}, d))) : null) },
    ],
  });
}

function importPanel() {
  const out = h("div");
  const input = h("input", { type: "file", accept: "application/json,.json", class: "kit-input" });
  let file = null;

  const show = (plan, name) => {
    const sections = plan.sections.map((s) => SECTIONS[s] ?? s).join(" · ");
    const blocks = [
      k.kv([["File", name], ["Sections it sets", sections || "–"], ["Changes", k.num(plan.changes.length)]]),
      h("p", { class: "kit-dim" }, "Each section in the file replaces that section here: what the file does not list is deleted. Sections the file leaves out stay as they are."),
    ];
    for (const e of plan.errors) blocks.push(k.alertBox(e));
    for (const w of plan.warnings) blocks.push(k.alertBox(w, "warn"));
    blocks.push(changesTable(plan));
    if (!plan.errors.length && plan.changes.length) {
      blocks.push(h("div", { class: "kit-form-actions" },
        k.button("Cancel", () => { out.replaceChildren(); input.value = ""; }, { tone: "ghost" }),
        k.button(`Apply ${plan.changes.length === 1 ? "1 change" : `${k.num(plan.changes.length)} changes`}`, async (e) => {
          if (!(await k.confirm({ title: "Apply the import", text: "The changes are made now. Sessions of accounts it deletes or disables are closed.", confirm: "Apply", danger: plan.changes.some((c) => c.op === "delete") }))) return;
          e.target.disabled = true;
          try {
            const r = await k.post("api/config/apply", { config: file, base: plan.base });
            k.toast(`${k.num(r.applied)} ${r.applied === 1 ? "change" : "changes"} applied`);
            out.replaceChildren(h("p", { role: "status" }, k.chip("ok", "applied"), ` ${k.num(r.applied)} of ${k.num(plan.changes.length)} changes.`));
            input.value = "";
          } catch (x) {
            e.target.disabled = false;
            out.prepend(k.alertBox(x));
          }
        }, { tone: "primary" }),
      ));
    }
    out.replaceChildren(...blocks);
  };

  input.addEventListener("change", async () => {
    const f = input.files?.[0];
    if (!f) return;
    out.replaceChildren(k.loading("checking"));
    try {
      file = JSON.parse(await f.text());
    } catch {
      out.replaceChildren(k.alertBox("The file is not JSON."));
      return;
    }
    try {
      show(await k.post("api/config/preview", file), f.name);
    } catch (x) {
      out.replaceChildren(k.alertBox(x));
    }
  });

  return k.panel({ title: "Import" },
    h("p", null, "Choose a configuration file. It is checked and its changes are listed first; nothing changes until you apply them."),
    k.inputRow("File", input),
    out,
  );
}

export default function config(ctx) {
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · Configuration",
      title: "Configuration",
      lede: "Copy the configuration of this gateway to a file, or set it from one. Both are in the audit log.",
    }),
    h("div", { class: "smsc-stack" }, exportPanel(), importPanel(ctx)),
  );
}
