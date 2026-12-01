"""Quivr turns incoming content into search and alerts.

Claim · Quivr turns incoming content into search and alerts.
Hero · Search, where retrieval and reranking turn the index into results.
Device · A path through three preparation steps to an index with two outputs.
Voice · A hand-lettered claim and a note showing when each output runs.
Format and plan · Wide, with preparation on the left and results on the right.
Depths · Claim and search at a glance, arrows next, grey example plugin IDs last.
Colour · Lavender highlights search. Brand violet traces indexed content to its uses.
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
    design.claim_title(scene, frame, "Incoming content becomes search and alerts", mark="search and alerts", size=56)

    for y, label, plugin in (
        (211, "Sources", "Connectors · connector.rss"),
        (383, "Formats", "Normalizers · pdf-text"),
        (555, "Embedding", "multimodal.embed"),
    ):
        design.station(scene, 64, y, 416, 108, label, plugin, size=34)

    scene.arrow(272, 329, 272, 373, Palette.MID, 3)
    scene.arrow(272, 501, 272, 545, Palette.MID, 3)

    design.station(scene, 568, 555, 282, 108, "Index", "Stores vectors", size=34)
    scene.arrow(490, 609, 558, 609, Palette.MID, 3)

    design.hero(scene, 975, 195, 560, 296, "Search", kicker="when you ask", word_size=88)
    scene.text(1014, 396, "Retrieval · core.retrieve", 25, Palette.GREY)
    scene.text(1014, 431, "Reranking · jev.rerank", 25, Palette.GREY)
    design.station(scene, 975, 555, 560, 108, "Alerts", "alerts · checks new content", size=34)

    scene.arrow(860, 609, 965, 609, Palette.ACCENT, 3)
    scene.arrow(860, 586, 965, 337, Palette.ACCENT, 3, via=[(918, 586), (918, 337)])

    design.finish(
        scene,
        frame,
        str(output),
        alt="A flow from source connectors through normalizers and embedding to a shared index for search and alerts.",
        long=(
            "Connectors collect content, normalizers read its formats, and the embedding plugin turns "
            "it into vectors for the index. Search retrieves and can rerank indexed results when you "
            "ask. Alerts check new content against your rules."
        ),
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=Path(__file__).with_suffix(".excalidraw"))
    draw(parser.parse_args().out)
