"""A cursor saves your place.

Claim · A cursor saves your place.
Hero · Save your cursor, the reader's result.
Device · A pair of stacked steps leads to the result.
Voice · A hand-lettered claim and a short prompt in each step.
Format and plan · Wide, with two stacked steps on the left and the result at the right.
Depths · Read the claim, follow the arrows, then read the details under each step.
Colour · Lavender highlights the result. Grey marks the supporting steps.
"""

import argparse
from pathlib import Path
import sys

ROOT = Path(__file__).resolve().parents[2]
SKILL = ROOT / ".agents/skills/design-excalidraw-tools"
sys.path[:0] = [str(SKILL / directory) for directory in ("scripts", "assets")]

import signature as design
from excalikit import Palette, set_palette


def draw(output):
    scene, frame, _ = design.setup("wide", style="signature", mood="lavender")
    set_palette({"accent": "#5b3fd6"})
    design.claim_title(scene, frame, "A cursor saves your place", mark="saves your place", size=108)

    design.station(scene, 64, 218, 610, 154, "Read changes", "One collection", size=52)
    design.station(scene, 64, 520, 610, 154, "Update your copy", "Reread documents", size=52)
    design.hero(
        scene, 932, 242, 604, 434, "Save your cursor",
        kicker="the result", word_size=64,
    )
    scene.text(974, 465, "Resume here next time", 38, Palette.INK)
    scene.arrow(369, 386, 369, 506, Palette.MID, 4)
    scene.arrow(688, 597, 918, 597, Palette.ACCENT, 4)

    design.finish(
        scene,
        frame,
        str(output),
        alt="Flow diagram showing how to read changes, update your copy and save a cursor to resume later.",
        long="Read changes. Update your copy. Resume here next time.",
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
