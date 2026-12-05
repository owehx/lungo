// CLI logins: every command-line tool signed in on this computer, each with all of its
// accounts. Switch the active one, add another (its own sign-in runs in a terminal pane), sign
// one out, name it and say what it's for. Agents get the same list as the cli-logins skill.
import { useEffect, useMemo, useState } from "react";
import { Bot, ChevronRight, Copy, ExternalLink, FolderOpen, LogIn, LogOut, MoreHorizontal, Pencil, Plus, RefreshCw, Search, SquareTerminal } from "lucide-react";
import { api, errText, type LoginAccount, type LoginsContext, type LoginTool } from "../lib/api";
import { LOCAL, openShellTab, toast, useStore } from "../lib/store";
import { agoText, cx, tildePath } from "../lib/util";
import { Button, Field, GROUP, GROUP_ROW, IconButton, Input, Menu, Modal, ModalHeader, Spinner, Textarea, Toggle, useNow, type MenuItem } from "./ui";
import { BrandIcon, isBrand } from "./Brand";
import { askConfirm, askText } from "./ContextMenu";

const FOLDED = "sky.logins.folded";
const readFolded = (): string[] => {
  try {
    return JSON.parse(localStorage.getItem(FOLDED) ?? "[]");
  } catch {
    return [];
  }
};

function ToolIcon({ t, size = 18 }: { t: { icon: string }; size?: number }) {
  return isBrand(t.icon) ? <BrandIcon name={t.icon} size={size} className="text-fg" /> : <SquareTerminal size={size - 2} className="text-subtle" />;
}

const displayName = (a: LoginAccount) => a.label || a.name;
// What a login is called before a check finds out who it is.
const PLACEHOLDER = ["Signed in", "Signed out"];
const trouble = (a: LoginAccount) => a.state === "expired" || a.state === "error";

/** Runs a tool's own sign-in in a terminal pane here. */
export async function runLogin(t: LoginTool, a?: LoginAccount) {
  let name = "";
  if (!a && t.addName) {
    const v = await askText({ title: `New ${t.label} ${t.addName}`, placeholder: `A name for the ${t.addName}, like work`, confirm: "Sign in" });
    if (v === null) return;
    name = v.trim();
  }
  try {
    const cmd = await api.loginCommand(t.id, a?.id ?? "", name);
    openShellTab(LOCAL, "group", undefined, cmd);
    const active = t.accounts.find((x) => x.active);
    toast(
      "info",
      a ? `Sign ${displayName(a)} in again in the new tab` : `Sign in to ${t.label} in the new tab`,
      !a && t.id === "vercel" && active ? `${displayName(active)} is kept: switch back to it any time.` : "Accounts and keys shows it when you come back.",
    );
  } catch (e) {
    toast("error", "Couldn't start the sign-in", errText(e));
  }
}

export function CliLoginsSection() {
  const [tools, setTools] = useState<LoginTool[] | null>(null);
  const [checking, setChecking] = useState(false);
  const [checkedAt, setCheckedAt] = useState(0);
  const [agents, setAgents] = useState<boolean | null>(null);
  const [preview, setPreview] = useState<LoginsContext | null>(null);
  const [adding, setAdding] = useState(false);
  const [editing, setEditing] = useState<{ t: LoginTool; a: LoginAccount } | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const [folded, setFolded] = useState<string[]>(readFolded);
  const now = useNow(30000);

  const reload = () =>
    api
      .logins()
      .then((t) => setTools(t ?? []))
      .catch(() => setTools((x) => x ?? []));
  const check = async () => {
    setChecking(true);
    try {
      setTools((await api.checkLogins()) ?? []);
      setCheckedAt(Date.now());
    } catch (e) {
      toast("error", "Couldn't check the logins", errText(e));
    } finally {
      setChecking(false);
    }
  };
  useEffect(() => {
    reload();
    api.agentLogins().then(setAgents).catch(() => setAgents(true));
    // Coming back from a sign-in tab, or a check that is getting old: look again.
    api
      .loginsChecked()
      .then((at) => {
        setCheckedAt(at);
        if (Date.now() - at > 30 * 60_000) check();
      })
      .catch(() => {});
    const onFocus = () => reload();
    window.addEventListener("focus", onFocus);
    return () => window.removeEventListener("focus", onFocus);
  }, []);

  const fold = (id: string) =>
    setFolded((f) => {
      const next = f.includes(id) ? f.filter((x) => x !== id) : [...f, id];
      try {
        localStorage.setItem(FOLDED, JSON.stringify(next));
      } catch {}
      return next;
    });

  const act = async (key: string, p: () => Promise<unknown>, fail: string) => {
    setBusy(key);
    try {
      await p();
      await reload();
    } catch (e) {
      toast("error", fail, errText(e));
    } finally {
      setBusy(null);
    }
  };
  const use = (t: LoginTool, a: LoginAccount) => act(`${t.id}:${a.id}`, () => api.useLogin(t.id, a.id), `Couldn't switch ${t.label}`);
  const signOut = async (t: LoginTool, a: LoginAccount) => {
    const ok = await askConfirm({
      title: `Sign ${displayName(a)} out of ${t.label}?`,
      body: a.saved
        ? "Its saved login is deleted here, and ended at the service when it can be."
        : `${t.cli} forgets this account on this computer. Machines that already have it keep it.`,
      confirm: "Sign out",
      danger: true,
    });
    if (ok) act(`${t.id}:${a.id}`, () => api.removeLogin(t.id, a.id), `Couldn't sign out of ${t.label}`);
  };
  const toggleAgents = (on: boolean) => {
    setAgents(on);
    api.setAgentLogins(on).catch((e) => {
      setAgents(!on);
      toast("error", "Couldn't save", errText(e));
    });
  };

  const list = tools ?? [];
  const signedIn = list.filter((t) => t.accounts.length > 0);
  const offered = list.filter((t) => t.accounts.length === 0 && !t.quiet && (t.installed ? !!t.add : t.cloud));
  const accounts = signedIn.reduce((n, t) => n + t.accounts.length, 0);
  const problems = signedIn.reduce((n, t) => n + t.accounts.filter(trouble).length, 0);

  return (
    <section>
      <div className="mb-2 flex h-6 items-center justify-between">
        <h2 className="text-[11px] font-semibold tracking-[0.06em] text-subtle uppercase">CLI logins</h2>
        <span className="flex items-center gap-1.5">
          <Button size="xs" variant="ghost" icon={<RefreshCw size={12} className={checking ? "spin" : ""} />} disabled={checking || !tools} onClick={check} title="Ask each service whether every account still works">
            {checking ? "Checking…" : checkedAt ? `Checked ${agoText(checkedAt, now) || "just now"}`.replace("Checked now", "Checked just now") : "Check"}
          </Button>
          <Button size="xs" variant="outline" icon={<Plus size={12} />} disabled={!tools} onClick={() => setAdding(true)}>
            Add login
          </Button>
        </span>
      </div>

      {tools === null ? (
        <div className={cx(GROUP, "flex h-[120px] items-center justify-center")}>
          <Spinner />
        </div>
      ) : (
        <div className={GROUP}>
          {signedIn.length === 0 && <div className="px-4 py-6 text-center text-[12.5px] text-subtle">No command-line tool is signed in on this computer yet.</div>}
          {signedIn.map((t) =>
            registries(t) ? (
              <RegistryRow key={t.id} t={t} busy={busy} onSignOut={signOut} />
            ) : t.accounts.length === 1 ? (
              <SingleRow key={t.id} t={t} a={t.accounts[0]} busy={busy} onEdit={(a) => setEditing({ t, a })} onSignOut={signOut} />
            ) : (
              <ToolRows key={t.id} t={t} open={!folded.includes(t.id)} onFold={() => fold(t.id)} busy={busy} onUse={use} onEdit={(a) => setEditing({ t, a })} onSignOut={signOut} />
            ),
          )}
          {offered.length > 0 && (
            <div className={cx(GROUP_ROW, "flex flex-wrap items-center gap-1.5 py-2.5")}>
              <span className="mr-1 w-[38px] shrink-0 text-[11.5px] text-subtle" />
              <span className="mr-1 text-[11.5px] text-subtle">Not signed in</span>
              {offered.map((t) => (
                <button
                  key={t.id}
                  onClick={() => (t.installed ? runLogin(t) : t.get && api.openURL(t.get))}
                  title={t.installed ? `Sign in with ${t.cli}` : `Get the ${t.cli} command-line tool`}
                  className="inline-flex h-[24px] items-center gap-1.5 rounded-md px-2 text-[11.5px] text-muted transition-colors hover:bg-hover hover:text-fg"
                >
                  <ToolIcon t={t} size={12} />
                  {t.label}
                  {!t.installed && <ExternalLink size={10} className="text-subtle" />}
                </button>
              ))}
            </div>
          )}
        </div>
      )}

      {/* What agents are told, and the one switch for it. */}
      <div className="mt-2.5 flex items-start gap-2.5 text-[11.5px] text-subtle">
        <Bot size={13} className="mt-[1px] shrink-0" />
        <span className="min-w-0 flex-1">
          {agents === false ? (
            <>Agents aren't told about these accounts.</>
          ) : (
            <>
              Agents know {accounts > 0 ? `these ${accounts} accounts` : "these accounts"}, which one each tool uses and how to run a command as any of them, here and on your
              machines{problems > 0 && `; they'll tell you when one they need is signed out`}. Never the tokens.
            </>
          )}{" "}
          <button className="text-accent hover:underline" onClick={() => api.loginsContext().then(setPreview).catch((e) => toast("error", "Couldn't show it", errText(e)))}>
            See what they read
          </button>
        </span>
        <Toggle checked={agents ?? true} onChange={toggleAgents} />
      </div>

      {adding && <AddLogin tools={list} onClose={() => setAdding(false)} />}
      {editing && <EditNote t={editing.t} a={editing.a} onClose={() => setEditing(null)} onSaved={reload} />}
      {preview && <ContextPreview c={preview} onClose={() => setPreview(null)} />}
    </section>
  );
}

/** Registries (Docker, npm): all used at once, none "active", so one row names them all. */
const registries = (t: LoginTool) => !t.canSwitch && !t.accounts.some((a) => a.active) && t.accounts.every((a) => !a.use);

function RegistryRow({ t, busy, onSignOut }: { t: LoginTool; busy: string | null; onSignOut: (t: LoginTool, a: LoginAccount) => void }) {
  const items: (MenuItem | "sep")[] = t.canRemove ? t.accounts.map((a) => ({ label: `Sign out of ${a.name}`, icon: <LogOut size={13} />, danger: true, onClick: () => onSignOut(t, a) })) : [];
  const details = t.accounts.map((a) => a.detail).filter(Boolean);
  return (
    <div className={cx(GROUP_ROW, "group flex items-center gap-3.5 py-2.5")}>
      <Tile t={t} />
      <div className="min-w-0 flex-1">
        <div className="flex items-baseline gap-2 truncate">
          <span className="text-[13px] font-semibold text-fg">{t.label}</span>
          <span className="truncate text-[12.5px] text-muted">{t.accounts.map((a) => a.name).join(", ")}</span>
        </div>
        <div className="truncate text-[11.5px] text-subtle">{details.length ? details.join(" · ") : `${t.accounts.length === 1 ? "Registry" : "Registries"} ${t.cli} signs in to`}</div>
      </div>
      {busy?.startsWith(`${t.id}:`) && <Spinner size={13} />}
      {items.length > 0 && (
        <span className="opacity-0 transition-opacity group-hover:opacity-100 focus-within:opacity-100">
          <MoreMenu items={items} />
        </span>
      )}
    </div>
  );
}

/** What a row says under the name: its problem, or what it is and what it's for. */
function Detail({ t, a }: { t: LoginTool; a: LoginAccount }) {
  if (trouble(a))
    return (
      <span className="flex min-w-0 items-center gap-1.5">
        <span className="truncate text-warn">{a.problem || (a.state === "expired" ? "Signed out" : "Doesn't work")}</span>
        {a.relogin && a.state === "expired" && (
          <button onClick={() => runLogin(t, a)} className="shrink-0 font-medium text-accent hover:underline">
            Sign in again
          </button>
        )}
      </span>
    );
  const bits = [a.label ? a.name : "", a.kind?.startsWith("saved") ? "" : a.kind, a.detail].filter(Boolean);
  return (
    <span className="truncate">
      {bits.join(" · ")}
      {a.note && (
        <span className="text-muted">
          {bits.length ? " · " : ""}
          {a.note}
        </span>
      )}
    </span>
  );
}

function accountMenu(t: LoginTool, a: LoginAccount, h: { onUse?: () => void; onEdit: () => void; onSignOut: () => void }): (MenuItem | "sep")[] {
  const items: (MenuItem | "sep")[] = [];
  if (h.onUse && t.canSwitch && !a.active) items.push({ label: `Use for ${t.cli}`, icon: <LogIn size={13} />, onClick: h.onUse });
  if (a.use && !a.active)
    items.push({
      label: "Copy “as this account” command",
      icon: <Copy size={13} />,
      hint: a.use.length > 36 ? undefined : a.use,
      onClick: () => api.copy(a.use.replace(/ …$/, " ")).then(() => toast("success", "Copied", a.use)),
    });
  items.push({ label: a.label || a.note ? "Edit name and note…" : "Name it, say what it's for…", icon: <Pencil size={13} />, onClick: h.onEdit });
  if (a.relogin) items.push({ label: "Sign in again", icon: <SquareTerminal size={13} />, onClick: () => runLogin(t, a) });
  if (a.saved) items.push({ label: "Show saved login", icon: <FolderOpen size={13} />, onClick: () => api.reveal(a.saved!) });
  if (t.canRemove) items.push("sep", { label: "Sign out", icon: <LogOut size={13} />, danger: true, onClick: h.onSignOut });
  return items;
}

function MoreMenu({ items }: { items: (MenuItem | "sep")[] }) {
  return (
    <Menu
      trigger={
        <IconButton label="More" className="size-7">
          <MoreHorizontal size={14} />
        </IconButton>
      }
      items={items}
    />
  );
}

function Tile({ t }: { t: LoginTool }) {
  return (
    <span className="flex size-9 shrink-0 items-center justify-center rounded-[10px] bg-[color-mix(in_srgb,var(--fg)_6%,transparent)]">
      <ToolIcon t={t} />
    </span>
  );
}

/** A tool signed in once: its logo, who, and what it's about, in one row. */
function SingleRow({ t, a, busy, onEdit, onSignOut }: { t: LoginTool; a: LoginAccount; busy: string | null; onEdit: (a: LoginAccount) => void; onSignOut: (t: LoginTool, a: LoginAccount) => void }) {
  return (
    <div className={cx(GROUP_ROW, "group flex items-center gap-3.5 py-2.5")}>
      <Tile t={t} />
      <div className="min-w-0 flex-1">
        <div className="flex items-baseline gap-2 truncate">
          <span className="text-[13px] font-semibold text-fg">{t.label}</span>
          {!PLACEHOLDER.includes(a.name) || a.label ? <span className={cx("truncate text-[12.5px]", trouble(a) ? "text-subtle" : "text-muted")}>{displayName(a)}</span> : null}
        </div>
        <div className="truncate text-[11.5px] text-subtle">
          <Detail t={t} a={a} />
        </div>
      </div>
      {busy === `${t.id}:${a.id}` && <Spinner size={13} />}
      <span className="opacity-0 transition-opacity group-hover:opacity-100 focus-within:opacity-100">
        <MoreMenu items={accountMenu(t, a, { onEdit: () => onEdit(a), onSignOut: () => onSignOut(t, a) })} />
      </span>
    </div>
  );
}

/** A tool with several accounts: a heading row, then one row per account. */
function ToolRows({
  t,
  open,
  onFold,
  busy,
  onUse,
  onEdit,
  onSignOut,
}: {
  t: LoginTool;
  open: boolean;
  onFold: () => void;
  busy: string | null;
  onUse: (t: LoginTool, a: LoginAccount) => void;
  onEdit: (a: LoginAccount) => void;
  onSignOut: (t: LoginTool, a: LoginAccount) => void;
}) {
  const active = t.accounts.find((a) => a.active);
  const out = t.accounts.filter((a) => a.state === "expired").length;
  const broken = t.accounts.filter((a) => a.state === "error").length;
  const problems = [out && `${out} signed out`, broken && `${broken} not working`].filter(Boolean).join(", ");
  return (
    <>
      <div onClick={onFold} className={cx(GROUP_ROW, "group flex cursor-pointer items-center gap-3.5 py-2.5 hover:bg-hover")}>
        <Tile t={t} />
        <div className="min-w-0 flex-1">
          <div className="text-[13px] font-semibold text-fg">{t.label}</div>
          <div className="truncate text-[11.5px] text-subtle">
            {t.accounts.length} accounts
            {active && !open && <> · {displayName(active)}</>}
            {problems && <span className="text-warn"> · {problems}</span>}
          </div>
        </div>
        {t.add && (
          <span className="opacity-0 transition-opacity group-hover:opacity-100">
            <IconButton
              label={`Add a ${t.label} account`}
              onClick={(e) => {
                e.stopPropagation();
                runLogin(t);
              }}
            >
              <Plus size={14} />
            </IconButton>
          </span>
        )}
        <ChevronRight size={14} className={cx("shrink-0 text-subtle transition-transform", open && "rotate-90")} />
      </div>
      {open &&
        t.accounts.map((a) => {
          const key = `${t.id}:${a.id}`;
          const canPick = t.canSwitch && !a.active && !trouble(a);
          return (
            <div key={a.id} className="group relative flex h-[44px] items-center gap-3 pr-4 pl-[66px] before:pointer-events-none before:absolute before:top-0 before:right-0 before:left-[66px] before:h-px before:bg-[color-mix(in_srgb,var(--fg)_5%,transparent)]">
              {/* The active account is the filled one; any other is a click away. */}
              <button
                disabled={!canPick || !!busy}
                onClick={() => onUse(t, a)}
                title={a.active ? `${t.cli} uses this account` : canPick ? `Use for ${t.cli}` : undefined}
                className={cx(
                  "flex size-[15px] shrink-0 items-center justify-center rounded-full border transition-colors",
                  a.active ? (trouble(a) ? "border-warn bg-warn" : "border-ok bg-ok") : trouble(a) ? "border-warn/60" : "border-line-strong",
                  canPick && "hover:border-ok",
                  !t.canSwitch && !a.active && "border-dashed",
                )}
              >
                {a.active && <span className="size-[5px] rounded-full bg-[var(--bg)]" />}
              </button>
              <div className="min-w-0 flex-1">
                <div className="flex items-baseline gap-2">
                  <span className={cx("truncate text-[12.5px] font-medium", trouble(a) ? "text-muted" : "text-fg")}>{displayName(a)}</span>
                  {a.active && t.canSwitch && <span className="shrink-0 text-[11px] font-medium text-ok">Active</span>}
                  {a.kind?.startsWith("saved") && (
                    <span className="shrink-0 text-[11px] text-subtle" title={a.saved}>
                      {a.kind}
                    </span>
                  )}
                </div>
                <div className="truncate text-[11.5px] leading-[15px] text-subtle">
                  <Detail t={t} a={a} />
                </div>
              </div>
              {busy === key ? (
                <Spinner size={13} />
              ) : (
                canPick && (
                  <span className="opacity-0 transition-opacity group-hover:opacity-100">
                    <Button size="xs" variant="outline" onClick={() => onUse(t, a)}>
                      Use
                    </Button>
                  </span>
                )
              )}
              <span className="opacity-0 transition-opacity group-hover:opacity-100 focus-within:opacity-100">
                <MoreMenu items={accountMenu(t, a, { onUse: () => onUse(t, a), onEdit: () => onEdit(a), onSignOut: () => onSignOut(t, a) })} />
              </span>
            </div>
          );
        })}
    </>
  );
}

function addHint(t: LoginTool): string {
  const n = t.accounts.length;
  if (!n) return `Sign in with ${t.cli}`;
  if (t.multi) return `${n} signed in · add one`;
  return t.accounts.some(trouble) ? "Signed out · sign in" : "Sign in as someone else";
}

/** Pick a tool, then its own sign-in runs in a terminal pane. */
function AddLogin({ tools, onClose }: { tools: LoginTool[]; onClose: () => void }) {
  const [q, setQ] = useState("");
  const items = useMemo(() => {
    const n = q.trim().toLowerCase();
    return tools.filter((t) => t.add && t.installed).filter((t) => !n || `${t.label} ${t.cli}`.toLowerCase().includes(n));
  }, [tools, q]);
  const missing = tools.filter((t) => !t.installed && t.get && (!q || t.label.toLowerCase().includes(q.trim().toLowerCase())));
  const pick = (t: LoginTool) => {
    onClose();
    runLogin(t);
  };
  return (
    <Modal open onClose={onClose} width={560}>
      <div className="flex items-center gap-2.5 px-4 pt-3.5 pb-2">
        <Search size={15} className="text-subtle" />
        <input
          autoFocus
          value={q}
          onChange={(e) => setQ(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && items[0]) pick(items[0]);
          }}
          placeholder="Sign in to… GitHub, Vercel, AWS, Modal"
          className="h-7 min-w-0 flex-1 bg-transparent text-[14px] text-fg outline-none placeholder:text-subtle"
        />
      </div>
      <div className="max-h-[440px] overflow-y-auto px-3 py-3">
        <div className="grid grid-cols-3 gap-1.5">
          {items.map((t) => (
            <button key={t.id} onClick={() => pick(t)} className="flex items-center gap-2.5 rounded-lg px-2.5 py-2 text-left transition-colors hover:bg-hover">
              <span className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-[color-mix(in_srgb,var(--fg)_6%,transparent)]">
                <ToolIcon t={t} size={16} />
              </span>
              <span className="min-w-0">
                <span className="block truncate text-[12.5px] font-medium text-fg">{t.label}</span>
                <span className="block truncate text-[11px] text-subtle">{addHint(t)}</span>
              </span>
            </button>
          ))}
        </div>
        {items.length === 0 && <div className="px-2 py-6 text-center text-[12.5px] text-subtle">Nothing matches.</div>}
        {missing.length > 0 && (
          <div className="mt-3 flex flex-wrap items-center gap-1.5 border-t border-line px-1 pt-3 text-[11.5px] text-subtle">
            <span className="mr-1">Not installed here:</span>
            {missing.map((t) => (
              <button key={t.id} onClick={() => api.openURL(t.get!)} className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 hover:bg-hover hover:text-fg">
                {t.label} <ExternalLink size={10} />
              </button>
            ))}
          </div>
        )}
        <p className="mt-3 px-1 text-[11.5px] text-subtle">The tool's own sign-in runs in a new terminal tab here, usually opening your browser. Accounts you add stay alongside the ones you have.</p>
      </div>
    </Modal>
  );
}

function EditNote({ t, a, onClose, onSaved }: { t: LoginTool; a: LoginAccount; onClose: () => void; onSaved: () => void }) {
  const [label, setLabel] = useState(a.label ?? "");
  const [note, setNote] = useState(a.note ?? "");
  const save = () =>
    api
      .setLoginNote(t.id, a.id, label, note)
      .then(() => {
        onSaved();
        onClose();
      })
      .catch((e) => toast("error", "Couldn't save", errText(e)));
  return (
    <Modal open onClose={onClose} width={480}>
      <ModalHeader title={a.name} subtitle={`${t.label} account`} onClose={onClose} icon={<ToolIcon t={t} size={16} />} />
      <form
        className="flex flex-col gap-4 px-5 py-4"
        onSubmit={(e) => {
          e.preventDefault();
          save();
        }}
      >
        <Field label="Name">
          <Input autoFocus value={label} onChange={(e) => setLabel(e.target.value)} placeholder="Work, Personal, Spawn Labs…" />
        </Field>
        <Field label="What it's for" hint="Agents read this when they pick an account, so say when to use it.">
          <Textarea rows={2} value={note} onChange={(e) => setNote(e.target.value)} placeholder="The spawnlabs org and its repos; releases of Lungo" />
        </Field>
        <div className="flex justify-end gap-2">
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" variant="primary">
            Save
          </Button>
        </div>
      </form>
    </Modal>
  );
}

function ContextPreview({ c, onClose }: { c: LoginsContext; onClose: () => void }) {
  const home = useStore((s) => s.info?.home);
  return (
    <Modal open onClose={onClose} width={720}>
      <ModalHeader
        title="What agents read"
        subtitle={c.on ? "The cli-logins skill: Claude Code and Codex read it when a command needs an account. It is kept up to date and synced with your skills." : "Off: agents don't get this."}
        onClose={onClose}
        icon={<Bot size={15} />}
      />
      <pre className="selectable max-h-[52vh] overflow-auto px-5 py-4 font-mono text-[11.5px] leading-[17px] whitespace-pre-wrap text-muted">{c.text}</pre>
      <div className="flex items-center gap-2 border-t border-line px-5 py-3">
        <code className="selectable min-w-0 flex-1 truncate font-mono text-[11px] text-subtle">{tildePath(c.path, home)}</code>
        {c.on && (
          <Button size="sm" variant="ghost" icon={<FolderOpen size={13} />} onClick={() => api.reveal(c.path)}>
            Show file
          </Button>
        )}
        <Button size="sm" variant="outline" icon={<Copy size={13} />} onClick={() => api.copy(c.text).then(() => toast("success", "Copied", "Paste it to any agent."))}>
          Copy
        </Button>
      </div>
    </Modal>
  );
}
