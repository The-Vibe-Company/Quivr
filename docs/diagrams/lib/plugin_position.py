"""Highlight one plugin's job between the input and output of its stage.

Claim · Each plugin changes what Quivr can search.
Hero · The work this plugin does.
Device · A vertical path from the input, through the plugin, to the output.
Voice · A hand-lettered takeaway above the path.
Format and plan · Square, with the active stage at the center.
Depths · Claim first, path next, exact plugin ID last.
Colour · Lavender identifies this plugin's stage. Grey marks its surroundings.
"""

import argparse
from pathlib import Path
import sys

ROOT = Path(__file__).resolve().parents[3]
SKILL = ROOT / ".agents/skills/design-excalidraw-tools"
sys.path[:0] = [str(SKILL / directory) for directory in ("scripts", "assets")]

import signature as design
from excalikit import Palette, set_palette


def draw(generator, *, title, mark, before, stage, plugin, after, alt):
    parser = argparse.ArgumentParser(description=title.replace("\n", " "))
    parser.add_argument("--out", type=Path, default=Path(generator).with_suffix(".excalidraw"))
    output = parser.parse_args().out

    scene, frame, _ = design.setup("square", style="signature", mood="lavender")
    set_palette({"accent": "#5b3fd6", "grey": "#51495e"})
    design.claim_title(scene, frame, title, mark=mark, size=76)

    design.station(scene, 244, 299, 592, 104, *before, size=36)
    scene.arrow(540, 415, 540, 458, Palette.MID, 3)
    design.hero(scene, 128, 476, 824, 270, stage, word_size=72, align="center")
    scene.text(540, 639, plugin, 34, Palette.GREY, align="center")
    scene.arrow(540, 759, 540, 835, Palette.ACCENT, 3)
    design.station(scene, 244, 852, 592, 104, *after, size=36)

    design.finish(scene, frame, str(output), alt=alt)
