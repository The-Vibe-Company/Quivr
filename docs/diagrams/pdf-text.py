"""PDF text reads pages between file upload and search."""

from lib.plugin_position import draw


if __name__ == "__main__":
    draw(
        __file__,
        title="PDF pages become\nsearchable text",
        mark="searchable text",
        before=("Input", "PDF with selectable text"),
        stage="Extract page text",
        plugin="pdf-text",
        after=("Search", "Find words from the pages"),
        alt=(
            "PDF text extracts selectable text from PDF pages so you can search for words "
            "on them."
        ),
    )
