"""Quivr checks discovery before a contribution call.

Claim · Quivr checks the plugin before calling it.
Hero · The contribution call that reaches the handler.
Device · Discovery leads to the call, with readiness shown on its own.
Voice · A hand-lettered claim and direct labels for the three HTTP requests.
Format and plan · Wide, with checks on the left and the call on the right.
Depths · Claim at a glance, discovery-to-call path next, HTTP routes last.
Colour · Lavender marks the call. Grey keeps the checks in the background.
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
    design.claim_title(
        scene, frame, "Quivr checks the plugin before calling it", mark="checks the plugin", size=56
    )

    design.station(scene, 64, 209, 530, 125, "Readiness probe", "GET /v0/health", size=42)
    design.station(scene, 64, 424, 530, 125, "Match the manifest", "GET /v0/discovery", size=42)

    design.hero(scene, 746, 280, 790, 385, "Run the handler", kicker="Contribution call", word_size=86)
    scene.text(791, 540, "POST /v0/contributions/…", 37, Palette.GREY)
    scene.arrow(605, 486, 735, 486, Palette.ACCENT, 4)

    design.finish(
        scene,
        frame,
        str(output),
        alt=(
            "A readiness probe checks health. Quivr checks discovery against the pinned manifest "
            "before sending a contribution request."
        ),
        long=(
            "Readiness probes use GET /v0/health. Quivr checks GET /v0/discovery against the "
            "pinned manifest before it sends a contribution POST and the plugin runs its handler."
        ),
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
