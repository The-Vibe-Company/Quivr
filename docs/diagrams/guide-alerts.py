"""Alerts spot new matches.

Claim · Alerts spot new matches.
Hero · Get a match, the reader's result.
Device · Three stacked steps lead to the result.
Voice · A hand-lettered claim and a short prompt in each step.
Format and plan · Wide, with three stacked steps on the left and the result at the right.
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
    design.claim_title(scene, frame, "Alerts spot new matches", mark="new matches", size=108)

    design.station(scene, 64, 213, 610, 130, "Save a query", "Keywords", size=44)
    design.station(scene, 64, 379, 610, 130, "Turn on the alert", "Pick a destination", size=44)
    design.station(scene, 64, 545, 610, 130, "New article is ready", size=44)
    design.hero(
        scene, 932, 242, 604, 434, "Get a match",
        kicker="the result", word_size=64,
    )
    scene.text(974, 465, "Read why it matched", 42, Palette.INK)
    scene.arrow(369, 351, 369, 371, Palette.MID, 4)
    scene.arrow(369, 517, 369, 537, Palette.MID, 4)
    scene.arrow(688, 610, 918, 610, Palette.ACCENT, 4)

    design.finish(
        scene,
        frame,
        str(output),
        alt="Flow diagram showing how a saved alert finds a match after a new article is ready.",
        long="Save a query and turn on the alert. When a new article is ready and matches, read the evidence.",
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
