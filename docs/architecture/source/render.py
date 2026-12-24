"""Draw the figures.

  python render.py preview     check the layouts and write pictures of all figures into out/
  python render.py all         check, then write the files into docs/architecture

Needs: pip install fonttools brotli uharfbuzz playwright pikepdf pillow, and Chrome or Playwright's own Chromium.
"""
import base64
import io
import shutil
import sys

from fontTools import subset
from fontTools.ttLib import TTFont
from playwright.sync_api import sync_playwright

from drawing import FILES, HERE, STACK
from figure import f
from overview import dark, light

OUT = HERE.parent               # docs/architecture
PREVIEW = HERE / "out"
NAME = "sanad-architecture"


def font_css():
    """The characters that the figure uses, as embedded fonts, so that a browser needs no installed font."""
    used = {}
    for s in f.shapes:
        for l in s.data.get("lines", []):
            for r in l.runs:
                used.setdefault((r.family, r.weight), set()).update(r.text)
    used.setdefault(("sans", 700), set()).update("0123456789")
    css = []
    for (family, weight), chars in sorted(used.items()):
        font = TTFont(HERE / "fonts" / f"{FILES[family, weight]}.woff2", recalcTimestamp=False)
        options = subset.Options()
        options.layout_features, options.flavor, options.name_IDs = ["kern", "mark"], "woff2", ["*"]
        tool = subset.Subsetter(options)
        tool.populate(text="".join(chars) + " ")
        tool.subset(font)
        font.flavor, data = "woff2", io.BytesIO()
        font.save(data)
        name = STACK[family].split(",")[0]
        css.append(f"@font-face{{font-family:{name};font-weight:{weight};src:url(data:font/woff2;base64,"
                   f"{base64.b64encode(data.getvalue()).decode()}) format('woff2')}}")
    return "".join(css)


def browser(p):
    chrome = shutil.which("google-chrome") or shutil.which("chromium")
    offline = ["--disable-background-networking", "--disable-component-update", "--disable-sync", "--no-first-run", "--font-render-hinting=none"]
    return p.chromium.launch(executable_path=chrome, args=offline)


def main(mode):
    problems = []
    for each in (f, light, dark):
        found = each.check()
        print(f"{each.name}: {len(each.shapes)} shapes, {len(found)} problems")
        for text in found:
            print("  -", text)
        problems += found
    svg = f.svg(font_css())
    PREVIEW.mkdir(exist_ok=True)
    for each in (light, dark):                       # the README shows these two, and there no font can be missing
        ((PREVIEW if mode == "preview" else OUT) / f"{each.name}.svg").write_text(each.svg(outlines=True), encoding="utf-8")
    page_html = f'<!doctype html><meta charset="utf-8"><style>@page{{size:{f.W}pt {f.H}pt;margin:0}}html,body{{margin:0}}svg{{display:block;width:{f.W}pt;height:{f.H}pt}}</style>{svg}'
    with sync_playwright() as p:
        b = browser(p)
        scale = 2.0 if mode == "preview" else 600 / 96
        page = b.new_page(viewport={"width": round(f.W * 96 / 72), "height": round(f.H * 96 / 72)}, device_scale_factor=scale)
        page.set_content(page_html)
        page.evaluate("document.fonts.ready")
        page.wait_for_timeout(200)
        if mode == "preview":
            page.screenshot(path=PREVIEW / "preview.png")
            for each in (light, dark):
                page.set_viewport_size({"width": each.W, "height": each.H})
                page.goto((PREVIEW / f"{each.name}.svg").as_uri())
                page.screenshot(path=PREVIEW / f"{each.name}.png")
        else:
            page.screenshot(path=OUT / f"{NAME}_600dpi.png")
            page.pdf(path=OUT / f"{NAME}.pdf", width=f"{f.W / 72}in", height=f"{f.H / 72}in", print_background=True, prefer_css_page_size=True)
        b.close()
    if mode == "all":
        finish(svg)
    return len(problems)


def finish(svg):
    import pikepdf
    from PIL import Image
    (OUT / f"{NAME}.svg").write_text(svg, encoding="utf-8")
    with pikepdf.open(OUT / f"{NAME}.pdf", allow_overwriting_input=True) as pdf:
        assert len(pdf.pages) == 1, "the figure must fit one page"
        with pdf.open_metadata() as meta:
            meta["dc:title"], meta["dc:creator"] = f.title, ["Yahia Zagad"]
            meta["dc:description"] = f.description
        pdf.docinfo["/Title"], pdf.docinfo["/Author"] = f.title, "Yahia Zagad"
        pdf.save(OUT / f"{NAME}.pdf")
    image = Image.open(OUT / f"{NAME}_600dpi.png").convert("RGB")
    image.save(OUT / f"{NAME}_600dpi.png", dpi=(600, 600))
    print("PNG", image.size)


if __name__ == "__main__":
    sys.exit(min(main(sys.argv[1] if len(sys.argv) > 1 else "preview"), 1))
