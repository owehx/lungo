// Typing that feels local on a far machine: what you type shows at once, drawn over the
// terminal where it will land, and is checked against what the machine then draws (as mosh
// does). A keystroke to a machine 100 ms away otherwise shows 100 ms later, every time.
//
// Only plain characters typed at the end of a line are drawn ahead (a shell's prompt, Claude's
// input box); backspace takes back what was drawn ahead. Anything else (Enter, arrows, a
// paste, a key the program reads without echoing) draws nothing ahead and drops what was. When
// the machine draws something else where a character was expected, or nothing comes in time,
// it stops for a moment: a program that doesn't echo (a password, vim) never shows guesses.
import type { Terminal } from "@xterm/xterm";

interface Guess {
  x: number;
  y: number; // in the buffer (absolute row)
  ch: string;
  at: number;
}

const SHOW_AFTER = 18; // ms: an echo faster than this is never drawn ahead (no flicker nearby)
const COOL = 1500; // ms without guesses after a wrong one

export class Typeahead {
  private guesses: Guess[] = [];
  private layer: HTMLDivElement | null = null;
  private showTimer = 0;
  private expireTimer = 0;
  private coolUntil = 0;
  private rtt = 120; // ms, learned from confirmed echoes
  private shown = false;

  constructor(private t: Terminal) {}

  /** What was typed, before it is sent. */
  input(d: string) {
    // Mouse and focus reports aren't typing: they leave the guesses as they are.
    if (d.startsWith("\x1b[<") || d.startsWith("\x1b[M") || d === "\x1b[I" || d === "\x1b[O") return;
    if (d === "\x7f" || d === "\b") {
      if (this.guesses.length) {
        this.guesses.pop();
        this.draw();
      }
      return;
    }
    if (!this.printable(d) || performance.now() < this.coolUntil) return this.clear();
    const b = this.t.buffer.active;
    if (b.viewportY !== b.baseY) return this.clear(); // scrolled back: not where typing lands
    const last = this.guesses[this.guesses.length - 1];
    const x = last ? last.x + 1 : b.cursorX;
    const y = last ? last.y : b.cursorY + b.baseY;
    if (x >= this.t.cols - 1 || !this.endOfLine(x, y)) return this.clear();
    this.guesses.push({ x, y, ch: d, at: performance.now() });
    // Shown only if the echo is slow: a nearby machine never shows a guess at all.
    if (!this.shown && !this.showTimer) {
      this.showTimer = window.setTimeout(() => {
        this.showTimer = 0;
        this.shown = this.guesses.length > 0;
        this.draw();
      }, SHOW_AFTER);
    } else if (this.shown) this.draw();
    this.armExpiry();
  }

  /** After output was drawn: guesses the machine has drawn too are done; a wrong one ends them. */
  check() {
    if (!this.guesses.length) return;
    const b = this.t.buffer.active;
    let done = 0;
    for (const g of this.guesses) {
      const cell = b.getLine(g.y)?.getCell(g.x);
      const got = cell?.getChars() ?? "";
      const dim = !!cell?.isDim();
      if (got === g.ch && !dim) {
        done++;
        this.rtt = this.rtt * 0.8 + (performance.now() - g.at) * 0.2;
        continue;
      }
      const pending = (got === "" || got === " " || dim) && b.cursorY + b.baseY === g.y && b.cursorX <= g.x;
      if (pending) break; // not echoed yet
      // Something else is there: the program didn't do what was guessed.
      this.coolUntil = performance.now() + COOL;
      this.clear();
      return;
    }
    if (done) {
      this.guesses.splice(0, done);
      this.draw();
      this.armExpiry();
    }
  }

  /** Drops every guess (Enter, a paste, a redraw…). */
  clear() {
    this.guesses = [];
    window.clearTimeout(this.showTimer);
    window.clearTimeout(this.expireTimer);
    this.showTimer = 0;
    this.shown = false;
    this.draw();
  }

  dispose() {
    this.clear();
    this.layer?.remove();
    this.layer = null;
  }

  private armExpiry() {
    window.clearTimeout(this.expireTimer);
    if (!this.guesses.length) return;
    this.expireTimer = window.setTimeout(
      () => {
        // Nothing came back for them: the program reads keys without echoing them.
        if (this.guesses.length) {
          this.coolUntil = performance.now() + COOL;
          this.clear();
        }
      },
      Math.max(800, this.rtt * 4),
    );
  }

  /** One plain character of one cell (no control character, escape sequence or paste). */
  private printable(d: string): boolean {
    if ([...d].length !== 1) return false;
    const c = d.codePointAt(0)!;
    if (c < 0x20 || c === 0x7f || (c >= 0x80 && c < 0xa0)) return false;
    // Wide characters (CJK, most emoji) take two cells: not guessed.
    const wide = c >= 0x1100 && (c <= 0x115f || (c >= 0x2e80 && c <= 0xa4cf) || (c >= 0xac00 && c <= 0xd7a3) || (c >= 0xf900 && c <= 0xfaff) || (c >= 0xfe30 && c <= 0xfe4f) || (c >= 0xff00 && c <= 0xff60) || (c >= 0xffe0 && c <= 0xffe6) || c >= 0x1f300);
    return !wide;
  }

  /** Whether nothing (or only a dim placeholder) follows a cell on its line. */
  private endOfLine(x: number, y: number): boolean {
    const line = this.t.buffer.active.getLine(y);
    if (!line) return false;
    for (let i = x; i < this.t.cols; i++) {
      const cell = line.getCell(i);
      const ch = cell?.getChars() ?? "";
      if (ch !== "" && ch !== " " && !cell?.isDim()) return false;
    }
    return true;
  }

  private draw() {
    const screen = this.t.element?.querySelector<HTMLElement>(".xterm-screen");
    if (!this.shown || !this.guesses.length || !screen) {
      this.layer?.replaceChildren();
      return;
    }
    if (!this.layer || this.layer.parentElement !== screen) {
      this.layer?.remove();
      this.layer = document.createElement("div");
      this.layer.style.cssText = "position:absolute;inset:0;pointer-events:none;z-index:10;overflow:hidden";
      screen.appendChild(this.layer);
    }
    const t = this.t;
    const cw = screen.clientWidth / t.cols;
    const chh = screen.clientHeight / t.rows;
    const theme = t.options.theme ?? {};
    const fg = theme.foreground ?? "#ddd";
    const bg = theme.background ?? "#000";
    const font = `${t.options.fontWeight ?? "normal"} ${t.options.fontSize ?? 13}px ${t.options.fontFamily ?? "monospace"}`;
    const first = this.guesses[0];
    const row = first.y - t.buffer.active.viewportY;
    if (row < 0 || row >= t.rows) {
      this.layer.replaceChildren();
      return;
    }
    const top = row * chh;
    const box = (x: number, w: number, extra: string) => {
      const el = document.createElement("div");
      el.style.cssText = `position:absolute;left:${x}px;top:${top}px;width:${w}px;height:${chh}px;${extra}`;
      return el;
    };
    // What the machine still shows from the first guess on (its cursor, a placeholder) is
    // covered: the line looks as it will once the keys get there.
    const nodes = [box(first.x * cw, (t.cols - first.x) * cw, `background:${bg}`)];
    for (const g of this.guesses) {
      const el = box(g.x * cw, cw, `line-height:${chh}px;font:${font};color:${fg};text-align:center;white-space:pre`);
      el.textContent = g.ch;
      nodes.push(el);
    }
    const cx = (this.guesses[this.guesses.length - 1].x + 1) * cw;
    const cursor = theme.cursor ?? fg;
    const style = t.options.cursorStyle ?? "block";
    const cur =
      style === "bar"
        ? box(cx, 2, `background:${cursor}`)
        : style === "underline"
          ? box(cx, cw, `background:linear-gradient(transparent ${chh - 2}px, ${cursor} 0)`)
          : box(cx, cw, `background:${cursor};opacity:0.85`);
    nodes.push(cur);
    this.layer.replaceChildren(...nodes);
  }
}
