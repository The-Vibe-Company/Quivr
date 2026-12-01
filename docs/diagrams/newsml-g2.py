"""NewsML-G2 reads the XML before Quivr indexes the story."""

from lib.plugin_position import draw


if __name__ == "__main__":
    draw(
        __file__,
        title="News XML becomes\nsearchable stories",
        mark="searchable stories",
        before=("Input", "NewsML-G2 item or message"),
        stage="Read news XML",
        plugin="newsml-g2",
        after=("Search", "Find stories by their text"),
        alt=(
            "NewsML-G2 reads XML news items and messages so you can search their "
            "headlines and text."
        ),
    )
