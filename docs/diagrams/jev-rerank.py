"""Jev scores answers to your query.

Claim · Jev scores answers to your query.
Hero · Score each passage, the work of jev.rerank.
Device · Arrows from the input through the plugin to the output.
Voice · A hand-lettered claim with the plugin ID under the action.
Format and plan · Square stack.
Depths · Read the claim, follow the arrows, then identify the plugin.
Colour · Lavender marks the plugin. Violet follows the path.
"""

from lib.plugin_position import draw


if __name__ == "__main__":
    draw(
        __file__,
        title='Jev scores answers\nto your query',
        mark='scores answers',
        before=('Hybrid shortlist', None),
        stage='Score each passage',
        plugin='jev.rerank',
        after=('Search results', None),
        alt="Jev reranks Core search's shortlist before Quivr returns the results.",
    )
