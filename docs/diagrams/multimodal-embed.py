"""An image-capable GPU endpoint puts text and images in the same search space."""

from lib.plugin_position import draw


if __name__ == "__main__":
    draw(
        __file__,
        title="Text and images share\none search space",
        mark="one search space",
        before=("Input", "Text and images"),
        stage="Create vectors",
        plugin="multimodal.embed",
        after=("Search", "Find text and images by meaning"),
        alt=(
            "With a GPU endpoint, EmbeddingGemma 2 puts text and images in a shared space "
            "for search by meaning."
        ),
    )
