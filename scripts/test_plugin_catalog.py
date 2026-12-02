"""Manifest inputs, generated site files and the docs gate at their public seam."""
import json
import unittest

import mintlify_site as site
from test_docs import tmpdir
from test_mintlify import SiteRepo


class PluginCatalog(unittest.TestCase):
    def seed(self, tmp):
        repo = SiteRepo(tmp)
        repo.write('scripts/plugin_catalog.toml', '''
[feed]
name = "Feed source"
role = "Sources"
summary = "Collect items from a feed."
maturity = "stable"
needs = "Feed URL"
enabled_by_default = false
availability = "Manual pin"
''')
        manifest = '''
id: example.feed
version: 1.2.3
compatibility: {plugin_api: ">=0.5.0 <1.0.0"}
contributions:
  connector:
    kinds:
      feed:
        default_interval_seconds: 90
        config_schema:
          required: [url]
          properties:
            url: {type: string}
            use_cache: {type: boolean, default: false}
            cache_mode: {const: disk}
          if: {properties: {use_cache: {const: true}}, required: [use_cache]}
          then: {required: [cache_mode]}
configuration:
  schema: true
secrets:
  - name: FEED_TOKEN
'''
        repo.write('plugins/feed/quivr-plugin.yaml', manifest)
        repo.write('docs-site/plugins/feed.mdx', '''---
title: "Feed source"
description: "Collect items from a feed."
---

import { plugin } from "/snippets/plugins/example.feed.mdx"

<PluginHeader plugin={plugin} />

## What it does

## Before you start

## Enable it

## Use it

## Settings

<PluginSettings plugin={plugin} />

## What it produces

## Limits and troubleshooting

## Related plugins
''')
        config = repo.root / 'docs-site/docs.json'
        nav = json.loads(config.read_text())
        nav['navigation']['groups'].append({'group': 'Plugins', 'pages': [
            {'group': 'Catalog', 'pages': ['plugins/index']},
            {'group': 'Sources', 'pages': ['plugins/feed']},
        ]})
        config.write_text(json.dumps(nav))
        return repo, manifest

    def test_manifest_edit_makes_public_plugin_data_stale_until_it_is_regenerated(self):
        with tmpdir() as tmp:
            repo, manifest = self.seed(tmp)
            site.write(tmp)
            self.assertEqual(repo.rules(), [])
            out = repo.root / 'docs-site'
            data_path = out / 'snippets/plugins/example.feed.mdx'
            data = json.loads(data_path.read_text().split('export const plugin = ', 1)[1].strip().removesuffix(';'))
            self.assertEqual(data['apiRange'], '>=0.5.0 <1.0.0')
            self.assertEqual(data['version'], '1.2.3')
            self.assertEqual(data['contributions'], ['connector'])
            self.assertEqual(data['secrets'], ['FEED_TOKEN'])
            self.assertEqual(data['settings'], [])
            self.assertEqual(data['sources'][0]['settings'], [
                {'key': 'cache_mode', 'type': 'string', 'required': False, 'allowedValues': ['disk'],
                 'requiredWhen': [{'key': 'use_cache', 'value': True}]},
                {'key': 'url', 'type': 'string', 'required': True},
                {'key': 'use_cache', 'type': 'boolean', 'required': False, 'default': False},
            ])
            catalog = (out / 'plugins/index.mdx').read_text()
            self.assertIn('| [Feed source](/plugins/feed) | Sources | stable | Feed URL | No (Manual pin) |', catalog)
            self.assertIn('<Card title="Feed source" href="/plugins/feed">', catalog)

            repo.write('plugins/feed/quivr-plugin.yaml', manifest.replace('1.2.3', '2.0.0'))
            self.assertEqual(repo.rules(), [('stale-docs-site', 'docs-site/snippets/plugins/example.feed.mdx')])
            site.write(tmp)
            self.assertIn('"version": "2.0.0"', data_path.read_text())
            self.assertEqual(repo.rules(), [])

    def test_docs_gate_requires_a_page_and_a_catalog_entry_for_each_plugin_directory(self):
        with tmpdir() as tmp:
            repo, manifest = self.seed(tmp)
            site.write(tmp)
            self.assertEqual(repo.rules(), [])
            page = 'docs-site/plugins/feed.mdx'
            (repo.root / page).unlink()
            self.assertIn(('site-plugin-catalog', page), repo.rules())

            (repo.root / 'plugins/feed/quivr-plugin.yaml').unlink()
            (repo.root / 'plugins/feed').rmdir()
            repo.write('plugins/other/quivr-plugin.yaml', manifest.replace('example.feed', 'example.other'))
            findings = repo.findings()
            self.assertTrue(any(f.rule == 'site-plugin-catalog' and 'add catalog entries for other' in f.message
                                and 'entries without plugin directories: feed' in f.message for f in findings), findings)
