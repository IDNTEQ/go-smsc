// Users of this admin UI and their roles: viewer sees, operator acts on sessions and queues,
// admin changes configuration and users. Behind the IDNTEQ console, the console's users and roles
// apply instead.
import { k, h, seg, section, act } from "../lib.js";

const ROLE_HELP = "viewer sees · operator kicks sessions and runs queues · admin changes configuration and users";

export default function users(ctx) {
  const slot = h("div");
  const reload = () => run();
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · Users",
      title: "Users",
      lede: "Who may sign in here, with which role. A new user chooses a password at the first sign-in.",
      actions: k.button("New user", () => k.formDialog({
        title: "New user",
        fields: [
          { name: "username", label: "Name", required: true, autocomplete: "off" },
          { name: "role", label: "Role", type: "select", options: k.ROLES, help: ROLE_HELP },
          { name: "password", label: "First password", type: "password", required: true, autocomplete: "new-password", help: "At least 10 characters; changed at the first sign-in" },
        ],
        values: { role: "viewer" },
        submit: "Create user",
        onSubmit: async (v) => {
          const r = await k.post("api/users", { username: v.username, role: v.role, password: v.password, must_change: true });
          k.toast(`${v.username} created`);
          reload();
          return r;
        },
      }), { tone: "primary" }),
    }),
    k.panel({ title: "Users" }, slot),
  );
  const run = section(ctx, slot, (s) => k.get("api/users", s), (rows) => k.table({
    label: "Users",
    rows: rows ?? [],
    sortBy: "username",
    empty: "No users.",
    columns: [
      { key: "username", label: "Name", sort: true, render: (u) => h("span", null, u.username, u.username === ctx.user.name ? k.dim(" (you)") : "") },
      { key: "role", label: "Role", sort: true },
      { key: "must_change", label: "Password", render: (u) => (u.must_change ? k.chip("waiting", "must change") : k.dim("set")) },
      { key: "created_at", label: "Created", render: (u) => k.datetime(u.created_at), wide: true },
    ],
    actions: (u) => [
      k.button("Role", () => k.formDialog({
        title: `Role of ${u.username}`,
        fields: [{ name: "role", label: "Role", type: "select", options: k.ROLES, help: ROLE_HELP, full: true }],
        values: { role: u.role },
        submit: "Save",
        onSubmit: async (v) => { await k.put(`api/users/${seg(u.username)}`, { role: v.role }); k.toast(`${u.username} is now ${v.role}`); reload(); },
      }), { small: true }),
      u.username === ctx.user.name ? null : k.button("Reset password", () => k.formDialog({
        title: `New password for ${u.username}`,
        fields: [{ name: "new_password", label: "Temporary password", type: "password", required: true, autocomplete: "new-password", full: true, help: "They choose their own at the next sign-in" }],
        submit: "Set password",
        onSubmit: async (v) => { await k.put(`api/users/${seg(u.username)}/password`, { new_password: v.new_password }); k.toast(`Password of ${u.username} reset`); reload(); },
      }), { small: true }),
      u.username === ctx.user.name ? null : k.button("Delete", async () => {
        if (await k.confirm({ title: `Delete ${u.username}`, text: "They are signed out and can no longer sign in.", confirm: "Delete user", danger: true })) await act(() => k.del(`api/users/${seg(u.username)}`), `${u.username} deleted`, reload);
      }, { small: true, tone: "danger" }),
    ],
  }));
  if (ctx.user && ctx.user.name) {
    ctx.main.append(k.panel({ title: "Your password" }, k.button("Change my password", () => k.formDialog({
      title: "Change my password",
      fields: [
        { name: "old_password", label: "Current password", type: "password", required: true, autocomplete: "current-password", full: true },
        { name: "new_password", label: "New password", type: "password", required: true, autocomplete: "new-password", full: true, help: "At least 10 characters" },
      ],
      submit: "Change password",
      onSubmit: async (v) => { await k.put(`api/users/${seg(ctx.user.name)}/password`, v); k.toast("Password changed"); },
    }))));
  }
}
