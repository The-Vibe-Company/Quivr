"""Serve the plugin: python3 -m alerts (quivr plugin dev runs this)."""
import logging

from .rule import classifier, plugin

logging.getLogger("alerts").warning(
    "described alerts are %s", "enabled (ALERTS_CLASSIFY_URL or TYPESAFE_API_KEY is set)" if classifier() else "disabled: neither ALERTS_CLASSIFY_URL nor TYPESAFE_API_KEY is set")
plugin.serve()
