"""Quivr scales the API and workers independently.

Claim · Quivr scales the API and workers independently.
Hero · The two roles inside the deployment, each with its own replicas.
Device · A request path into the API and a shared dependency group.
Voice · A hand-lettered claim and a short note on the shared services.
Format and plan · Wide, with incoming traffic left, Quivr in the middle and dependencies right.
Depths · Read the claim and two roles, follow the connections, then scan the named services.
Colour · Lavender marks the Quivr processes. Violet highlights the application request path.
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
    design.claim_title(scene, frame, "Scale the API and workers independently", mark="independently", size=56)

    design.station(scene, 64, 310, 300, 114, "TLS proxy", "Application traffic", size=34)
    scene.arrow(374, 367, 452, 367, Palette.ACCENT, 3)

    design.hero(scene, 462, 195, 530, 495, "Quivr", word_size=76)
    scene.text(503, 340, "API replicas", 40, Palette.INK)
    scene.text(503, 400, "Serve search and writes", 32, Palette.GREY)
    scene.text(503, 512, "Worker replicas", 40, Palette.INK)
    scene.text(503, 572, "Process background work", 32, Palette.GREY)

    scene.arrow(1002, 440, 1159, 440, Palette.MID, 3)
    scene.text(1196, 236, "Shared services", 40, Palette.INK)
    for y, label in (
        (323, "PostgreSQL"),
        (384, "Temporal"),
        (445, "Weaviate"),
        (506, "S3 storage"),
        (567, "Plugins"),
    ):
        scene.text(1196, y, label, 34, Palette.MID)

    design.finish(
        scene,
        frame,
        str(output),
        alt=(
            "A TLS proxy fronts the API. API and worker replicas share PostgreSQL, Temporal, Weaviate, S3 storage and plugins."
        ),
        long=(
            "A TLS proxy accepts application traffic and forwards it to Quivr's API. "
            "API replicas serve search and writes. Worker replicas process background jobs. "
            "The two roles scale independently and use the same backing services."
        ),
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
