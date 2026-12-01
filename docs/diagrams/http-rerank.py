"""Your service scores the shortlist.

Claim · Your service scores the shortlist.
Hero · Reorder matches, the work of http.rerank.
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
        title='Your service scores\nthe shortlist',
        mark='scores',
        before=('Core search shortlist', None),
        stage='Reorder matches',
        plugin='http.rerank',
        after=('Search results', None),
        alt="The HTTP reranker reorders Core search's shortlist using scores from your service.",
    )
