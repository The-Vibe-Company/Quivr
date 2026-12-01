"""Legacy text ingestion turns passages into vectors for the existing index."""

from lib.plugin_position import draw


if __name__ == "__main__":
    draw(
        __file__,
        title="Text stays searchable\nin the legacy index",
        mark="legacy index",
        before=("Input", "Document text"),
        stage="Embed text passages",
        plugin="core.ingest",
        after=("Search", "Match passages by meaning"),
        alt=(
            "Legacy text ingestion turns passages into vectors so you can keep searching "
            "the legacy index by meaning."
        ),
    )
