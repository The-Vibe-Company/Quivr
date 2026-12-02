"""Manifest-backed data and navigation for the Mintlify plugin catalog."""
import json
import pathlib
import re
import tomllib

from docs import _lines_outside_fences

CATALOG = 'scripts/plugin_catalog.toml'
SNIPPETS = 'snippets/plugins'
ROLES = ('Sources', 'Formats', 'Embedding', 'Search', 'Alerts')
MATURITIES = ('stable', 'beta', 'experimental', 'superseded', 'local only')
SECTIONS = ('What it does', 'Before you start', 'Enable it', 'Use it', 'Settings',
            'What it produces', 'Limits and troubleshooting', 'Related plugins')
SOURCE = 'https://github.com/The-Vibe-Company/quivr/tree/main/plugins'


class CatalogError(ValueError):
    """An input that prevents the plugin catalog from being generated."""


JSON_TYPES = {str: 'string', int: 'integer', bool: 'boolean', float: 'number',
              list: 'array', dict: 'object', type(None): 'null'}


def _conditional_requirements(schema):
    """Collect simple 'if key equals value, then require keys' rules."""
    required = {}
    for clause in (schema, *schema.get('allOf', [])):
        if not isinstance(clause, dict):
            continue
        condition = clause.get('if', {})
        fields = condition.get('properties', {}) if isinstance(condition, dict) else {}
        when = clause.get('then', {})
        if len(fields) != 1 or not isinstance(when, dict):
            continue
        key, rule = next(iter(fields.items()))
        if key in condition.get('required', []) and isinstance(rule, dict) and 'const' in rule:
            for name in when.get('required', []):
                required.setdefault(name, []).append({'key': key, 'value': rule['const']})
    return required


def _settings(schema, prefix=''):
    """Read named fields. Required is relative to each field's parent object."""
    if not isinstance(schema, dict):
        return
    conditional = _conditional_requirements(schema)
    for name, field in sorted(schema.get('properties', {}).items()):
        key = prefix + name
        if isinstance(field, bool):
            yield {'key': key, 'type': 'Any' if field else 'Forbidden', 'required': name in schema.get('required', [])}
            continue
        values = [field['const']] if 'const' in field else field.get('enum', [])
        inferred = sorted({JSON_TYPES[type(value)] for value in values})
        kind = field.get('type', inferred or 'Any')
        yield {
            'key': key,
            'type': ' or '.join(kind) if isinstance(kind, list) else kind,
            'required': name in schema.get('required', []),
            **({'requiredWhen': conditional[name]} if name in conditional else {}),
            **({'allowedValues': values} if values else {}),
            **({'default': field['default']} if 'default' in field else {}),
        }
        yield from _settings(field, key + '.')
        yield from _settings(field.get('items'), key + '[].')


def _read_plugins(root, catalog):
    import yaml

    folders = {path.name for path in (root / 'plugins').glob('*') if path.is_dir()}
    missing = sorted(folders - catalog.keys())
    extra = sorted(catalog.keys() - folders)
    if missing or extra:
        issues = [f'add catalog entries for {", ".join(missing)}'] if missing else []
        if extra:
            issues.append(f'remove entries without plugin directories: {", ".join(extra)}')
        raise CatalogError('; '.join(issues))
    plugins = []
    ids, slugs = set(), {'index'}
    for directory, editorial in catalog.items():
        path = root / 'plugins' / directory / 'quivr-plugin.yaml'
        try:
            manifest = yaml.safe_load(path.read_text(encoding='utf-8'))
            plugin_id = manifest['id']
            slug = editorial.get('slug', directory)
            if not re.fullmatch(r'[a-z0-9][a-z0-9._-]*', plugin_id) or plugin_id in ids:
                raise ValueError(f'invalid or duplicate plugin ID {plugin_id!r}')
            if not re.fullmatch(r'[a-z0-9][a-z0-9-]*', slug) or slug in slugs:
                raise ValueError(f'invalid or duplicate page slug {slug!r}')
            if editorial['role'] not in ROLES or editorial['maturity'] not in MATURITIES:
                raise ValueError('choose a role and maturity used by the catalog')
            for key in ('name', 'summary', 'needs', 'availability'):
                if not isinstance(editorial[key], str) or not editorial[key].strip():
                    raise ValueError(f'{key} must be nonempty text')
            if not isinstance(editorial['enabled_by_default'], bool):
                raise ValueError('enabled_by_default must be a boolean')
            contributions = manifest['contributions']
            kinds = contributions.get('connector', {}).get('kinds', {})
            plugins.append({
                **editorial,
                'slug': slug,
                'id': plugin_id,
                'version': manifest['version'],
                'apiRange': manifest['compatibility']['plugin_api'],
                'contributions': sorted(contributions),
                'source': f'{SOURCE}/{directory}',
                'settings': list(_settings(manifest.get('configuration', {}).get('schema', {}))),
                'sources': [
                    {'kind': name, 'settings': list(_settings(kind.get('config_schema', {}))),
                     'intervalSeconds': kind.get('default_interval_seconds')}
                    for name, kind in sorted(kinds.items())
                ],
                'secrets': sorted(secret['name'] for secret in manifest.get('secrets', [])),
            })
        except (KeyError, TypeError, AttributeError, ValueError, OSError, yaml.YAMLError) as error:
            raise CatalogError(f'{directory}: {error}') from error
        ids.add(plugin_id)
        slugs.add(slug)
    return sorted(plugins, key=lambda plugin: (ROLES.index(plugin['role']), plugin['name'].casefold()))


def _read(root):
    catalog_path = root / CATALOG
    if not catalog_path.exists() and not (root / 'plugins').is_dir():
        return None
    try:
        with catalog_path.open('rb') as file:
            catalog = tomllib.load(file)
    except (OSError, tomllib.TOMLDecodeError) as error:
        raise CatalogError(str(error)) from error
    return _read_plugins(root, catalog)


def _availability(plugin):
    enabled = 'Yes' if plugin['enabled_by_default'] else 'No'
    return f'{enabled} ({plugin["availability"]})'


def _index(plugins):
    lines = [
        '---', 'title: "Plugin catalog"',
        'description: "Find plugins for collecting content, reading files, search and alerts."',
        'mode: wide',
        '---', '', '{/* Generated from plugin manifests and scripts/plugin_catalog.toml. Run `make docs-site`. */}',
        '', '## Compare plugins', '',
        'A source that comes enabled still needs an instance to tell Quivr what to collect.',
        '',
        '| Plugin | Role | Maturity | Needs | Enabled by default |',
        '| --- | --- | --- | --- | --- |',
    ]
    for plugin in plugins:
        name = f'[{plugin["name"]}](/plugins/{plugin["slug"]})'
        lines.append(f'| {name} | {plugin["role"]} | {plugin["maturity"]} | {plugin["needs"]} | {_availability(plugin)} |')
    for role in ROLES:
        group = [plugin for plugin in plugins if plugin['role'] == role]
        if not group:
            continue
        lines += ['', f'## {role}', '', '<Columns cols={2}>']
        for plugin in group:
            title = json.dumps(plugin['name'], ensure_ascii=False)
            lines += [f'  <Card title={title} href="/plugins/{plugin["slug"]}">',
                      f'    {plugin["summary"]}', '  </Card>']
        lines += ['</Columns>']
    return '\n'.join(lines) + '\n'


def render(root):
    """Return site-relative paths and text for the catalog and its data."""
    plugins = _read(root)
    if plugins is None:
        return {}
    files = {'plugins/index.mdx': _index(plugins)}
    for plugin in plugins:
        data = {key: plugin[key] for key in ('id', 'version', 'apiRange', 'contributions', 'role',
                                             'maturity', 'needs', 'source', 'settings', 'sources', 'secrets')}
        files[f'{SNIPPETS}/{plugin["id"]}.mdx'] = (
            '{/* Generated from the plugin manifest and scripts/plugin_catalog.toml. Run make docs-site. */}\n\n'
            f'export const plugin = {json.dumps(data, indent=2, ensure_ascii=False)};\n'
        )
    return files


def check(root, out, config, files):
    """Yield missing, surplus or incorrectly wired plugin pages and snippets."""
    plugins = _read(root)
    if plugins is None:
        return
    groups = [{'group': 'Catalog', 'pages': ['plugins/index']}]
    for role in ROLES:
        pages = [f'plugins/{plugin["slug"]}' for plugin in plugins if plugin['role'] == role]
        if pages:
            groups.append({'group': role, 'pages': pages})
    sidebar = config.get('navigation', {}).get('groups', [])
    if [group.get('pages') for group in sidebar if group.get('group') == 'Plugins'] != [groups]:
        yield ('docs.json', 'the Plugins sidebar group must list the catalog and every plugin under its role',
               'update the Plugins sidebar group to match scripts/plugin_catalog.toml')

    expected_pages = {'plugins/index.mdx'}
    for plugin in plugins:
        page = f'plugins/{plugin["slug"]}.mdx'
        expected_pages.add(page)
        if not (out / page).is_file():
            yield (page, f'plugin {plugin["id"]} has no page', 'add a page with the plugin page template')
            continue
        text = (out / page).read_text(encoding='utf-8')
        expected_import = f'import {{ plugin }} from "/{SNIPPETS}/{plugin["id"]}.mdx"'
        lines = [line for _, line in _lines_outside_fences(text)]
        sections = tuple(line[3:] for line in lines if line.startswith('## ') and line[3:] in SECTIONS)
        header = '<PluginHeader plugin={plugin} />'
        settings = '<PluginSettings plugin={plugin} />'
        if (expected_import not in lines or sections != SECTIONS
                or header not in lines or lines.index(header) > lines.index('## What it does')
                or settings not in lines
                or not lines.index('## Settings') < lines.index(settings) < lines.index('## What it produces')):
            yield (page, f'plugin {plugin["id"]} must use its own data and the standard section order',
                   'follow the template in docs-site/plugins/rss.mdx')

    for path in sorted((out / 'plugins').glob('*.mdx')):
        page = path.relative_to(out).as_posix()
        if page not in expected_pages and f'from "/{SNIPPETS}/' in path.read_text(encoding='utf-8'):
            yield (page, 'plugin page has no catalog entry', 'add the manifest and catalog entry or remove this page')

    for path in sorted((out / SNIPPETS).glob('*.mdx')):
        if path.relative_to(out).as_posix() not in files:
            yield (path.relative_to(out).as_posix(), 'generated plugin data has no catalog entry',
                   'remove the unused generated file')
