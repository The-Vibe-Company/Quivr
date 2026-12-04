"""Repeatable mixed-load scheduler simulation with synthetic GPU timings.

Run the same script against two checkouts with --repo. Use the offline Modal stubs
to run the real batch executor and scheduler with a virtual clock.
"""
import argparse
import asyncio
import collections
import itertools
import json
import pathlib
import sys
from types import SimpleNamespace
from unittest.mock import patch


async def burst_admission(core):
    release = asyncio.Event()
    submitted = 0

    async def remote(items, lane):
        nonlocal submitted
        if lane == core.Lane.L2:
            submitted += 1
            await release.wait()
        else:
            release.set()
        return []

    async def spawn(*args):
        async def get():
            return await remote(*args)

        return SimpleNamespace(get=SimpleNamespace(aio=get))

    inference = SimpleNamespace(embed=SimpleNamespace(
        remote=SimpleNamespace(aio=remote), spawn=SimpleNamespace(aio=spawn)))
    backend = core.ModalBackend(inference)
    bulk = [backend.embed([], core.Lane.L2) for _ in range(9)]
    results = await asyncio.gather(*bulk, backend.embed([], core.Lane.L0), return_exceptions=True)
    rejected = sum(isinstance(result, core.Overloaded) for result in results[:-1])
    assert results[-1] == [] and submitted + rejected == len(bulk), results
    return {'bulk_burst_submitted': submitted, 'bulk_burst_rejected': rejected}


async def simulate(repo, seconds, expire_first_rerank):
    sys.path.insert(0, str(repo / 'deploy' / 'modal'))
    from test_inference_h100 import core, fake_torch_module, load_entrypoint, MiniTensor

    module, _ = load_entrypoint()
    worker = object.__new__(module.Inference)
    worker.reranker = None
    worker.label_ids = [0, 1]

    now_ms = 0
    scheduler = core.PriorityScheduler(clock=lambda: now_ms / 1000,
                                       config=core.SchedulerConfig(metrics_window=seconds * 40))
    batch = [('text', 'bulk document', 256)] * 64
    bulk = [scheduler.submit_embed(core.Lane.L2, batch) for _ in range(8)]
    bulk_items = 0
    horizon = seconds * 1000

    # Vary arrival intervals to exercise different offsets within the running slice.
    arrivals = []
    for kind, intervals in (('encode', (61, 73, 67)), ('rerank', (397, 433, 419))):
        for arrival in itertools.accumulate(itertools.cycle(intervals)):
            if arrival >= horizon:
                break
            arrivals.append((arrival, kind))
    arrivals = collections.deque(sorted(arrivals))

    batches = []
    for start in range(0, 80, 16):
        indices = list(range(79 - start, 63 - start, -1))
        batches.append((indices, indices, None, None))
    reranks = []
    encode_waits = []
    rerank_forwards = 0
    expired_rerank_forwards = 0
    dispatched_batches = collections.Counter()

    def advance(duration_ms):
        nonlocal now_ms
        end = now_ms + duration_ms
        while arrivals and arrivals[0][0] <= end:
            now_ms, kind = arrivals.popleft()
            if kind == 'encode':
                scheduler.submit_embed(core.Lane.L0, [('text', 'query', 8)])
            else:
                request = core.ScoreRequest(
                    (), None, False, 'right', prepared={'prefix_len': 0, 'batches': batches})
                reranks.append(scheduler.submit_score(core.Lane.L0, [request]))
        now_ms = end

    def score_batch(indices, *args, **kwargs):
        nonlocal rerank_forwards
        rerank_forwards += 1
        if expire_first_rerank and rerank_forwards == 1:
            advance(10)
            reranks[0].cancel()
            advance(30)
        else:
            advance(40)
        return MiniTensor([[0.0, float(index)] for index in indices], dtype='float', device='cuda')

    worker._score_standard = score_batch
    with patch.dict(sys.modules, {'torch': fake_torch_module()}):
        while now_ms < horizon:
            piece = scheduler.next_slice()
            started = now_ms
            dispatched_batches[piece.kind, piece.lane.name] += 1
            if piece.kind == 'score':
                before = rerank_forwards
                result = worker._run_slice(piece.kind, piece.key, piece.payloads)
                if expire_first_rerank and piece.units[0].job.future is reranks[0]:
                    expired_rerank_forwards += rerank_forwards - before
            else:
                if piece.lane is core.Lane.L0:
                    encode_waits.append(max(started - unit.enqueued * 1000 for unit in piece.units))
                    advance(4)
                else:
                    advance(5 + len(piece.units) // 2)
                    if now_ms <= horizon:
                        bulk_items += len(piece.units)
                result = [None] * len(piece.units)
            scheduler.finish_slice(piece, result, (now_ms - started) / 1000)
            for index, future in enumerate(bulk):
                if future.done():
                    future.result()
                    bulk[index] = scheduler.submit_embed(core.Lane.L2, batch)

    settled = [request.result()[0] for request in reranks if request.done() and not request.cancelled()]
    assert all(margins == list(range(80)) for margins in settled), 'rerank margins or row order changed'
    return {
        'seconds': seconds,
        'L0_queue_p95_ms': round(scheduler.wait_p95_ms(core.Lane.L0), 2),
        'L0_encode_queue_p95_ms': round(core.percentile95(encode_waits), 2),
        'ingest_items_per_s': round(bulk_items / seconds, 2),
        'completed_reranks': len(settled),
        'rerank_forwards': rerank_forwards,
        'bulk_slices': dispatched_batches['embed', 'L2'],
        **await burst_admission(core),
        **({'expired_rerank_forwards': expired_rerank_forwards} if expire_first_rerank else {}),
    }


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--repo', type=pathlib.Path, default=pathlib.Path(__file__).resolve().parents[2])
    parser.add_argument('--seconds', type=int, default=60)
    parser.add_argument('--expire-first-rerank', action='store_true')
    args = parser.parse_args()
    if args.seconds < 1:
        parser.error('--seconds must be positive')
    print(json.dumps(asyncio.run(simulate(args.repo.resolve(), args.seconds, args.expire_first_rerank)), indent=2))
