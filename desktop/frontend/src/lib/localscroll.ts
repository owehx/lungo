import { Terminal as XTerm } from "@xterm/xterm";
import { Unicode11Addon } from "@xterm/addon-unicode11";

export type LocalScrollState = "closed" | "loading" | "open";

/**
 * Scrolling back through a pane on a machine, here on this Mac. In tmux every step of a
 * scroll is a round trip to the machine (the wheel goes there, the redrawn screen comes back),
 * so on a slow line scrolling stalls and jumps. Instead the first turn of the wheel back
 * fetches the pane's history once (with its colours, gzipped: engine.PaneHistory) into a
 * read-only terminal laid over the pane, which then scrolls as fast as a local one. Scrolling
 * back down past the bottom, Esc, or typing goes back to the live pane.
 */
export class LocalScroll {
  private el: HTMLDivElement | null = null;
  private t: XTerm | null = null;
  private pending = 0; // lines scrolled while the history was on its way
  private cache: { at: number; text: string } | null = null;
  private gen = 0;
  isOpen = false;

  constructor(
    private parent: HTMLElement,
    private main: XTerm,
    private fetchHistory: () => Promise<string>,
    private onState: (s: LocalScrollState) => void,
    private onTyped: (data: string) => void,
  ) {}

  /**
   * Scrolls by lines (negative: back into the history). false: not here, so tmux should
   * (scrolling down while it isn't open).
   */
  scroll(lines: number): boolean {
    if (!this.isOpen) {
      if (lines >= 0) return false;
      this.start();
    }
    if (!this.t) {
      this.pending += lines;
      return true;
    }
    this.t.scrollLines(lines);
    if (lines > 0 && this.atBottom()) this.close();
    return true;
  }

  private start() {
    this.isOpen = true;
    const gen = ++this.gen;
    const fresh =
      this.cache && Date.now() - this.cache.at < 15_000
        ? this.cache.text
        : null;
    if (fresh !== null) {
      this.show(fresh);
      return;
    }
    this.onState("loading");
    this.fetchHistory().then(
      (text) => {
        this.cache = { at: Date.now(), text };
        if (this.isOpen && gen === this.gen && !this.t) this.show(text);
      },
      () => {
        if (gen === this.gen && !this.t) this.close();
      },
    );
  }

  private show(text: string) {
    const el = document.createElement("div");
    el.className = "absolute inset-0 z-10";
    el.style.background = "var(--term-bg)";
    this.parent.appendChild(el);
    const o = this.main.options;
    const t = new XTerm({
      fontFamily: o.fontFamily,
      fontSize: o.fontSize,
      lineHeight: o.lineHeight,
      fontWeight: o.fontWeight,
      fontWeightBold: o.fontWeightBold,
      theme: o.theme,
      cols: this.main.cols,
      rows: this.main.rows,
      scrollback: 20_000,
      disableStdin: true,
      cursorInactiveStyle: "none",
      allowProposedApi: true,
      drawBoldTextInBrightColors: false,
      smoothScrollDuration: 0,
      macOptionClickForcesSelection: true,
      rightClickSelectsWord: false,
      overviewRuler: { width: 8 },
    });
    const u = new Unicode11Addon();
    t.loadAddon(u);
    t.unicode.activeVersion = "11";
    t.open(el);
    // Lines as tmux keeps them, one per row: the last screenful is what the pane shows now.
    const body = text.replace(/\n+$/, "").split("\n").join("\r\n");
    t.write("\x1b[?25l" + body, () => {
      t.scrollToBottom();
      if (this.pending) t.scrollLines(this.pending);
      this.pending = 0;
      this.onState("open");
    });
    // Down past the bottom: back to the live pane.
    el.addEventListener(
      "wheel",
      (e) => {
        if (e.deltaY > 0 && this.atBottom()) {
          e.preventDefault();
          this.close();
        }
      },
      { passive: false },
    );
    t.attachCustomKeyEventHandler((e) => {
      if (e.type !== "keydown") return false;
      if (e.metaKey && (e.key === "c" || e.key === "a")) return true; // copy what's selected here
      if (["Shift", "Control", "Alt", "Meta", "CapsLock"].includes(e.key))
        return false;
      if (e.key === "PageUp" || e.key === "PageDown") {
        t.scrollPages(e.key === "PageUp" ? -1 : 1);
        if (e.key === "PageDown" && this.atBottom()) this.close();
        return false;
      }
      // Esc or q goes back; anything else is typing, which goes to the live pane.
      const typed =
        e.key === "Enter"
          ? "\r"
          : e.key === "Backspace"
            ? "\x7f"
            : e.key === "Tab"
              ? "\t"
              : e.key.length === 1 && !e.metaKey && !e.ctrlKey
                ? e.key
                : "";
      this.close();
      if (e.key !== "Escape" && e.key !== "q" && typed) this.onTyped(typed);
      return false;
    });
    this.el = el;
    this.t = t;
  }

  private atBottom(): boolean {
    if (!this.t) return true;
    const b = this.t.buffer.active;
    return b.viewportY >= b.baseY;
  }

  close() {
    if (!this.isOpen && !this.t) return;
    this.isOpen = false;
    this.pending = 0;
    this.gen++;
    this.t?.dispose();
    this.el?.remove();
    this.t = null;
    this.el = null;
    this.onState("closed");
    this.main.focus();
  }

  dispose() {
    this.t?.dispose();
    this.el?.remove();
    this.t = null;
    this.el = null;
    this.isOpen = false;
  }
}
