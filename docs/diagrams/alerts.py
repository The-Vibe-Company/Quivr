"""New content triggers alerts when it fits.

Claim · New content triggers alerts when it fits.
Hero · Check the rule, the work of alerts.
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
        title='New content triggers\nalerts when it fits',
        mark='triggers',
        before=('New searchable content', None),
        stage='Check the rule',
        plugin='alerts',
        after=('Matches and notices', None),
        alt='The alerts plugin checks new searchable content before Quivr stores matches and sends notices.',
    )
