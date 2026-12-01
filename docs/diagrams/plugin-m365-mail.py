"""Show where Microsoft 365 mail fits in the Quivr pipeline."""

from helpers.plugin_position import source_position


if __name__ == "__main__":
    source_position(
        __file__,
        "Keep mail searchable",
        "mail",
        "Read one mail folder",
        "Microsoft 365 mail",
        "The Microsoft 365 mail plugin brings messages from one folder into Quivr for search and alerts.",
    )
