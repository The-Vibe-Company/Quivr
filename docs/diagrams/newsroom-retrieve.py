"""Articles and photos rank together.

Claim · Articles and photos rank together.
Hero · Rank articles and photos, the work of newsroom.retrieve.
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
        title='Articles and photos\nrank together',
        mark='rank together',
        before=('Indexed archive', None),
        stage='Rank articles and photos',
        plugin='newsroom.retrieve',
        after=('Search results', None),
        alt='Newsroom search takes indexed articles and photos and ranks them for the results list.',
    )
