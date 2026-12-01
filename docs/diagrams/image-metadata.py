"""Image metadata makes caption words available to search."""

from lib.plugin_position import draw


if __name__ == "__main__":
    draw(
        __file__,
        title="A photo’s caption\nmakes it findable",
        mark="caption",
        before=("Input", "JPEG, PNG or WebP"),
        stage="Read photo metadata",
        plugin="image-metadata",
        after=("Search", "Match words in the caption"),
        alt=(
            "Image metadata reads embedded photo captions so you can find a photo by "
            "words from its caption."
        ),
    )
