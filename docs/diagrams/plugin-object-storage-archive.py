"""Show where Object storage archive fits in the Quivr pipeline."""

from helpers.plugin_position import source_position


if __name__ == "__main__":
    source_position(
        __file__,
        "Archives yield files",
        "Archives",
        "Unpack ZIP or tar.gz",
        "Object storage archive",
        "The archive plugin brings individual files from bucket archives into Quivr to be read and indexed.",
    )
