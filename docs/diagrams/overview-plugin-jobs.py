"""Quivr calls five kinds of plugins.
Claim · Separate services do five jobs for the engine.
Hero · Quivr. Device · A hub with five nearby stops.
Voice · Plain job labels pair with their catalog names.
Format and plan · Wide, with the engine at the center.
Depths · Engine first, then the five stops and their labels.
Colour · Lavender marks the engine that calls each service.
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

    design.claim_title(scene, frame, "Quivr calls plugins for five jobs", mark="five jobs", size=58)
    design.hero(scene, 528, 240, 544, 307, "Quivr",
                kicker="The engine", word_size=90, align="center")

    for x, y, title, name in (
        (64, 203, "Collect items", "Sources"),
        (64, 482, "Read files", "Formats"),
        (1186, 203, "Make vectors", "Embedding"),
        (1186, 482, "Rank results", "Search"),
        (627, 613, "Check matches", "Alerts"),
    ):
        design.station(scene, x, y, 346, 96, title, name, size=32)

    for x1, y1, x2, y2 in (
        (514, 310, 424, 251), (514, 477, 424, 530),
        (1086, 310, 1172, 251), (1086, 477, 1172, 530),
        (800, 561, 800, 599),
    ):
        scene.arrow(x1, y1, x2, y2, Palette.MID, 3)

    design.finish(
        scene,
        frame,
        str(output),
        alt="The Quivr engine calls five plugin kinds for sources, formats, embedding, search, and alerts.",
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
