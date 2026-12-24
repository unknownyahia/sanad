"""A small drawing model for architecture figures.

One list of shapes, two results:
  svg()     publication SVG with live text
  check()   text that does not fit, text that collides, and arrows that cross something

All positions are in points (1/72 inch), so a figure 780 wide prints 275 mm wide at 100 %.
"""
from __future__ import annotations

import html
import io
import re
from dataclasses import dataclass, field
from pathlib import Path

from fontTools.pens.svgPathPen import SVGPathPen
from fontTools.ttLib import TTFont

HERE = Path(__file__).resolve().parent
FILES = {("sans", 400): "IBMPlexSans-Regular", ("sans", 500): "IBMPlexSans-Medium",
         ("sans", 600): "IBMPlexSans-SemiBold", ("sans", 700): "IBMPlexSans-Bold",
         ("mono", 400): "IBMPlexMono-Regular", ("mono", 500): "IBMPlexMono-Medium",
         ("mono", 600): "IBMPlexMono-SemiBold"}
STACK = {"sans": "'IBM Plex Sans', 'Segoe UI', Helvetica, Arial, sans-serif",
         "mono": "'IBM Plex Mono', Consolas, Menlo, monospace"}
BASELINE = 0.375            # from the middle of a line to its baseline, in em (Plex, as browsers place it)
MONO = 0.94                 # code names are set slightly smaller, so that they match the text around them


class Fonts:
    def __init__(self):
        self.tables = {}
        for key, name in FILES.items():
            font = TTFont(HERE / "fonts" / f"{name}.woff2")
            self.tables[key] = font.getBestCmap(), font["hmtx"], font["head"].unitsPerEm

    def width(self, text, size, weight=400, family="sans", tracking=0.0):
        cmap, hmtx, upm = self.tables[family, weight]
        missing = [c for c in text if ord(c) not in cmap]
        assert not missing, f"the font has no {missing} in {text!r}"
        return sum(hmtx[cmap[ord(c)]][0] for c in text) / upm * size + tracking * size * len(text)


FONTS = Fonts()


@dataclass
class Run:
    text: str
    size: float
    weight: int
    color: str
    family: str = "sans"
    tracking: float = 0.0

    @property
    def width(self):
        return FONTS.width(self.text, self.size, self.weight, self.family, self.tracking)


@dataclass
class Line:
    runs: list
    height: float
    joined: bool = False              # continues the paragraph of the line before
    fit: tuple = (0, 0)               # on a paragraph's first line: the widths that give these line breaks

    @property
    def width(self):
        return sum(r.width for r in self.runs)


def line(text, size=6.4, color="#3B4757", weight=400, height=None, tracking=0.0, upper=False, strong=None):
    """Text with two marks: **bold** and `code`."""
    runs = []
    for part in re.split(r"(\*\*.+?\*\*|`.+?`)", text.upper() if upper else text):
        if part.startswith("**"):
            runs.append(Run(part[2:-2], size, 600, strong or color, "sans", tracking))
        elif part.startswith("`"):
            runs.append(Run(part[1:-1], round(size * MONO, 2), min(max(weight, 400), 600) if weight != 700 else 600, strong or color, "mono"))
        elif part:
            runs.append(Run(part, size, weight, color, "sans", tracking))
    return Line(runs, height or round(size * 1.25, 2))


def wrap(text, room, size=6.3, even=0.45, **style):
    """Break text into lines that fit. A very short last line is avoided by evening the lines out."""
    words, open_mark = [], None
    for word in text.split(" "):                      # keep `two words` and **two words** in one piece
        if open_mark:
            words[-1] += " " + word
            open_mark = None if word.rstrip(".,;:)").endswith(open_mark) else open_mark
        else:
            words.append(word)
            for mark in ("**", "`"):
                if word.lstrip("(").startswith(mark) and word.count(mark) == 1:
                    open_mark = mark

    def broken(limit):
        lines = [words[0]]
        for word in words[1:]:
            if line(lines[-1] + " " + word, size, **style).width <= limit:
                lines[-1] += " " + word
            else:
                lines.append(word)
        return lines
    lines = broken(room)
    if len(lines) > 1 and line(lines[-1], size, **style).width < even * room:
        low, high = room * 0.5, room
        while high - low > 0.5:
            middle = (low + high) / 2
            low, high = (low, middle) if len(broken(middle)) == len(lines) else (middle, high)
        lines = broken(high)
    result = [line(l, size, **style) for l in lines]
    for l in result[1:]:
        l.joined = True
    longer = [line(l + " " + following.split(" ")[0], size, **style).width for l, following in zip(lines, lines[1:])] or [room]
    result[0].fit = max(l.width for l in result), min(longer)
    return result


@dataclass
class Shape:
    id: str
    kind: str                    # box | text | icon | path | arrow | step
    layer: int
    group: str
    x: float = 0
    y: float = 0
    w: float = 0
    h: float = 0
    data: dict = field(default_factory=dict)


def icon_body(name):
    """The shapes of an icon. Its file can hold a signed note about where the file comes from. That one belongs to
    the file, and says nothing true about a figure that uses the shapes."""
    raw = (HERE / "icons" / f"{name}.svg").read_text(encoding="utf-8")
    body = re.sub(r"<!--.*?-->|<metadata>.*?</metadata>", "", raw[raw.index(">", raw.index("<svg")) + 1:raw.rindex("</svg>")], flags=re.S)
    return re.sub(r"\s+", " ", body).strip().replace(" />", "/>")


class Figure:
    def __init__(self, name, width, height, title, description, paper="#FFFFFF", pixels=False):
        """pixels = the figure is for a page on a screen, and one unit is one pixel. Otherwise a unit is a point."""
        self.name, self.W, self.H, self.title, self.description = name, width, height, title, description
        self.paper, self.pixels = paper, pixels
        self.shapes, self.group, self.problems = [], "misc", []

    # --- shapes -------------------------------------------------------------------
    def add(self, id, kind, layer, *place, **data):
        assert all(s.id != id for s in self.shapes), f"two shapes are called {id}"
        shape = Shape(id, kind, layer, self.group, *place, data=data)
        self.shapes.append(shape)
        return shape

    def box(self, id, x, y, w, h, fill=None, stroke=None, sw=0.6, r=4, dash=None, layer=0, note=""):
        return self.add(id, "box", layer, x, y, w, h, fill=fill, stroke=stroke, sw=sw, r=r, dash=dash, note=note)

    def text(self, id, x, y, lines, align="left", room=None):
        """x is the left edge, the middle or the right edge of the text. room is the width it must fit into."""
        lines = lines if isinstance(lines, list) else [lines]
        w, h = max(l.width for l in lines), sum(l.height for l in lines)
        if room is not None and w > room + 0.01:
            self.problems.append(f"{id}: {w:.1f} wide, but there is room for {room:.1f}")
        left = {"left": x, "center": x - w / 2, "right": x - w}[align]
        self.add(id, "text", 5, left, y, w, h, lines=lines, align=align)
        return y + h

    def icon(self, id, x, y, name, size, color, badge=None, badge_size=None, badge_stroke=None, round_=False, sw=2, layer=3):
        s = badge_size or size
        return self.add(id, "icon", layer, x, y, s, s, name=name, size=size, color=color, badge=badge, badge_stroke=badge_stroke,
                        round=round_, sw=sw)

    def path(self, id, d, x, y, w, h, fill=None, stroke=None, sw=1.0, view=None, layer=3, dash=None, cap="round"):
        """An SVG path in its own coordinates: view = (width, height) maps onto the box x, y, w, h."""
        return self.add(id, "path", layer, x, y, w, h, d=d, fill=fill, stroke=stroke, sw=sw, view=view or (w, h), dash=dash, cap=cap)

    def arrow(self, id, points, color, sw=1.0, dash=None, head=True, tail=False, bend=5.0, may_cross=(), says="", big=1.0):
        return self.add(id, "arrow", 1, points=[tuple(p) for p in points], color=color, sw=sw, dash=dash, head=head, tail=tail,
                        bend=bend, may_cross=set(may_cross), says=says, big=big)

    def rings(self, id, x, y, w, h, count, overlap, color, sw, gap, proof=None):
        """A chain, as the portal draws it: each ring lies half over and half under the next one. proof fills the last one."""
        step = w - overlap
        if proof:                                    # it lies under all rings, so that the one before is seen in front of it
            self.box(f"{id}-proof", x + (count - 1) * step + sw / 2, y + sw / 2, w - sw, h - sw, proof, r=(h - sw) / 2, layer=1)
        for i in range(count):
            self.add(f"{id}-{i}", "ring", 2, x + i * step, y, w, h, color=color, sw=sw, gap=gap, over=0)
            if i:                                    # the upper end of the ring before comes out on top again
                self.add(f"{id}-{i}-over", "ring", 2, x + (i - 1) * step, y, w, h, color=color, sw=sw, gap=gap, over=overlap + 2 * sw)
        return [x + i * step + w / 2 for i in range(count)]

    def step(self, id, cx, cy, number, color, r=4.6):
        return self.add(id, "step", 4, cx - r, cy - r, 2 * r, 2 * r, number=str(number), color=color)

    # --- SVG ----------------------------------------------------------------------
    def svg(self, font_css="", outlines=False):
        """With outlines, the text consists of shapes. Then it looks the same everywhere, but nobody can copy it."""
        self.letters = Letters() if outlines else None
        mm = 25.4 / 72
        size = f'width="{n(self.W)}" height="{n(self.H)}"' if self.pixels else f'width="{self.W * mm:.2f}mm" height="{self.H * mm:.2f}mm"'
        out = [f'<svg xmlns="http://www.w3.org/2000/svg" {size} '
               f'viewBox="0 0 {n(self.W)} {n(self.H)}" font-family="{STACK["sans"]}" role="img" aria-labelledby="t-{self.name} d-{self.name}">',
               f'<title id="t-{self.name}">{esc(self.title)}</title><desc id="d-{self.name}">{esc(self.description)}</desc>', ""]
        if font_css:
            out.append(f"<defs><style>{font_css}</style></defs>")
        out.append(f'<rect id="background" width="{n(self.W)}" height="{n(self.H)}" fill="{self.paper}"' + (' rx="14"' if self.pixels else "") + "/>")
        names = {0: "zones", 1: "arrows", 2: "cards", 3: "icons", 4: "steps", 5: "text"}
        for layer in sorted({s.layer for s in self.shapes}):
            out.append(f'<g id="{names[layer]}">')
            groups = {}
            for s in self.shapes:
                if s.layer == layer:
                    groups.setdefault(s.group, []).append(getattr(self, "_svg_" + s.kind)(s))
            out += [f'<g id="{names[layer]}-{g}">{"".join(items)}</g>' for g, items in groups.items()]
            out.append("</g>")
        if outlines:
            out[2] = f"<defs>{self.letters.defs()}</defs>"
        return "\n".join([o for o in out if o] + ["</svg>"])

    def _svg_box(self, s):
        d, i = s.data, s.data["sw"] / 2 if s.data["stroke"] else 0
        stroke = f' stroke="{d["stroke"]}" stroke-width="{n(d["sw"])}"' if d["stroke"] else ""
        dash = f' stroke-dasharray="{" ".join(map(n, d["dash"]))}"' if d["dash"] else ""
        note = f"<title>{esc(d['note'])}</title>" if d["note"] else ""
        return (f'<rect id="{s.id}" x="{n(s.x + i)}" y="{n(s.y + i)}" width="{n(s.w - 2 * i)}" height="{n(s.h - 2 * i)}" '
                f'rx="{n(d["r"])}" fill="{d["fill"] or "none"}"{stroke}{dash}>{note}</rect>')

    def _svg_text(self, s):
        out, y = [], s.y
        x = {"left": s.x, "center": s.x + s.w / 2, "right": s.x + s.w}[s.data["align"]]
        anchor = {"left": "", "center": ' text-anchor="middle"', "right": ' text-anchor="end"'}[s.data["align"]]
        for l in s.data["lines"]:
            base = y + l.height / 2 + BASELINE * max(r.size for r in l.runs)
            if self.letters:
                out.append(self.letters.set(l, x, base, s.data["align"]))
                y += l.height
                continue
            spans = "".join(f'<tspan font-size="{n(r.size)}" font-weight="{r.weight}" fill="{r.color}"'
                            + (f' font-family="{STACK["mono"]}"' if r.family == "mono" else "")
                            + (f' letter-spacing="{n(r.tracking * r.size)}"' if r.tracking else "") + f">{esc(r.text)}</tspan>" for r in l.runs)
            out.append(f'<text x="{n(x)}" y="{n(base)}"{anchor} xml:space="preserve">{spans}</text>')
            y += l.height
        return f'<g id="{s.id}">{"".join(out)}</g>'

    def _svg_icon(self, s):
        d, out = s.data, []
        if d["badge"]:
            stroke = f' stroke="{d["badge_stroke"]}" stroke-width="0.6"' if d["badge_stroke"] else ""
            out.append(f'<rect x="{n(s.x)}" y="{n(s.y)}" width="{n(s.w)}" height="{n(s.h)}" rx="{n(s.w / 2 if d["round"] else s.w * .24)}" fill="{d["badge"]}"{stroke}/>')
        g = (s.w - d["size"]) / 2
        out.append(f'<g transform="translate({n(s.x + g)} {n(s.y + g)}) scale({d["size"] / 24:.4f})" fill="none" stroke="{d["color"]}" '
                   f'stroke-width="{n(d["sw"])}" stroke-linecap="round" stroke-linejoin="round">{icon_body(d["name"])}</g>')
        return f'<g id="{s.id}">{"".join(out)}</g>'

    def _svg_path(self, s):
        d = s.data
        k = s.w / d["view"][0]
        stroke = f' stroke="{d["stroke"]}" stroke-width="{n(d["sw"] / k)}" stroke-linecap="{d["cap"]}" stroke-linejoin="round"' if d["stroke"] else ""
        dash = f' stroke-dasharray="{" ".join(n(v / k) for v in d["dash"])}"' if d["dash"] else ""
        return f'<path id="{s.id}" transform="translate({n(s.x)} {n(s.y)}) scale({k:.5f})" d="{d["d"]}" fill="{d["fill"] or "none"}"{stroke}{dash}/>'

    def _svg_arrow(self, s):
        d = s.data
        track, heads = arrow_parts(d)
        dash = f' stroke-dasharray="{" ".join(map(n, d["dash"]))}"' if d["dash"] else ""
        out = [f'<path d="{track}" fill="none" stroke="{d["color"]}" stroke-width="{n(d["sw"])}" stroke-linejoin="round"{dash}/>']
        out += [f'<path d="M{" L".join(f"{n(x)} {n(y)}" for x, y in h)}Z" fill="{d["color"]}"/>' for h in heads]
        says = f'<title>{esc(d["says"])}</title>' if d["says"] else ""
        return f'<g id="{s.id}">{says}{"".join(out)}</g>'

    def _svg_ring(self, s):
        d, i = s.data, s.data["sw"] / 2
        r = (s.h - d["sw"]) / 2
        shape = f'x="{n(s.x + i)}" y="{n(s.y + i)}" width="{n(s.w - 2 * i)}" height="{n(s.h - 2 * i)}" rx="{n(r)}" fill="none"'
        clips, use = "", ["", ""]
        if d["over"]:                                # the gap ends a little earlier than the ring, so that no seam is left
            for k, less in enumerate((1.5, 0)):
                clips += (f'<clipPath id="{s.id}-clip{k}"><rect x="{n(s.x + s.w - d["over"] + less)}" y="{n(s.y - d["gap"])}" '
                          f'width="{n(d["over"] + d["gap"] - less)}" height="{n(s.h / 2 + d["gap"] - less)}"/></clipPath>')
                use[k] = f' clip-path="url(#{s.id}-clip{k})"'
        return (f'{clips}<g id="{s.id}"><rect {shape} stroke="{self.paper}" stroke-width="{n(d["sw"] + 2 * d["gap"])}"{use[0]}/>'
                f'<rect {shape} stroke="{d["color"]}" stroke-width="{n(d["sw"])}"{use[1]}/></g>')

    def _svg_step(self, s):
        r, size = s.w / 2, 6.0 if len(s.data["number"]) == 1 else 5.5
        return (f'<g id="{s.id}"><circle cx="{n(s.x + r)}" cy="{n(s.y + r)}" r="{n(r)}" fill="{s.data["color"]}"/>'
                f'<text x="{n(s.x + r)}" y="{n(s.y + r + 0.349 * size)}" font-size="{size}" font-weight="700" fill="#FFFFFF" '
                f'text-anchor="middle">{s.data["number"]}</text></g>')

    # --- checks -------------------------------------------------------------------
    def check(self):
        """Every problem that can be found without looking at the picture."""
        found = list(self.problems)
        texts, y0 = [], 0
        for s in self.shapes:
            if s.kind == "text":
                y0 = s.y
                for l in s.data["lines"]:
                    left = {"left": s.x, "center": s.x + (s.w - l.width) / 2, "right": s.x + s.w - l.width}[s.data["align"]]
                    mid = y0 + l.height / 2
                    size = max(r.size for r in l.runs)
                    texts.append((s.id, left, mid - 0.40 * size, left + l.width, mid + 0.52 * size))
                    y0 += l.height
            if s.kind in ("text", "box", "icon", "step") and not (0 <= s.x and s.x + s.w <= self.W + .01 and 0 <= s.y and s.y + s.h <= self.H + .01):
                found.append(f"{s.id} leaves the page")
        solid = [(s.id, s.x, s.y, s.x + s.w, s.y + s.h) for s in self.shapes if s.kind in ("icon", "step")]
        for i, a in enumerate(texts):
            for b in texts[i + 1:] + solid:
                if a[0] != b[0] and overlap(a, b):
                    found.append(f"{a[0]} collides with {b[0]}")
        for i, a in enumerate(solid):
            found += [f"{a[0]} collides with {b[0]}" for b in solid[i + 1:] if overlap(a, b)]
        cards = [(s.id, s.x, s.y, s.x + s.w, s.y + s.h) for s in self.shapes if s.kind == "box" and s.layer == 2]
        arrows = [s for s in self.shapes if s.kind == "arrow"]
        for i, s in enumerate(arrows):
            for p, q in segments(s):
                hit = (min(p[0], q[0]) - .6, min(p[1], q[1]) - .6, max(p[0], q[0]) + .6, max(p[1], q[1]) + .6)
                found += [f"{s.id} runs through the text of {t[0]}" for t in texts if overlap((s.id, *hit), t)]
                found += [f"{s.id} runs through {c[0]}" for c in cards if overlap((s.id, *hit), (c[0], c[1] + .8, c[2] + .8, c[3] - .8, c[4] - .8))
                          and c[0] not in s.data["may_cross"]]
                for other in arrows[i + 1:]:
                    if other.id not in s.data["may_cross"] and any(cross(p, q, a, b) for a, b in segments(other)):
                        found.append(f"{s.id} crosses {other.id}")
        return sorted(set(found))


class Letters:
    """Text as shapes. Each letter is drawn once, and used wherever it stands."""
    def __init__(self):
        import uharfbuzz
        self.hb, self.fonts, self.drawn = uharfbuzz, {}, {}

    def font(self, key):
        if key not in self.fonts:
            table = TTFont(HERE / "fonts" / f"{FILES[key]}.woff2")
            table.flavor, plain = None, io.BytesIO()
            table.save(plain)
            self.fonts[key] = table, table.getGlyphSet(), self.hb.Font(self.hb.Face(plain.getvalue()))
        return self.fonts[key]

    def set(self, l, x, base, align):
        placed, at = [], 0.0
        for r in l.runs:
            table, glyphs, font = self.font((r.family, r.weight))
            k, buffer = r.size / table["head"].unitsPerEm, self.hb.Buffer()
            buffer.add_str(r.text)
            buffer.guess_segment_properties()
            self.hb.shape(font, buffer, {"liga": False, "clig": False})
            for info, position in zip(buffer.glyph_infos, buffer.glyph_positions):
                name = table.getGlyphName(info.codepoint)
                key = f"{r.family[0]}{r.weight}-{info.codepoint}"
                if key not in self.drawn:
                    pen = SVGPathPen(glyphs, ntos=lambda v: str(round(v)))
                    glyphs[name].draw(pen)
                    self.drawn[key] = pen.getCommands()
                if self.drawn[key]:
                    placed.append((r.color, k, at + position.x_offset * k, key))
                at += position.x_advance * k + r.tracking * r.size
        left = {"left": x, "center": x - at / 2, "right": x - at}[align]
        out = []
        for color in dict.fromkeys(c for c, *_ in placed):
            out.append(f'<g fill="{color}">' + "".join(f'<use href="#{key}" transform="translate({n(left + dx)} {n(base)}) scale({k:.5f} {-k:.5f})"/>'
                                                       for c, k, dx, key in placed if c == color) + "</g>")
        return "".join(out)

    def defs(self):
        return "".join(f'<path id="{key}" d="{d}"/>' for key, d in self.drawn.items() if d)


def n(v):
    text = f"{v:.2f}".rstrip("0").rstrip(".")
    return "0" if text in ("-0", "") else text


def esc(text):
    return html.escape(str(text), quote=True)


def overlap(a, b, slack=0.15):
    return a[1] < b[3] - slack and b[1] < a[3] - slack and a[2] < b[4] - slack and b[2] < a[4] - slack


def segments(s):
    pts = s.data["points"]
    return list(zip(pts, pts[1:]))


def cross(p, q, a, b):
    def side(u, v, w):
        return (v[0] - u[0]) * (w[1] - u[1]) - (v[1] - u[1]) * (w[0] - u[0])
    return side(p, q, a) * side(p, q, b) < 0 and side(a, b, p) * side(a, b, q) < 0


def arrow_parts(d):
    """The line with rounded bends, cut short under its heads, and the heads as triangles."""
    pts, heads = list(d["points"]), []

    def head(tip, before):
        length, half = (3.4 + 1.5 * d["sw"]) * d.get("big", 1), (1.35 + 0.8 * d["sw"]) * d.get("big", 1)
        dx, dy = tip[0] - before[0], tip[1] - before[1]
        size = (dx * dx + dy * dy) ** .5
        ux, uy = dx / size, dy / size
        bx, by = tip[0] - ux * length, tip[1] - uy * length
        heads.append([tip, (bx - uy * half, by + ux * half), (bx + uy * half, by - ux * half)])
        return tip[0] - ux * length * .7, tip[1] - uy * length * .7
    if d["head"]:
        pts[-1] = head(pts[-1], pts[-2])
    if d["tail"]:
        pts[0] = head(pts[0], pts[1])
    track = f"M{n(pts[0][0])} {n(pts[0][1])}"
    for before, here, after in zip(pts, pts[1:], pts[2:]):
        def towards(p):
            dx, dy = p[0] - here[0], p[1] - here[1]
            size = (dx * dx + dy * dy) ** .5
            step = min(d["bend"], size / 2)
            return here[0] + dx / size * step, here[1] + dy / size * step
        a, b = towards(before), towards(after)
        track += f" L{n(a[0])} {n(a[1])} Q{n(here[0])} {n(here[1])} {n(b[0])} {n(b[1])}"
    return track + f" L{n(pts[-1][0])} {n(pts[-1][1])}", heads
