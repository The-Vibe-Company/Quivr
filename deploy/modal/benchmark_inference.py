"""Measure warm and post-idle inference latency from a fixed client vantage."""

import argparse
import base64
import hashlib
import http.client
import json
import math
import os
from pathlib import Path
import sys
import time
from urllib.parse import urlsplit

import inference_h100_core as core
from embedding_api import DIMENSIONS, MODEL
from probe_inference import https_origin


WORKER_START = 'gpu_worker_start_time_seconds'
WORKER_UPTIME = 'gpu_worker_uptime_seconds'
METRIC_PREFIXES = ('lane_queue_', 'gpu_', 'bulk_', 'l2_backpressure_429_total')


def workloads(photo_dir):
    photos = sorted(path for path in photo_dir.iterdir()
                    if path.is_file() and path.suffix.lower() in ('.jpg', '.jpeg', '.png', '.webp'))
    if len(photos) != 20:
        raise ValueError('--photo-dir must contain exactly 20 JPEG, PNG or WebP images')
    documents = []
    for path in photos:
        with path.open('rb') as stream:
            photo = stream.read(core.MM_MAX_IMAGE_BYTES + 1)
        if len(photo) > core.MM_MAX_IMAGE_BYTES or not core.sniff_image_type(photo):
            raise ValueError('each photo must be JPEG, PNG or WebP and at most 256 KiB')
        documents.append({'image_base64': base64.b64encode(photo).decode()})
    query = 'A lighthouse overlooking a rocky coast'
    passages = [
        (f'Passage {i}: ' + ' '.join((
            'A lighthouse guides ships around the headland.',
            'Waves break against the rocks below the coastal path.',
            'The tide changes the exposed shoreline throughout the day.',
        ) * (1 + i % 5)))
        for i in range(50)
    ]
    yield 'embed', '/v1/embeddings', {'model': MODEL, 'input': query, 'encoding_format': 'base64'}, 1
    for count in (20, 50):
        yield f'text_k{count}', '/rerank', {'query': query, 'texts': passages[:count]}, count
    for count in (12, 20):
        yield f'photo_k{count}', core.MM_RERANK_ROUTE, {'query': query, 'documents': documents[:count]}, count


def request(origin, token, timeout, path, payload=None):
    # Use the same fresh HTTPS connection pattern for warm and cold samples.
    target = urlsplit(origin)
    connection = http.client.HTTPSConnection(target.hostname, target.port, timeout=timeout)
    headers = {'Authorization': f'Bearer {token}'}
    if payload is not None:
        headers['Content-Type'] = 'application/json'
    try:
        start = time.perf_counter()
        connection.request('GET' if payload is None else 'POST', path, body=payload, headers=headers)
        response = connection.getresponse()
        if response.status != 200:
            raise ValueError(f'{path} returned HTTP {response.status}')
        body = response.read()
        return body, (time.perf_counter() - start) * 1000
    finally:
        connection.close()


def snapshot(call):
    body, _ = call('/metrics')
    metrics = dict(line.rsplit(' ', 1) for line in body.decode().splitlines()
                   if line.startswith(METRIC_PREFIXES))
    if WORKER_START not in metrics or WORKER_UPTIME not in metrics:
        raise ValueError('/metrics is missing GPU worker lifecycle metrics')
    return metrics


def valid_embedding(row, index):
    if (row.get('object') != 'embedding' or type(row.get('index')) is not int
            or row['index'] != index or not isinstance(row.get('embedding'), str)):
        return False
    try:
        return len(base64.b64decode(row['embedding'], validate=True)) == 4 * DIMENSIONS
    except ValueError:
        return False


def sample(call, path, payload, expected):
    body, elapsed = call(path, payload)
    result = json.loads(body)
    rows = result
    if path == '/v1/embeddings':
        rows = result.get('data') if isinstance(result, dict) and result.get('model') == MODEL else None
    valid = (isinstance(rows, list) and len(rows) == expected
             and all(isinstance(row, dict) for row in rows))
    if valid and path == '/v1/embeddings':
        valid = all(valid_embedding(row, index) for index, row in enumerate(rows))
    elif valid and path == core.MM_RERANK_ROUTE:
        valid = all(row.get('mode') == 'image' for row in rows)
    if not valid:
        raise ValueError(f'{path} returned unexpected inference results')
    return elapsed


def summarize(samples):
    if not samples:
        return {'count': 0, 'p50_ms': None, 'p95_ms': None}
    ordered = sorted(samples)
    return {
        'count': len(samples),
        'p50_ms': round(ordered[math.ceil(.50 * len(samples)) - 1], 3),
        'p95_ms': round(core.percentile95(ordered), 3),
    }


def benchmark(call, cases, warm_samples, cold_samples, idle_seconds):
    raw_health, _ = call('/health')
    health = json.loads(raw_health)
    if (not isinstance(health, dict) or health.get('gpu') not in core.GPU_SKUS
            or not isinstance(health.get('embedder'), dict) or health['embedder'].get('model') != MODEL
            or not health.get('mm_reranker')):
        raise ValueError('/health must advertise an allowed GPU, EmbeddingGemma 2 and the VL reranker')

    previous = snapshot(call)
    results = {}
    for name, path, body, count in cases:
        sample(call, path, body, count)  # per-workload warmup, excluded from timings
        durations = [sample(call, path, body, count) for _ in range(warm_samples)]
        current = snapshot(call)
        if current[WORKER_START] != previous[WORKER_START]:
            raise ValueError(f'{name}: GPU worker changed during warm measurements')
        results[name] = {
            'payload_sha256': hashlib.sha256(body).hexdigest(),
            'warm': {**summarize(durations), 'metrics': current},
        }
        previous = current

    cold = {name: [] for name, *_ in cases}
    cold_metrics = {name: [] for name, *_ in cases}
    for index in range(cold_samples):
        for name, path, body, count in cases:
            print(f'{name} cold sample {index + 1}/{cold_samples}: waiting {idle_seconds}s for GPU idle',
                  file=sys.stderr, flush=True)
            time.sleep(idle_seconds)
            started = time.monotonic()
            elapsed = sample(call, path, body, count)
            current = snapshot(call)  # scraping metrics itself can wake the worker
            if (current[WORKER_START] == previous[WORKER_START]
                    or float(current[WORKER_UPTIME]) > time.monotonic() - started + .001):
                raise ValueError(f'{name}: GPU worker was already running; check scale-to-zero, traffic and idle time')
            cold[name].append(elapsed)
            cold_metrics[name].append(current)
            previous = current
    for name, entry in results.items():
        entry['cold'] = {**summarize(cold[name]), 'metrics': cold_metrics[name]}
    return {'health': health, 'workloads': results}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('origin', type=https_origin, help='authenticated Modal HTTPS origin')
    parser.add_argument('--photo-dir', required=True, type=Path, help='20 photos in filename order')
    parser.add_argument('--warm-samples', type=int, default=20, help='measured requests per workload')
    parser.add_argument('--cold-samples', type=int, default=0, help='idle/restart cycles per workload')
    parser.add_argument('--idle-seconds', type=int, default=330, help='idle between cold requests (minimum 301)')
    parser.add_argument('--timeout', type=int, default=180, help='HTTPS socket timeout in seconds')
    args = parser.parse_args()
    if args.warm_samples < 1 or args.cold_samples < 0 or args.idle_seconds <= 300 or args.timeout < 1:
        parser.error('need positive warm samples and timeout, nonnegative cold samples and idle over 300 seconds')
    token = os.environ.get('INFERENCE_API_KEY', '')
    if not token or any(not '!' <= char <= '~' for char in token):
        parser.error('set INFERENCE_API_KEY to a printable ASCII bearer token without whitespace')

    def call(path, payload=None):
        return request(args.origin, token, args.timeout, path, payload)

    try:
        cases = [(name, path, json.dumps(body).encode(), count)
                 for name, path, body, count in workloads(args.photo_dir)]
        report = benchmark(call, cases, args.warm_samples, args.cold_samples, args.idle_seconds)
    except (OSError, ValueError, http.client.HTTPException) as exc:
        parser.exit(1, f'Benchmark failed: {exc}\n')
    print(json.dumps(report, indent=2))


if __name__ == '__main__':
    main()
