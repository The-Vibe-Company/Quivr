"""Keyword search can find text before vectors are ready.
Claim · Keyword search opens first.
Hero · The first searchable moment. Device · A two-stop path.
Voice · The two times a reader can try a search.
Format and plan · Wide, with large keyword result and a later meaning result.
Depths · Order first, then what each search needs.
Colour · Lavender highlights the earliest search.
"""

import argparse
from pathlib import Path
import sys

ROOT = Path(__file__).resolve().parents[2]
SKILL = ROOT / ".agents/skills/design-excalidraw-tools"
sys.path[:0] = [str(SKILL / directory) for directory in ("scripts", "assets")]

import signature as design
from excalikit import Palette, set_palette, set_style


def draw(output):
    scene, frame, _ = design.setup("wide", style="signature", mood="lavender")
    set_palette({"accent": "#5b3fd6"})
    set_style({"title_min": 46})

    design.claim_title(scene, frame, "Keyword search opens first", mark="first", size=60)
    design.hero(scene, 64, 263, 697, 380, "Keyword search",
                kicker="When text passages are indexed", word_size=75)
    scene.text(113, 501, 'Try "ferry"', 34, Palette.INK)
    scene.rect(944, 319, 592, 178, Palette.WHITE, Palette.LINE, 2, radius=14)
    scene.text(966, 340, "Meaning search", 36, Palette.INK)
    scene.text(966, 389, "When vectors are indexed", 34, Palette.GREY)
    scene.text(966, 438, 'Try "boat service disruption"', 34, Palette.INK)
    scene.arrow(775, 407, 929, 407, Palette.ACCENT, 4)

    design.finish(
        scene,
        frame,
        str(output),
        alt="Text becomes searchable by keyword first, then by meaning once its vectors are indexed.",
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
