// Synced folders: a folder on this Mac and its twin on a machine, kept the same both ways while
// Lungo runs (the backend's engine.KeepSynced): code, git and Claude conversations. A session in
// one moves to the other in a moment, and /resume lists the same conversations on both.
import { useSyncExternalStore } from "react";
import { call } from "./api";
import { LOCAL, toast } from "./store";

export interface SyncStatus {
  state: "starting" | "copying" | "watching" | "stopped" | "error" | "";
  step?: string;
  error?: string;
  synced: string;
  up: number;
  down: number;
  files: number;
  conflicts?: string[];
}

export interface SyncedFolder {
  id: string;
  machine: string;
  local: string;
  remote: string;
  running: boolean;
  status: SyncStatus;
}

let list: SyncedFolder[] = [];
const subs = new Set<() => void>();
let timer: number | undefined;

async function refresh() {
  try {
    list = (await call<SyncedFolder[]>("SyncedFolders")) ?? [];
  } catch {
    return;
  }
  for (const f of subs) f();
}

function subscribe(f: () => void) {
  subs.add(f);
  if (subs.size === 1) {
    void refresh();
    timer = window.setInterval(refresh, 2000);
  }
  return () => {
    subs.delete(f);
    if (!subs.size) window.clearInterval(timer);
  };
}

/** Every synced folder, kept current. */
export const useSynced = () => useSyncExternalStore(subscribe, () => list);

const under = (dir: string, root: string) => dir === root || dir.startsWith(root + "/");

/** The pair a folder on a device is in, if any (the Mac's side, or the machine's). */
export function syncedFor(all: SyncedFolder[], device: string, dir?: string): SyncedFolder | undefined {
  if (!dir) return undefined;
  return all.find((f) => (device === LOCAL ? under(dir, f.local) : f.machine === device && under(dir, f.remote)));
}

/** A pair's state in a few words. */
export function syncLine(f: SyncedFolder): string {
  const st = f.status;
  if (!f.running) return "not syncing now";
  switch (st.state) {
    case "watching":
      return `in sync with ${f.machine}`;
    case "copying":
      return st.step || `catching up with ${f.machine}`;
    case "error":
      return st.error ? `paused: ${st.error}` : "paused";
    default:
      return `connecting to ${f.machine}`;
  }
}

export async function startSync(machine: string, dir: string) {
  try {
    await call("AddSyncedFolder", machine, dir);
    toast("success", `Keeping ${dir.split("/").pop()} in sync with ${machine}`, "Code, git and Claude conversations, both ways. The first copy runs now.");
    void refresh();
  } catch (e) {
    toast("error", `Couldn't sync with ${machine}`, String(e));
  }
}

export async function stopSync(f: SyncedFolder) {
  try {
    await call("RemoveSyncedFolder", f.id);
    toast("info", `${f.local.split("/").pop()} is no longer kept in sync`, "Both copies stay as they are.");
    void refresh();
  } catch (e) {
    toast("error", "Couldn't stop syncing", String(e));
  }
}
