// Your own password, for users who sign in on this page. Users the IDNTEQ console signs in have
// no password here, so the page is not in their menu.
import { k, seg } from "../lib.js";

export default function password(ctx) {
  const f = k.form({
    fields: [
      { name: "old_password", label: "Current password", type: "password", required: true, autocomplete: "current-password", full: true },
      { name: "new_password", label: "New password", type: "password", required: true, autocomplete: "new-password", full: true, help: "At least 10 characters" },
      { name: "again", label: "New password again", type: "password", required: true, autocomplete: "new-password", full: true },
    ],
    submit: "Change password",
    onSubmit: async (v) => {
      if (v.new_password !== v.again) throw new Error("The two new passwords differ.");
      await k.api(`api/users/${seg(ctx.user.name)}/password`, { method: "PUT", body: { old_password: v.old_password, new_password: v.new_password }, quiet: true });
      f.reset();
      k.toast("Password changed");
    },
  });
  k.mount(ctx.main,
    k.pageHead({
      kicker: "go-smsc · Your password",
      title: "Your password",
      lede: `The password ${ctx.user.name} signs in with. After a change, your sessions in other browsers end.`,
    }),
    k.panel({ title: "Change password" }, f),
  );
}
