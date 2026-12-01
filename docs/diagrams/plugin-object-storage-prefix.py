"""Show where Object storage prefix fits in the Quivr pipeline."""

from helpers.plugin_position import source_position


if __name__ == "__main__":
    source_position(
        __file__,
        "A prefix selects files",
        "prefix",
        "Read matching objects",
        "Object storage prefix",
        "The prefix plugin brings files under a bucket prefix into Quivr to be read and indexed.",
    )
