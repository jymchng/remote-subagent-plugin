#!/usr/bin/env python3
"""Turn recorded terminal screens into the data the website plays, and into a still for evidences/.

    python3 tools/termrec.py in.json out.json --still out.ansi [--sub OLD NEW]... [--then more.json]

in.json is {"cols", "rows", "frames": [[seconds, "screen as tmux capture-pane -e prints it", ...], ...]}. Output:
{"cols", "rows", "styles": [css...], "lines": [[text, style, text, style...]...], "frames": [[seconds, line, line...]...]}.
Join tokens are blotted out. A pause longer than --gap seconds is shortened to it, and of a stretch in which only a
spinner moves a few frames are kept: the screens are as recorded, the waiting is not. Standard library only.
"""
import argparse
import json
import re

from termshot import FG, PALETTE, xterm256

SGR = re.compile(r"\x1b\[([0-9;:]*)m")
OTHER = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()][A-Z0-9]")


def runs(line, st):
    """[(text, css)] of one line; st carries the attributes on to the next line, as tmux prints them."""
    out, pos = [], 0
    for m in list(SGR.finditer(line)) + [None]:
        text = OTHER.sub("", line[pos:m.start() if m else len(line)])
        if text:
            fg, bg = (st.get("bg") or "#0d1117", st.get("fg") or FG) if st.get("inv") else (st.get("fg"), st.get("bg"))
            css = ";".join(filter(None, [fg and "color:" + fg, bg and "background:" + bg, st.get("b") and "font-weight:600",
                                         st.get("d") and "opacity:.6", st.get("i") and "font-style:italic",
                                         st.get("u") and "text-decoration:underline"]))
            if out and out[-1][1] == css:
                out[-1][0] += text
            else:
                out.append([text, css])
        if m is None:
            break
        pos = m.end()
        c = [int(x or 0) for x in re.split("[;:]", m.group(1))]
        i = 0
        while i < len(c):
            n = c[i]
            if n == 0:
                st.clear()
            elif n in (1, 2, 3, 4, 7):
                st[{1: "b", 2: "d", 3: "i", 4: "u", 7: "inv"}[n]] = True
            elif n in (22, 23, 24, 27):
                for k in {22: "bd", 23: "i", 24: "u"}.get(n, ["inv"]):
                    st.pop(k, None)
            elif n in (38, 48) and i + 1 < len(c):
                k = "fg" if n == 38 else "bg"
                if c[i + 1] == 5:
                    st[k], i = xterm256(c[i + 2]), i + 2
                elif c[i + 1] == 2:
                    st[k], i = "#%02x%02x%02x" % tuple(c[i + 2:i + 5]), i + 4
            elif 30 <= n <= 37 or 90 <= n <= 97:
                st["fg"] = PALETTE[n - 30 if n < 90 else n - 82]
            elif 40 <= n <= 47 or 100 <= n <= 107:
                st["bg"] = PALETTE[n - 40 if n < 100 else n - 92]
            elif n in (39, 49):
                st.pop("fg" if n == 39 else "bg", None)
            i += 1
    if out and not out[-1][1]:
        out[-1][0] = out[-1][0].rstrip()
        if not out[-1][0]:
            out.pop()
    return out


def blot(screen, token):
    """A token is one long word that the terminal wraps: blot every piece of it."""
    lines, inside = screen.split("\n"), False
    for i, l in enumerate(lines):
        plain = OTHER.sub("", SGR.sub("", l)).rstrip()
        if "rsap1." in plain:
            a = l.index("rsap1.") + 6
            lines[i], inside = l[:a] + "•" * len(l[a:].rstrip()), True
        elif inside and plain and plain in token:
            lines[i] = "•" * len(plain)
        else:
            inside = False
    return "\n".join(lines)


def still_key(screen):
    """The screen without what a spinner changes."""
    s = SGR.sub("", screen)
    return re.sub(r"(?m)^[^\w\s●›❯⎿│] \S+…?.*$|\d+|[✻✶✳✢·✽∗*]|\s+", "", s)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("src"), ap.add_argument("dst"), ap.add_argument("--then"), ap.add_argument("--still")
    ap.add_argument("--sub", nargs=2, action="append", default=[]), ap.add_argument("--gap", type=float, default=1.2)
    ap.add_argument("--until", help="stop the first recording at the first screen with this text")
    a = ap.parse_args()
    d = json.load(open(a.src))
    raw = [(f[0], f[1]) for f in d["frames"]]
    if a.until:
        n = next(i for i, f in enumerate(raw) if a.until in f[1])
        raw = raw[: n + 1]
    if a.then:
        t = raw[-1][0] + 1.5
        raw += [(t + f[0], f[1]) for f in json.load(open(a.then))["frames"]]
    joined = "".join(OTHER.sub("", SGR.sub("", x)).rstrip() for x in raw[-1][1].split("\n"))
    for _, s in raw:
        m = re.search(r"rsap1\.[\w.\-]{80,}", "".join(OTHER.sub("", SGR.sub("", x)).rstrip() for x in s.split("\n")))
        if m:
            joined = m.group(0)
    frames, clock, last, key, same = [], 0.0, None, None, 0
    for t, s in raw:
        k = still_key(s)
        same = same + 1 if k == key else 0
        if same > 5:
            last = t
            continue
        clock += 0 if last is None else min(t - last, a.gap)
        last, key = t, k
        s = blot(s, joined)
        for x, y in a.sub:
            s = s.replace(x, y)
        frames.append((round(clock, 2), s))
    styles, sidx, lines, lidx, out, rows = [], {}, [], {}, [], 0
    for t, s in frames:
        st, ids = {}, []
        for l in s.rstrip("\n").split("\n"):
            enc = []
            for text, css in runs(l, st):
                if css not in sidx:
                    sidx[css] = len(styles)
                    styles.append(css)
                enc += [text, sidx[css]]
            key = json.dumps(enc)
            if key not in lidx:
                lidx[key] = len(lines)
                lines.append(enc)
            ids.append(lidx[key])
        while ids and not lines[ids[-1]]:
            ids.pop()
        rows = max(rows, len(ids))
        if not out or out[-1][1:] != ids:
            out.append([t, *ids])
    json.dump({"cols": d["cols"], "rows": rows, "styles": styles, "lines": lines, "frames": out},
              open(a.dst, "w"), ensure_ascii=False, separators=(",", ":"))
    if a.still:
        open(a.still, "w").write(frames[-1][1])
    print(a.dst, len(out), "frames", out[-1][0], "s", rows, "rows")


if __name__ == "__main__":
    main()
