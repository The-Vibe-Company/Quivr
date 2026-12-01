"""Quivr starts with the services it needs to store and search content.

Claim · One launch starts Quivr and the services it uses.
Hero · Quivr, with its API and background worker in one lavender panel.
Device · A single link to a list of companion services and what they do.
Voice · A hand-lettered claim and a short note on the two Quivr processes.
Format and plan · Wide, with the hero left and the services right.
Depths · One stack at a glance, the service names next, and their roles last.
Colour · Lavender marks Quivr. Grey holds the supporting services.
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
    design.claim_title(scene, frame, "One launch starts the search stack", mark="One launch", size=62)

    design.hero(scene, 64, 251, 590, 340, "Quivr", kicker="the engine", word_size=102)
    scene.text(106, 491, "API and worker", 40, Palette.INK)
    scene.line(670, 421, [(0, 0), (47, 0)], Palette.ACCENT, 4)
    scene.line(717, 193, [(0, 0), (0, 456)], Palette.MID, 2)

    for y, title, role in (
        (144, "PostgreSQL", "Stores records"),
        (258, "Temporal", "Tracks background work"),
        (372, "S3-compatible storage", "Stores original files"),
        (486, "Weaviate", "Indexes content for search"),
        (600, "Embedding encoder", "Represents meaning as numbers"),
    ):
        scene.line(717, y + 49, [(0, 0), (37, 0)], Palette.MID, 2)
        design.station(scene, 766, y, 770, 98, title, role, size=32)

    design.finish(
        scene,
        frame,
        str(output),
        alt="Quivr runs with PostgreSQL, Temporal, S3-compatible storage, Weaviate and an embedding encoder.",
        long=(
            "The API and background worker run with PostgreSQL for records, Temporal for "
            "background work, and S3-compatible storage for original files. The embedding encoder represents "
            "meaning as numbers, and Weaviate indexes content for search."
        ),
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
