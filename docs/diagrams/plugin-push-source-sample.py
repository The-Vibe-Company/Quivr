"""Show where Push source sample fits in the Quivr pipeline."""

from helpers.plugin_position import source_position


if __name__ == "__main__":
    source_position(
        __file__,
        "Scripts push records",
        "push",
        "Receive a JSON request",
        "Local push source",
        "The push sample receives text records from a script so Quivr can read and index them.",
    )
