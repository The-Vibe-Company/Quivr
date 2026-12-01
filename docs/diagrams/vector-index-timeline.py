"""A rebuild prepares a replacement index before search switches.

Claim · A rebuild prepares an index before switching search.
Hero · The validated replacement starts serving searches.
Device · Two timelines compare the work and result of backfill and rebuild.
Voice · The rebuild switch comes after validation.
Format and plan · Wide, stacked lanes with matching time steps.
Depths · Read the cutover, then compare the two paths, then read each step.
Colour · Lavender and violet identify the rebuild switch.
"""

import argparse
from pathlib import Path
import sys

SKILL = Path(__file__).resolve().parents[2] / ".agents/skills/design-excalidraw-tools"
sys.path[:0] = [str(SKILL / directory) for directory in ("scripts", "assets")]

import signature as design
from excalikit import Palette, set_palette


def draw(output):
    scene, frame, _ = design.setup("wide", style="signature", mood="lavender")
    set_palette({"accent": "#5b3fd6"})
    design.claim_title(scene, frame, "A rebuild prepares a replacement index", mark="replacement index", size=69)

    design.station(scene, 64, 205, 336, 120, "Backfill", "Existing index", size=32)
    design.station(scene, 490, 205, 389, 120, "Add vectors", "Fill older documents", size=32)
    design.station(scene, 970, 205, 465, 120, "Check coverage", "Promote if needed", size=32)
    scene.arrow(412, 265, 478, 265, Palette.MID, 3)
    scene.arrow(891, 265, 958, 265, Palette.MID, 3)

    design.station(scene, 64, 488, 336, 120, "Rebuild", "Use stored content", size=32)
    design.station(scene, 490, 488, 389, 120, "Build a new index", "Check the new index", size=32)
    design.hero(scene, 970, 396, 556, 305, "Switch search", kicker="after validation", word_size=58)
    scene.arrow(412, 548, 478, 548, Palette.MID, 3)
    scene.arrow(891, 548, 958, 548, Palette.ACCENT, 3)

    design.finish(
        scene,
        frame,
        str(output),
        alt="A backfill fills the existing index. A rebuild prepares and validates a replacement, then switches search to it.",
        long="Backfill fills missing vectors. Promote the filled space only when switching to a new served space of the same plugin. Rebuild uses stored content and artifacts, then activates the validated replacement.",
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
