"""Show where RSS and Atom feeds fits in the Quivr pipeline."""

from helpers.plugin_position import source_position


if __name__ == "__main__":
    source_position(
        __file__,
        "Feeds reach search",
        "Feeds",
        "Poll a feed URL",
        "RSS and Atom feeds",
        "The RSS plugin brings feed entries into Quivr to be read and indexed for search and alerts.",
    )
