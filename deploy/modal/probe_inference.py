#!/usr/bin/env python3
"""Sample Quivr inference from the caller's network using fresh HTTPS connections."""

import argparse
import datetime
import json
import os
import shutil
import subprocess
from urllib.parse import urlsplit


EMBED_REQUEST = '{"model":"google/embeddinggemma-2","input":"regional latency probe","encoding_format":"base64"}'
TIMINGS = ('time_namelookup', 'time_connect', 'time_appconnect', 'time_starttransfer', 'time_total')


def https_origin(value):
    try:
        url = urlsplit(value)
        if (url.scheme == 'https' and url.hostname and url.username is None
                and url.path in ('', '/') and '?' not in value and '#' not in value):
            return value.rstrip('/')
    except ValueError:
        pass
    raise argparse.ArgumentTypeError('expected an HTTPS origin without credentials or a path')


def sample(origin, token, phase):
    # Feed the header on stdin so the token stays out of argv and curl output.
    command = [
        'curl', '--disable', '--silent', '--noproxy', '*', '--globoff', '--connect-timeout', '5',
        '--max-time', '180' if phase != 'health' else '15',
        '--output', os.devnull, '--write-out', '%{json}',
    ]
    if token:
        command.extend(['--header', '@-'])
    if phase == 'health':
        command.append(origin + '/health')
    else:
        command.extend(['--header', 'Content-Type: application/json', '--data-binary', EMBED_REQUEST,
                        origin + '/v1/embeddings'])
    started_at = datetime.datetime.now(datetime.timezone.utc).isoformat()
    result = subprocess.run(command, input=f'Authorization: Bearer {token}\n' if token else '',
                            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, check=False)
    stats = json.loads(result.stdout or '{}')
    timings_ms = {field.removeprefix('time_') + '_ms': round(stats[field] * 1000, 3)
                  for field in TIMINGS if field in stats}
    tcp_rtt_ms = None
    if stats.get('time_connect'):
        tcp_rtt_ms = round((stats['time_connect'] - stats['time_namelookup']) * 1000, 3)
    return {
        'started_at': started_at,
        'curl_exit': result.returncode,
        'http_status': stats.get('http_code', 0),
        'http_version': stats.get('http_version'),
        'bytes_downloaded': stats.get('size_download'),
        'tcp_rtt_ms': tcp_rtt_ms,
        **timings_ms,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--us-url', type=https_origin, help='US baseline HTTPS origin')
    parser.add_argument('--eu-url', type=https_origin, help='EU candidate HTTPS origin')
    parser.add_argument('--vantage', required=True, help='where this probe runs, e.g. azure-westeurope')
    parser.add_argument('--health-samples', type=int, default=20, help='gateway samples per origin')
    parser.add_argument('--embed-samples', type=int, default=0,
                        help='embedding samples per origin, including the first after verified idle')
    args = parser.parse_args()
    if not (args.us_url or args.eu_url):
        parser.error('specify at least one of --us-url and --eu-url')
    if not (0 <= args.health_samples <= 100 and 0 <= args.embed_samples <= 20
            and args.health_samples + args.embed_samples > 0):
        parser.error('use 0–100 gateway and 0–20 embedding samples, with at least one sample')
    if not shutil.which('curl'):
        parser.error('curl is required and must be on PATH')

    targets = []
    for label, origin in (('us', args.us_url), ('eu', args.eu_url)):
        if origin is None:
            continue
        key_name = f'MODAL_PROBE_{label.upper()}_API_KEY'
        token = os.environ.get(key_name, os.environ.get('INFERENCE_API_KEY', ''))
        if (args.embed_samples and not token) or any(not '!' <= char <= '~' for char in token):
            parser.error(f'set a valid bearer token via {key_name} or INFERENCE_API_KEY')
        targets.append((label, origin, token))

    failed = False
    for kind, count in (('health', args.health_samples), ('embed', args.embed_samples)):
        for index in range(count):
            phase = f'embed_{"first" if index == 0 else "followup"}' if kind == 'embed' else kind
            for label, origin, token in targets if index % 2 == 0 else reversed(targets):
                stats = sample(origin, token, phase)
                expected_status = 401 if phase == 'health' and not token else 200
                failed |= stats['curl_exit'] != 0 or stats['http_status'] != expected_status
                print(json.dumps({'vantage': args.vantage, 'target': label, 'phase': phase,
                                  'sample': index + 1, **stats}), flush=True)
    return int(failed)


if __name__ == '__main__':
    raise SystemExit(main())
