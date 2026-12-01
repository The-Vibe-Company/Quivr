"""Archived Cohere deployment contract for frozen-campaign tests."""

CONNECTORS = [{'id': 'core-retrieve', 'port': 9960, 'api': True, 'worker': False, 'signing_id': 'core.retrieve'}]


def config_url(env, name):
    return env[name]


def encoding_format(env):
    return env.get('EMBED_ENCODING_FORMAT', '')


def hosted_configuration(env):
    if encoding_format(env) == 'base64':
        raise ValueError('EMBED_ENCODING_FORMAT=base64 needs QUIVR_DEMO_EMBEDDING=gemma (OpenAI format)')
    for name in ('AZURE_FOUNDRY_ENDPOINT', 'AZURE_FOUNDRY_KEY'):
        if not env.get(name, '').strip():
            raise ValueError('Missing runtime variable: ' + name)
    return {'format': 'cohere',
            'base_url': config_url(env, 'AZURE_FOUNDRY_ENDPOINT').rstrip('/') + '/providers/cohere/v2',
            'auth': 'api-key', 'model': 'Cohere-Embed-V5-Pro', 'dimensions': 1024,
            # Conservative UTF-8 byte/token bound, not an exact provider token window.
            'max_tokens_per_segment': 6144,
            'batch_size': 32, 'max_batch_tokens': 196608, 'max_concurrent_requests': 16,
            'usd_per_million_tokens': 0.12}
