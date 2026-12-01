"""Corrections add to one document's history.
Claim · A correction adds a version under the same document.
Hero · One record, two versions. Device · Branches from a document to its history.
Voice · Two versions of a ferry notice with their search status.
Format and plan · Wide, with the history under the original identity.
Depths · One document, then the versions and the search rule.
Colour · Lavender marks the document shared by both versions.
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

    design.claim_title(scene, frame, "Corrections add to a document’s history", mark="history", size=56)
    design.hero(scene, 400, 187, 800, 244, "Ferry notice",
                kicker="The same document", word_size=76, align="center")
    design.station(scene, 64, 508, 565, 119, "Original notice", "Remains in the history", size=36)
    design.station(scene, 971, 508, 565, 119, "Corrected notice", "Takes over in search when ready", size=36)
    scene.arrow(630, 444, 346, 494, Palette.MID, 3, via=[(630, 470), (346, 470)])
    scene.arrow(970, 444, 1253, 494, Palette.ACCENT, 4, via=[(970, 470), (1253, 470)])
    scene.text(800, 662, "Withdraw the notice to take it out of search.", 33, Palette.GREY, align="center")

    design.finish(
        scene,
        frame,
        str(output),
        alt="The original and correction share one document. Search moves to the ready correction and drops a withdrawn document.",
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
