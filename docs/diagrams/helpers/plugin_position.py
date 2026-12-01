"""Show a source plugin at the start of the Quivr pipeline.

Claim · The source delivers content that Quivr can use for search and alerts.
Hero · The collection step, named for the input each plugin handles.
Device · A vertical path from the highlighted source through grey processing steps.
Voice · A hand-lettered claim above the path.
Format and plan · Square, with large text for plugin pages on phones.
Depths · Source at a glance, steps on a closer look, plugin name in the hero.
Colour · Lavender marks the source, and violet marks its handoff to the pipeline.
"""

import argparse
from pathlib import Path
import sys

ROOT = Path(__file__).resolve().parents[3]
SKILL = ROOT / ".agents/skills/design-excalidraw-tools"
sys.path[:0] = [str(SKILL / directory) for directory in ("scripts", "assets")]

import signature as design
from excalikit import Palette, set_palette


def source_position(generator, claim, mark, action, name, alt):
    parser = argparse.ArgumentParser(description=claim)
    parser.add_argument("--out", type=Path, default=Path(generator).with_suffix(".excalidraw"))
    args = parser.parse_args()

    scene, frame, _ = design.setup("square", mood="lavender")
    set_palette({"accent": "#5b3fd6"})
    design.claim_title(scene, frame, claim, mark=mark, size=88)
    design.hero(scene, 80, 218, 920, 252, action, word_size=68, align="center")
    scene.text_mid(540, 398, name, 40, Palette.GREY, align="center")

    for y, label in ((540, "Read content"), (700, "Build the index"), (860, "Search and alerts")):
        design.station(scene, 218, y, 644, 100, label, color=Palette.GREY, size=42)

    scene.arrow(540, 480, 540, 530, Palette.ACCENT, 4)
    scene.arrow(540, 650, 540, 690, Palette.MID, 4)
    scene.arrow(540, 810, 540, 850, Palette.MID, 4)

    design.finish(scene, frame, str(args.out), alt=alt)
