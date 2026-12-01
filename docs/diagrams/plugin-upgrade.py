"""Save a plan before switching plugins.

Claim · A saved plan gives you a way back.
Hero · The active switch, where the new build starts handling requests.
Device · Three stops with a return arrow to the saved plan.
Voice · Use the saved plan if the switch causes errors.
Format and plan · Wide, with a left-to-right path and rollback below.
Depths · See the switch first, then its prerequisites and the rollback path.
Colour · Lavender and violet identify the switch and its return path.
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
    design.claim_title(scene, frame, "A saved plan gives you a way back", mark="a way back", size=58)

    design.station(scene, 64, 310, 343, 126, "Save the plan", "Keep the old build", size=34)
    design.station(scene, 484, 310, 375, 126, "Validate the build", "Register it first", size=34)
    design.hero(scene, 956, 235, 573, 276, "Activate", kicker="switch to the new build", word_size=76)

    scene.arrow(419, 373, 472, 373, Palette.MID, 3)
    scene.arrow(871, 373, 944, 373, Palette.ACCENT, 3)
    scene.arrow(1242, 521, 237, 448, Palette.ACCENT, 3, via=[(1242, 648), (237, 648)])
    scene.text(491, 548, "Roll back if the new build fails in service", 35, Palette.ACCENT)

    design.finish(
        scene,
        frame,
        str(output),
        alt="Save the current plan, validate and activate the new plugin, then restore the saved plan if the new plugin fails.",
        long="Keep the old build reachable at its recorded address so Quivr can verify it during rollback.",
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
