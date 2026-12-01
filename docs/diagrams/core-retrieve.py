"""Core search ranks indexed matches.

Claim · Core search ranks indexed matches.
Hero · Rank matches, the work of core.retrieve.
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
        title='Core search ranks\nindexed matches',
        mark='indexed matches',
        before=('Indexed matches', None),
        stage='Rank matches',
        plugin='core.retrieve',
        after=('Search results', None),
        alt='Core search takes candidates from the index and ranks them for the results list.',
    )
