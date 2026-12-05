// Agents place sessions in this window through lungo-control's pane tools (internal/control):
// the app passes each request on here ("panes:ask", desktop/panetools.go), this does it with
// the store's own actions and answers (PanesAnswer) with the window as it is now. Unless an
// agent asks for focus, what the person has in front stays in front. Closing a pane never
// ends its session.
import { call, errText, on } from "./api";
import { leaves, type Dir } from "./panes";
import {
  closeTab,
  focusPane,
  getState,
  groupOf,
  layoutReady,
  liveClaude,
  moveToNewWindow,
  moveToOwnTab,
  openInNewWindow,
  openTogether,
  paneFolder,
  paneForSession,
  paneTitle,
  placePaneBy,
  placeSessionBy,
  releaseTab,
  setState,
  setWorkspace,
  tabMachine,
  type Tab,
} from "./store";

/** A request, as internal/panes.Request has it: panes and tabs by their keys here (t3, g2). */
export interface PaneAsk {
  op: "list" | "open" | "move" | "group" | "close" | "release" | "focus";
  pane?: string;
  machine?: string;
  session?: string;
  sessions?: { machine: string; session: string }[];
  nextTo?: string;
  tab?: string;
  side?: string;
  newWindow?: boolean;
  focus?: boolean;
}

export interface PaneAnswer {
  ok: boolean;
  error?: string;
  pane?: string;
  window?: ReturnType<typeof snapshot>;
}

const SIDES: Record<string, [Dir, boolean]> = { right: ["row", true], left: ["row", false], below: ["col", true], above: ["col", false] };

let wired = false;

export function wirePaneTools() {
  if (wired) return;
  wired = true;
  on<{ id: string; req: PaneAsk }>("panes:ask", ({ id, req }) => {
    call("PanesAnswer", id, JSON.stringify(answerPanes(req))).catch(() => {});
  });
}

/** Does what an agent asked of this window's panes, and says how the window is now. */
export function answerPanes(r: PaneAsk): PaneAnswer {
  try {
    if (r.op === "list") return { ok: true, window: snapshot() };
    if (!layoutReady()) return { ok: false, error: "this window is still bringing its tabs back; try again in a moment" };
    let key: string | undefined;
    switch (r.op) {
      case "open":
        key = open(r);
        break;
      case "move":
        key = move(r);
        break;
      case "group":
        key = group(r);
        break;
      case "close":
        closeTab(pane(r.pane).key, true, true); // the session stays, even an idle shell
        break;
      case "release":
        releaseTab(pane(r.pane).key); // to be shown in another window
        break;
      case "focus":
        key = pane(r.pane).key;
        focusPane(key);
        break;
      default:
        return { ok: false, error: `there's no "${r.op}"` };
    }
    return { ok: true, pane: key, window: snapshot() };
  } catch (e) {
    return { ok: false, error: errText(e) };
  }
}

function pane(key?: string): Tab {
  const t = key ? getState().tabs.find((x) => x.key === key) : undefined;
  if (!t || !groupOf(t.key)) throw new Error(`there's no pane ${key ?? ""} in this window`);
  return t;
}

/** Where a pane goes: beside a pane, or beside the focused pane of a tab; none for a tab of its own. */
function spot(r: PaneAsk): { target: string; dir: Dir; after: boolean } | undefined {
  const side = SIDES[r.side || "right"];
  if (!side) throw new Error(`side is right, left, below or above (not "${r.side}")`);
  let target = r.nextTo;
  if (target) pane(target);
  else if (r.tab) {
    const g = getState().groups.find((x) => x.id === r.tab);
    if (!g) throw new Error(`there's no tab ${r.tab} in this window`);
    target = g.focus;
  }
  return target ? { target, dir: side[0], after: side[1] } : undefined;
}

/**
 * Does change; unless focus, the pane (and view, and workspace) the person had in front stays
 * in front, and every tab keeps the pane it had focused.
 */
function quietly(focus: boolean | undefined, change: () => void) {
  const before = getState();
  change();
  if (focus) return;
  const { activeTab, view, workspace } = before;
  const had = new Map(before.groups.map((g) => [g.id, g.focus]));
  if (activeTab && getState().workspace !== workspace) setWorkspace(workspace);
  setState((s) => {
    let moved = false;
    const groups = s.groups.map((x) => {
      const f = had.get(x.id);
      if (!f || f === x.focus || !leaves(x.layout).includes(f)) return x;
      moved = true;
      return { ...x, focus: f };
    });
    const g = activeTab ? groupOf(activeTab, { ...s, groups }) : undefined;
    // Nothing was in front (what opened is now), or it went: leave that as the change left it.
    if (!g || !activeTab) return moved ? { groups } : {};
    return { activeGroup: g.id, activeTab, view, groups: groups.map((x) => (x.id === g.id ? { ...x, focus: activeTab } : x)) };
  });
}

function open(r: PaneAsk): string | undefined {
  const { machine, session } = r;
  if (!machine || !session) throw new Error("say which session to open");
  if (r.newWindow) {
    openInNewWindow(machine, session);
    return undefined;
  }
  const at = spot(r);
  const here = paneForSession(machine, session);
  if (here && !at) {
    if (r.focus) focusPane(here.key);
    return here.key;
  }
  quietly(r.focus, () => {
    if (at) placeSessionBy(machine, session, at.target, at.dir, at.after);
    else openTogether([{ machine, session }]);
  });
  const t = paneForSession(machine, session);
  if (!t) throw new Error("the pane didn't open");
  return t.key;
}

function move(r: PaneAsk): string {
  const t = pane(r.pane);
  if (r.newWindow) {
    moveToNewWindow(t.key);
    return t.key;
  }
  const at = spot(r);
  quietly(r.focus, () => {
    if (at) placePaneBy(t.key, at.target, at.dir, at.after);
    else moveToOwnTab(t.key);
  });
  return t.key;
}

function group(r: PaneAsk): string | undefined {
  const list = r.sessions ?? [];
  if (!list.length) throw new Error("say which sessions to put together");
  quietly(r.focus, () => openTogether(list));
  return paneForSession(list[0].machine, list[0].session)?.key;
}

/** This window as agents see it: its tabs in tab-bar order, each with its split and panes. */
function snapshot() {
  const s = getState();
  const groups = [...s.groups.filter((g) => g.pinned), ...s.groups.filter((g) => !g.pinned)];
  return {
    front: document.hasFocus(),
    shown: document.visibilityState === "visible",
    ready: layoutReady(),
    view: s.view,
    workspace: s.workspace ?? undefined,
    active: s.activeGroup,
    focused: s.activeTab,
    tabs: groups.map((g) => ({
      id: g.id,
      layout: g.layout,
      focus: g.focus,
      zoom: g.zoom || undefined,
      pinned: g.pinned || undefined,
      ws: g.ws,
      panes: leaves(g.layout).flatMap((k) => {
        const t = s.tabs.find((x) => x.key === k);
        return t ? [paneInfo(t)] : [];
      }),
    })),
  };
}

function paneInfo(t: Tab) {
  const state = t.error ? t.error : t.exited ? "ended" : t.termId ? undefined : t.retry ? `reconnecting${t.retry.why ? ` (${t.retry.why})` : ""}` : "connecting";
  return {
    key: t.key,
    kind: t.kind,
    machine: tabMachine(t),
    session: t.session,
    title: paneTitle(t),
    folder: paneFolder(t) || undefined,
    claude: liveClaude(t) || undefined,
    agent: t.agent,
    state,
  };
}
