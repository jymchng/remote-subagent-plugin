"""Render a captured terminal screen (ANSI text) to a PNG, for evidences/.

    tmux capture-pane -e -p -t SESSION > screen.ansi
    python3 tools/termshot.py screen.ansi out.png --title "machine A: claude"

Colours, bold, dim, italic, underline and inverse are kept (including 24-bit colour
as Claude Code uses it). Needs Python Playwright with its Chromium installed.
"""

from __future__ import annotations

import argparse
import html
import re

PALETTE = ["#1e1e1e", "#e06c75", "#98c379", "#e5c07b", "#61afef", "#c678dd", "#56b6c2",
           "#dcdfe4", "#5c6370", "#ff7b86", "#b5e890", "#ffd88a", "#7cc4ff", "#de95f0",
           "#6fd4e0", "#ffffff"]
FG, BG = "#dcdfe4", "#1e1e1e"
SGR = re.compile(r"\x1b\[([0-9;:]*)m")
OTHER = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()][A-Z0-9]")


def xterm256(n: int) -> str:
    if n < 16:
        return PALETTE[n]
    if n < 232:
        n -= 16
        steps = [0, 95, 135, 175, 215, 255]
        return "#%02x%02x%02x" % (steps[n // 36], steps[(n // 6) % 6], steps[n % 6])
    v = 8 + (n - 232) * 10
    return "#%02x%02x%02x" % (v, v, v)


def to_html(text: str) -> str:
    state = {"fg": None, "bg": None, "b": False, "d": False, "i": False, "u": False,
             "inv": False}
    out, pos = [], 0
    text = text.replace("\r", "")

    def span(chunk: str) -> str:
        chunk = OTHER.sub("", chunk)
        if not chunk:
            return ""
        fg, bg = state["fg"], state["bg"]
        if state["inv"]:
            fg, bg = (bg or BG), (fg or FG)
        css = []
        if fg:
            css.append(f"color:{fg}")
        if bg:
            css.append(f"background:{bg}")
        if state["b"]:
            css.append("font-weight:bold")
        if state["d"]:
            css.append("opacity:.6")
        if state["i"]:
            css.append("font-style:italic")
        if state["u"]:
            css.append("text-decoration:underline")
        body = html.escape(chunk)
        return f'<span style="{";".join(css)}">{body}</span>' if css else body

    for m in SGR.finditer(text):
        out.append(span(text[pos:m.start()]))
        pos = m.end()
        codes = [int(c) if c.isdigit() else 0 for c in re.split("[;:]", m.group(1) or "0")]
        i = 0
        while i < len(codes):
            c = codes[i]
            if c == 0:
                state.update(fg=None, bg=None, b=False, d=False, i=False, u=False, inv=False)
            elif c == 1:
                state["b"] = True
            elif c == 2:
                state["d"] = True
            elif c == 3:
                state["i"] = True
            elif c == 4:
                state["u"] = True
            elif c == 7:
                state["inv"] = True
            elif c == 22:
                state["b"] = state["d"] = False
            elif c == 23:
                state["i"] = False
            elif c == 24:
                state["u"] = False
            elif c == 27:
                state["inv"] = False
            elif 30 <= c <= 37 or 90 <= c <= 97:
                state["fg"] = PALETTE[c - 30 if c < 90 else c - 82]
            elif 40 <= c <= 47 or 100 <= c <= 107:
                state["bg"] = PALETTE[c - 40 if c < 100 else c - 92]
            elif c == 39:
                state["fg"] = None
            elif c == 49:
                state["bg"] = None
            elif c in (38, 48) and i + 1 < len(codes):
                key = "fg" if c == 38 else "bg"
                if codes[i + 1] == 5 and i + 2 < len(codes):
                    state[key] = xterm256(codes[i + 2])
                    i += 2
                elif codes[i + 1] == 2 and i + 4 < len(codes):
                    state[key] = "#%02x%02x%02x" % tuple(codes[i + 2:i + 5])
                    i += 4
            i += 1
    out.append(span(text[pos:]))
    return "".join(out)


PAGE = """<!doctype html><html><head><meta charset="utf-8"><style>
body {{ margin:0; padding:24px; background:#f3f4f6; }}
.win {{ display:inline-block; border-radius:10px; overflow:hidden;
        box-shadow:0 10px 30px rgba(0,0,0,.25); background:{bg}; }}
.bar {{ background:#2d2d2d; padding:9px 14px; font:13px 'DejaVu Sans', sans-serif;
        color:#bbb; display:flex; align-items:center; gap:8px; }}
.dot {{ width:12px; height:12px; border-radius:50%; display:inline-block; }}
.title {{ margin-left:10px; }}
pre {{ margin:0; padding:14px 18px; color:{fg};
       font:14px/1.35 'DejaVu Sans Mono','Noto Sans Mono','Liberation Mono',monospace; }}
</style></head><body><div class="win"><div class="bar">
<span class="dot" style="background:#ff5f56"></span><span class="dot" style="background:#ffbd2e"></span>
<span class="dot" style="background:#27c93f"></span><span class="title">{title}</span></div>
<pre>{body}</pre></div></body></html>"""


def find_chromium() -> str:
    """$TERMSHOT_CHROME, or any Chromium that Playwright has downloaded."""
    import glob
    import os
    if os.environ.get("TERMSHOT_CHROME"):
        return os.environ["TERMSHOT_CHROME"]
    base = os.path.expanduser("~/.cache/ms-playwright")
    for pattern in ("chromium_headless_shell-*/*/chrome-headless-shell",
                    "chromium-*/*/chrome"):
        found = sorted(glob.glob(os.path.join(base, pattern)), reverse=True)
        if found:
            return found[0]
    raise SystemExit("no Chromium found: run `playwright install chromium` "
                     "or set TERMSHOT_CHROME")


def render(ansi: str, png: str, title: str) -> None:
    from playwright.sync_api import sync_playwright
    lines = ansi.rstrip("\n").split("\n")
    while lines and not SGR.sub("", OTHER.sub("", lines[-1])).strip():
        lines.pop()
    page_html = PAGE.format(bg=BG, fg=FG, title=html.escape(title),
                            body=to_html("\n".join(lines)))
    with sync_playwright() as p:
        try:
            browser = p.chromium.launch()
        except Exception:                     # browser build differs from the package's
            browser = p.chromium.launch(executable_path=find_chromium())
        page = browser.new_page(viewport={"width": 1800, "height": 1000},
                                device_scale_factor=1.5)
        page.set_content(page_html)
        page.locator(".win").screenshot(path=png)
        browser.close()


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("ansi")
    ap.add_argument("png")
    ap.add_argument("--title", default="")
    a = ap.parse_args()
    with open(a.ansi, errors="replace") as fh:
        render(fh.read(), a.png, a.title)


if __name__ == "__main__":
    main()
