"""A ferry notice becomes searchable.
Claim · Quivr prepares searchable passages from one submission.
Hero · Searchable passages. Device · A three-stop path.
Voice · A ferry notice moves through the stages.
Format and plan · Wide, with the result on the right.
Depths · Claim, then stops, then the content at each stop.
Colour · Violet points to searchable passages.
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

    design.claim_title(scene, frame, "A ferry notice becomes searchable", mark="searchable", size=56)
    design.station(scene, 64, 237, 470, 131, "Submit the ferry notice", "Quivr returns a receipt", size=33)
    design.station(scene, 64, 503, 470, 155, "Read the document", "Title, body and other parts", size=33)
    design.hero(scene, 740, 272, 790, 300, "Searchable passages",
                kicker="Ready to find", word_size=74)
    scene.text(795, 481, "Quivr indexes passages cut from the parts.", 31, Palette.INK)
    scene.arrow(299, 382, 299, 489, Palette.MID, 3)
    scene.arrow(550, 580, 725, 422, Palette.ACCENT, 4, via=[(650, 580), (650, 422)])

    design.finish(
        scene,
        frame,
        str(output),
        alt="A ferry notice goes from submission and receipt to a version with parts, then to searchable passages.",
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
