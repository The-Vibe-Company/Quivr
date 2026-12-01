"""The legacy plugin turns images into vectors that a text query can match."""

from lib.plugin_position import draw


if __name__ == "__main__":
    draw(
        __file__,
        title="Text queries find images\nin the legacy index",
        mark="find images",
        before=("Input", "Image"),
        stage="Embed image regions",
        plugin="crossmodal.image",
        after=("Search", "Match images to a text query"),
        alt=(
            "The legacy image plugin embeds images or regions so text queries can find "
            "them in its index."
        ),
    )
