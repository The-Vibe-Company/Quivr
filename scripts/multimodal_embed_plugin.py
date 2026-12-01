"""Fake-only certification and local-stack pin/search of multimodal.embed."""
import plugin_environment
import argparse
import base64
from contextlib import contextmanager
import secrets
import json
import os
import pathlib
import subprocess
import time
import urllib.request

from fake_api import Fake
import go_bin_cache
import ingestion_plugin
import ports

ROOT = pathlib.Path(__file__).resolve().parents[1]
PLUGIN = ROOT / 'plugins' / 'multimodal-embed'


@contextmanager
def signing():
    """Share one ephemeral ring with this plugin and its local engine callers."""
    previous = os.environ.get('QUIVR_ENGINE_PLUGIN_KEYS')
    ring = {'active': 'local', 'keys': [{'id': 'local',
            'secret': base64.urlsafe_b64encode(secrets.token_bytes(32)).decode().rstrip('=')}]}
    keys = json.loads(previous or '{}')
    keys.update({'multimodal.embed': ring, 'text.embed': ring})
    os.environ['QUIVR_ENGINE_PLUGIN_KEYS'] = json.dumps(keys)
    try:
        yield json.dumps(ring)
    finally:
        if previous is None:
            os.environ.pop('QUIVR_ENGINE_PLUGIN_KEYS', None)
        else:
            os.environ['QUIVR_ENGINE_PLUGIN_KEYS'] = previous


def build(directory):
    cached = go_bin_cache.ensure('quivr-multimodal-embed', PLUGIN, '.', go=os.environ.get('GO', 'go'), env=plugin_environment.inherited())
    return go_bin_cache.materialize(cached, directory.resolve() / 'multimodal-embed')


def check_committed_manifest(binary):
    """Keep the shipped EmbeddingGemma 2 declaration in step with the configure command."""
    generated = json.loads(subprocess.check_output(
        [str(binary), 'configure', str(PLUGIN / 'examples' / 'embeddinggemma-2.json')]))
    # configure embeds the absolute binary path; the checked-in package uses
    # its portable development launcher. All other declaration fields must match.
    generated['run']['command'] = ['go', 'run', '.']
    committed = json.loads((PLUGIN / 'quivr-plugin.yaml').read_text())
    if generated != committed:
        raise RuntimeError('plugins/multimodal-embed/quivr-plugin.yaml is stale; regenerate '
                           'with configure examples/embeddinggemma-2.json and set run.command to ["go", "run", "."]')


def package(binary, directory, endpoint, format):
    directory.mkdir(parents=True, exist_ok=True)
    configuration = {'format': format, 'base_url': endpoint + ('/openai/v1' if format == 'openai' else '/providers/cohere/v2'),
                     'auth': 'api-key' if format == 'cohere' else 'bearer', 'model': 'test-model', 'dimensions': 8,
                     'query_prefix': 'query: ', 'document_prefix': 'passage: ', 'title_context_parts': []}
    config = directory / 'configuration.json'
    config.write_text(json.dumps(configuration))
    manifest = directory / 'quivr-plugin.yaml'
    with manifest.open('w') as output:
        subprocess.run([str(binary), 'configure', str(config)], stdout=output, check=True)
    declaration = json.loads(manifest.read_text())
    space = next(iter(declaration['contributions']['ingestion']['spaces']))
    return manifest, configuration, space


def legacy_package(directory, endpoint):
    """Use the released text.embed declaration with only its fake URL relocated."""
    fixture = json.loads((ROOT / 'scripts/fixtures/legacy-text-embed.json').read_text())
    configuration, declaration = fixture['configuration'], fixture['manifest']
    url = endpoint + '/providers/cohere/v2'
    configuration['base_url'] = url
    declaration['configuration']['schema']['properties']['base_url']['const'] = url
    directory.mkdir(parents=True, exist_ok=True)
    manifest = directory / 'quivr-plugin.yaml'
    manifest.write_text(json.dumps(declaration))
    space = next(iter(declaration['contributions']['ingestion']['spaces']))
    return manifest, configuration, space


def certify(quivr, directory):
    started = time.monotonic()
    binary = build(directory)
    check_committed_manifest(binary)
    with Fake('embedding') as fake:
        for format in ['openai', 'cohere']:
            manifest, config, _ = package(binary, directory / format, fake.url, format)
            article = json.loads((ROOT / 'contracts/plugins/v0/fixtures/ingestion/article.json').read_text())
            article['ingestion']['configuration'] = config
            fixture = manifest.parent / 'fixture.json'
            fixture.write_text(json.dumps(article))
            report = directory / f'multimodal-embed-{format}-contract-report.json'
            log = directory / f'multimodal-embed-{format}-contract.log'
            with log.open('w') as output:
                result = subprocess.run([str(quivr), 'plugin', 'test', '--startup-timeout', '120s', '--report', str(report),
                                         '--fixture', str(fixture), str(manifest.parent)],
                                        env={**os.environ, 'EMBED_API_KEY': 'fake-key'}, stdout=output, stderr=subprocess.STDOUT)
            if result.returncode or '\nCERTIFIED' not in '\n' + log.read_text():
                raise RuntimeError(f'{format} did not certify: {log.read_text()}')
            print(f'Certified multimodal.embed {format}: {report}', flush=True)
    print(f'Hosted embedding certification: {time.monotonic() - started:.1f}s', flush=True)


def verify(stack):
    """Rebuild a legacy Corpus while its old space owner remains reachable."""
    started = time.monotonic()
    directory = stack.directory / 'multimodal-embed'
    binary = build(directory)
    configs = {name: (stack.directory / name).read_text() for name in ['config.json', 'worker.json']}
    processes = []
    pins = []
    legacy_space = ''
    try:
        with signing() as signing_ring, Fake('embedding') as fake:
            for owner in ('text.embed', 'multimodal.embed'):
                if owner == 'text.embed':
                    manifest, config, space = legacy_package(directory / owner, fake.url)
                else:
                    manifest, config, space = package(binary, directory / owner, fake.url, 'openai')
                port = ports.allocate()
                env = {**plugin_environment.inherited(), 'QUIVR_PLUGIN_HOST': '127.0.0.1', 'QUIVR_PLUGIN_PORT': str(port),
                       'QUIVR_PLUGIN_MANIFEST': str(manifest), 'QUIVR_PLUGIN_SIGNING_KEYS': signing_ring, 'EMBED_API_KEY': 'fake-key'}
                log = directory / f'{owner}.log'
                with log.open('w') as output:
                    process = subprocess.Popen([str(binary)], env=env, stdout=output, stderr=subprocess.STDOUT, start_new_session=True)
                processes.append(process)
                ingestion_plugin.await_healthy(process, port, log)
                pins.append({'manifest': str(manifest), 'endpoint': f'http://127.0.0.1:{port}',
                             'configuration': config, 'spaces': {space: 'served'}})
                stack.stop_processes()
                for name, original in configs.items():
                    cfg = json.loads(original)
                    cfg['ingestion'] = {'default': owner}
                    if legacy_space:
                        cfg['ingestion']['retained'] = ['text.embed']
                    cfg['plugins'].extend(pins)
                    path = stack.directory / name
                    path.write_text(json.dumps(cfg))
                    path.chmod(0o600)
                stack.start_processes()
                stack.tests('^TestEmbeddingSpaceRebuild$', {
                    'QUIVR_TEST_HOSTED_SPACE': space, 'QUIVR_TEST_LEGACY_EMBED_SPACE': legacy_space,
                })
                legacy_space = space
    finally:
        stack.stop_processes()
        for process in reversed(processes):
            ingestion_plugin.stop_plugin(process)
        for name, original in configs.items():
            (stack.directory / name).write_text(original)
        stack.start_processes()
    (stack.directory / 'multimodal-embed.json').write_text(json.dumps({'seconds': round(time.monotonic() - started, 1)}))


def verify_redeploy(stack):
    """Promote a configured owner, replace its build, then search and revert.

    Run before other plugin scenarios create Corpora: promotion requires every
    routed generation to carry the evaluation space.
    """
    started = time.monotonic()
    directory = stack.directory / 'hosted-redeploy'
    binary = build(directory / 'old')
    configs = {name: (stack.directory / name).read_text() for name in ['config.json', 'worker.json']}
    # Configuration restoration alone intentionally preserves admin overrides.
    # Return to this exact reachable plan after exercising the serving changes.
    request = urllib.request.Request(f"http://127.0.0.1:{stack.state['api_port']}/v0/admin/plugins/plan",
                                     headers={'Authorization': 'Bearer ' + stack.state['operator']})
    with urllib.request.urlopen(request, timeout=10) as response:
        original_plan = json.load(response)['plan_id']
    plugin = None
    retained_plugin = None
    try:
        with signing() as signing_ring, Fake('embedding') as fake:
            manifest, config, space = package(binary, directory / 'old', fake.url, 'openai')
            port = ports.allocate()

            def start(executable, declaration, name):
                env = {**plugin_environment.inherited(), 'QUIVR_PLUGIN_HOST': '127.0.0.1', 'QUIVR_PLUGIN_PORT': str(port),
                       'QUIVR_PLUGIN_MANIFEST': str(declaration), 'QUIVR_PLUGIN_SIGNING_KEYS': signing_ring, 'EMBED_API_KEY': 'fake-key'}
                log = directory / (name + '.log')
                with log.open('w') as output:
                    process = subprocess.Popen([str(executable)], env=env, stdout=output, stderr=output, start_new_session=True)
                try:
                    ingestion_plugin.await_healthy(process, port, log)
                except BaseException:
                    ingestion_plugin.stop_plugin(process)
                    raise
                return process

            def configure(declaration):
                for name, original in configs.items():
                    cfg = json.loads(original)
                    cfg['ingestion'] = {'default': 'core.ingest', 'evaluation': {'text/plain': ['multimodal.embed']}}
                    cfg['plugins'].append({'manifest': str(declaration), 'endpoint': f'http://127.0.0.1:{port}',
                                           'configuration': config, 'spaces': {space: 'served'}})
                    path = stack.directory / name
                    path.write_text(json.dumps(cfg))
                    path.chmod(0o600)

            plugin = start(binary, manifest, 'old')
            configure(manifest)
            stack.stop_processes()
            stack.start_processes()
            run = {'QUIVR_TEST_HOSTED_REDEPLOY_SPACE': space,
                   'QUIVR_TEST_HOSTED_REDEPLOY_ORIGINAL_PLAN': original_plan}
            stack.tests('^TestTextEmbeddingRedeployBefore$', run)
            stack.stop_processes()
            ingestion_plugin.stop_plugin(plugin)
            plugin = None
            # Two builds with the same id/version/configuration/space. The
            # generated run command changes their exact manifest digests.
            next_binary = build(directory / 'new')
            next_manifest, _, next_space = package(next_binary, directory / 'new', fake.url, 'openai')
            assert next_space == space and next_manifest.read_bytes() != manifest.read_bytes()
            plugin = start(next_binary, next_manifest, 'new')
            configure(next_manifest)
            stack.start_processes()
            stack.tests('^TestTextEmbeddingRedeployAfter$', run)
            # An endpoint move is incompatible with automatic build following.
            # Keep the prior endpoint reachable for the exact saved rollback.
            stack.stop_processes()
            retained_plugin, plugin = plugin, None
            port = ports.allocate()
            plugin = start(next_binary, next_manifest, 'moved')
            configure(next_manifest)
            stack.start_processes()
            stack.tests('^TestTextEmbeddingRollbackCoverage$', run)
    finally:
        if plugin is not None:
            ingestion_plugin.stop_plugin(plugin)
        if retained_plugin is not None:
            ingestion_plugin.stop_plugin(retained_plugin)
        for name, original in configs.items():
            (stack.directory / name).write_text(original)
        stack.stop_processes()
        stack.start_processes()
    (stack.directory / 'hosted-redeploy.json').write_text(json.dumps({'seconds': round(time.monotonic() - started, 1)}))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--quivr', type=pathlib.Path, required=True)
    parser.add_argument('--out', type=pathlib.Path, required=True)
    args = parser.parse_args()
    certify(args.quivr.resolve(), args.out.resolve())
