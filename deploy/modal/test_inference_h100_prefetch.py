"""Deterministic tests for the 1-deep CPU preprocess prefetch of the single-H100 scheduler.

Real threads stand in for the CUDA thread and the CPU preprocess thread. Synchronisation uses
`threading.Barrier`/`threading.Event` only (their timeouts merely turn a regression into a failure
instead of a hang); there is no wall-clock sleep anywhere.
"""
import asyncio
import concurrent.futures
import pathlib
import sys
import threading
import unittest
from unittest.mock import patch

HERE = pathlib.Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import inference_h100_core as core  # noqa: E402
import reranker_api as rr  # noqa: E402
from inference_h100_core import Lane  # noqa: E402
from test_inference_h100 import FakeClock, MiniTensor, fake_torch_module, load_entrypoint  # noqa: E402

TIMEOUT_S = 3  # only reached when a regression would otherwise deadlock


class FakeImage:
    """PIL stand-in: counts `close` calls and wakes the test when every watched image is closed."""

    def __init__(self, name, on_close=None):
        self.name = name
        self.closes = 0
        self._on_close = on_close

    @property
    def closed(self):
        return self.closes > 0

    def close(self):
        self.closes += 1
        if self._on_close is not None:
            self._on_close()


def config():
    return core.SchedulerConfig(bulk_token_budget_initial=4096, bulk_token_budget_min=1024,
                                bulk_token_budget_cap=4096)


def names(payloads):
    return [payload.name if isinstance(payload, FakeImage) else
            payload['image'].name if isinstance(payload, dict) else payload for payload in payloads]


async def in_thread(event):
    """Wait (without sleeping) until a threading.Event is set by a worker thread."""
    if not await asyncio.get_running_loop().run_in_executor(None, event.wait, TIMEOUT_S):
        raise AssertionError('event was never set')


class Harness:
    """A scheduler whose execute/prefetch run on two single-thread pools like the Modal server."""

    def __init__(self, gpu_fn, cpu_fn, *, clock=None):
        self.gpu = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='cuda')
        self.cpu = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='preprocess')
        self.executed = []  # (payload names, prepared) in GPU order
        self.prefetched = []  # payload names in CPU order

        async def execute(piece):
            def run():
                self.executed.append((names(piece.payloads), piece.prepared))
                gpu_fn(piece)
                return [('vec', name) for name in names(piece.payloads)]
            return await asyncio.get_running_loop().run_in_executor(self.gpu, run)

        async def prefetch(piece):
            def run():
                self.prefetched.append(names(piece.payloads))
                return cpu_fn(piece)
            return await asyncio.get_running_loop().run_in_executor(self.cpu, run)

        kwargs = {'clock': clock} if clock is not None else {}
        self.scheduler = core.PriorityScheduler(execute, prefetch=prefetch, config=config(), **kwargs)
        self.worker = None

    def start(self):
        self.worker = asyncio.get_running_loop().create_task(self.scheduler.run())

    async def stop(self):
        self.scheduler.close()
        if self.worker is not None:
            await asyncio.wait_for(self.worker, TIMEOUT_S)
        self.gpu.shutdown(wait=True)
        self.cpu.shutdown(wait=True)


class PrefetchOverlapTest(unittest.IsolatedAsyncioTestCase):
    async def test_cpu_preprocess_of_the_next_slice_overlaps_the_gpu_forward(self):
        # Both sides wait on one 2-party barrier: it only opens if the GPU forward of slice N and
        # the CPU preprocess of slice N+1 are running at the same time.
        barrier = threading.Barrier(2, timeout=TIMEOUT_S)

        def gpu(piece):
            if names(piece.payloads) == ['n0']:
                barrier.wait()

        def cpu(piece):
            barrier.wait()
            return ('features', tuple(names(piece.payloads)))

        harness = Harness(gpu, cpu)
        first = harness.scheduler.submit_embed(Lane.L2, [('text', 'n0', 100)])
        second = harness.scheduler.submit_embed(Lane.L2, [('image', FakeImage('n1'), 256)])
        harness.start()
        self.assertEqual(await asyncio.wait_for(first, TIMEOUT_S), [('vec', 'n0')])
        self.assertEqual(await asyncio.wait_for(second, TIMEOUT_S), [('vec', 'n1')])
        await harness.stop()
        self.assertEqual(harness.prefetched, [['n1']])
        # Slice N had nothing to prefetch from; slice N+1 reuses the CPU features, no re-preprocess.
        self.assertEqual(harness.executed, [(['n0'], None), (['n1'], ('features', ('n1',)))])

    async def test_without_prefetch_the_run_loop_is_unchanged(self):
        executed = []

        async def execute(piece):
            executed.append((piece.lane, piece.prepared))
            return [None] * len(piece.units)

        scheduler = core.PriorityScheduler(execute, config=config())
        futures = [scheduler.submit_embed(Lane.L2, [('text', 'a', 100)]),
                   scheduler.submit_embed(Lane.L0, [('text', 'b', 10)])]
        worker = asyncio.get_running_loop().create_task(scheduler.run())
        await asyncio.gather(*futures)
        scheduler.close()
        await worker
        self.assertEqual(executed, [(Lane.L0, None), (Lane.L2, None)])


class L0PreemptionTest(unittest.IsolatedAsyncioTestCase):
    async def test_l0_jumps_ahead_of_an_already_preprocessed_l2_slice(self):
        gpu_release, prefetched = threading.Event(), threading.Event()

        def gpu(piece):
            if names(piece.payloads) == ['bulk-0']:
                assert gpu_release.wait(TIMEOUT_S)

        def cpu(piece):
            prefetched.set()
            return 'bulk-1-features'

        harness = Harness(gpu, cpu)
        bulk0 = harness.scheduler.submit_embed(Lane.L2, [('text', 'bulk-0', 100)])
        bulk1 = harness.scheduler.submit_embed(Lane.L2, [('image', FakeImage('bulk-1'), 256)])
        harness.start()
        await in_thread(prefetched)  # slice N+1 is preprocessed and held while slice N runs
        live = harness.scheduler.submit_embed(Lane.L0, [('text', 'live', 10)])
        gpu_release.set()
        await asyncio.wait_for(asyncio.gather(bulk0, live, bulk1), TIMEOUT_S)
        await harness.stop()
        self.assertEqual([batch for batch, _ in harness.executed], [['bulk-0'], ['live'], ['bulk-1']])
        self.assertEqual(harness.executed[1], (['live'], None))  # L0 preprocesses inline
        self.assertEqual(harness.executed[2], (['bulk-1'], 'bulk-1-features'))  # cache kept, reused
        self.assertEqual(harness.prefetched, [['bulk-1']])  # never preprocessed twice

    async def test_l0_never_waits_for_an_unfinished_l2_prefetch(self):
        gpu_release, cpu_release, prefetch_started = threading.Event(), threading.Event(), threading.Event()
        cpu_blocked_while_live_ran = []

        def gpu(piece):
            batch = names(piece.payloads)
            if batch == ['bulk-0']:
                assert gpu_release.wait(TIMEOUT_S)
            if batch == ['live']:
                cpu_blocked_while_live_ran.append(not cpu_release.is_set())

        def cpu(piece):
            prefetch_started.set()
            assert cpu_release.wait(TIMEOUT_S)
            return 'bulk-1-features'

        harness = Harness(gpu, cpu)
        bulk0 = harness.scheduler.submit_embed(Lane.L2, [('text', 'bulk-0', 100)])
        bulk1 = harness.scheduler.submit_embed(Lane.L2, [('image', FakeImage('bulk-1'), 256)])
        harness.start()
        await in_thread(prefetch_started)
        live = harness.scheduler.submit_embed(Lane.L0, [('text', 'live', 10)])
        gpu_release.set()
        # L0 completes while the L2 CPU preprocess is still blocked: it never waited behind it.
        self.assertEqual(await asyncio.wait_for(live, TIMEOUT_S), [('vec', 'live')])
        self.assertEqual(cpu_blocked_while_live_ran, [True])
        self.assertFalse(bulk1.done())
        cpu_release.set()
        await asyncio.wait_for(asyncio.gather(bulk0, bulk1), TIMEOUT_S)
        await harness.stop()
        self.assertEqual(harness.executed[-1], (['bulk-1'], 'bulk-1-features'))

    async def test_l0_arriving_while_the_held_slice_awaits_its_prefetch_goes_first(self):
        # The GPU is idle and the held L2 slice is next, but its preprocess is still running: the
        # worker waits for it OR new work, so an L0 arrival is dispatched at once.
        gpu_release, cpu_release, prefetch_started = threading.Event(), threading.Event(), threading.Event()
        order = []

        def gpu(piece):
            order.append(names(piece.payloads))
            if names(piece.payloads) == ['bulk-0']:
                assert gpu_release.wait(TIMEOUT_S)

        def cpu(piece):
            prefetch_started.set()
            assert cpu_release.wait(TIMEOUT_S)
            return 'features'

        harness = Harness(gpu, cpu)
        bulk0 = harness.scheduler.submit_embed(Lane.L2, [('text', 'bulk-0', 100)])
        bulk1 = harness.scheduler.submit_embed(Lane.L2, [('image', FakeImage('bulk-1'), 256)])
        harness.start()
        await in_thread(prefetch_started)
        gpu_release.set()
        await asyncio.wait_for(bulk0, TIMEOUT_S)  # GPU now idle, held slice still preprocessing
        live = harness.scheduler.submit_embed(Lane.L0, [('text', 'live', 10)])
        self.assertEqual(await asyncio.wait_for(live, TIMEOUT_S), [('vec', 'live')])
        self.assertFalse(cpu_release.is_set())
        cpu_release.set()
        await asyncio.wait_for(bulk1, TIMEOUT_S)
        await harness.stop()
        self.assertEqual(order, [['bulk-0'], ['live'], ['bulk-1']])

    def test_held_slice_is_the_head_of_its_lane_for_priority_and_aging(self):
        async def scenario():
            clock = FakeClock()
            scheduler = core.PriorityScheduler(clock=clock, config=config())
            scheduler.submit_embed(Lane.L2, [('text', 'bulk', 100)])
            held = scheduler.take_prefetch_slice()
            self.assertEqual(held.payloads, ['bulk'])
            self.assertEqual(scheduler.queue_depth(Lane.L2), 0)
            self.assertEqual(scheduler.wait_p95_ms(Lane.L2), 0.0)  # not dispatched yet: no sample
            self.assertTrue(scheduler.held_runs_next(held))
            scheduler.submit_score(Lane.L0, ['search-1'])
            self.assertFalse(scheduler.held_runs_next(held))
            self.assertEqual(scheduler.next_slice(held).lane, Lane.L0)
            clock.advance_ms(2000)  # the held bulk head has aged past l2_starvation_ms
            scheduler.submit_score(Lane.L0, ['search-2'])
            scheduler.submit_score(Lane.L0, ['search-3'])
            self.assertTrue(scheduler.held_runs_next(held))
            self.assertIs(scheduler.next_slice(held), held)  # promoted once, like a queued head
            self.assertAlmostEqual(scheduler.wait_p95_ms(Lane.L2), 2000.0)  # wait sampled at dispatch
            self.assertEqual(scheduler.next_slice().payloads, ['search-2'])

        asyncio.run(scenario())

    def test_scoring_work_is_never_prefetched(self):
        async def scenario():
            scheduler = core.PriorityScheduler(clock=FakeClock(), config=config())
            scheduler.submit_score(Lane.L0, ['rerank'])
            scheduler.submit_embed(Lane.L2, [('text', 'bulk', 100)])
            self.assertIsNone(scheduler.take_prefetch_slice())
            self.assertEqual(scheduler.queue_depth(Lane.L0), 1)

        asyncio.run(scenario())


class PrefetchCleanupTest(unittest.IsolatedAsyncioTestCase):
    async def test_a_partly_cancelled_prefetched_batch_runs_only_the_live_request(self):
        gpu_release, prefetch_started = threading.Event(), threading.Event()
        stale, live = FakeImage('stale'), FakeImage('live')

        def gpu(piece):
            if names(piece.payloads) == ['bulk-0']:
                assert gpu_release.wait(TIMEOUT_S)

        def cpu(piece):
            prefetch_started.set()
            return tuple(names(piece.payloads))

        harness = Harness(gpu, cpu)
        first = harness.scheduler.submit_embed(Lane.L2, [('text', 'bulk-0', 100)])
        doomed = harness.scheduler.submit_embed(Lane.L2, [('image', stale, 256)])
        survivor = harness.scheduler.submit_embed(Lane.L2, [('image', live, 256)])
        harness.start()
        try:
            await in_thread(prefetch_started)
            doomed.cancel()
            gpu_release.set()
            self.assertEqual(await asyncio.wait_for(survivor, TIMEOUT_S), [('vec', 'live')])
            self.assertEqual(await asyncio.wait_for(first, TIMEOUT_S), [('vec', 'bulk-0')])
        finally:
            gpu_release.set()
            await harness.stop()
        self.assertEqual(harness.prefetched, [['stale', 'live']])
        self.assertEqual(harness.executed, [(['bulk-0'], None), (['live'], None)])
        self.assertEqual([stale.closes, live.closes], [1, 1])

    async def test_cancelled_request_in_a_held_slice_closes_its_images_after_cpu_work(self):
        gpu_release, cpu_release, prefetch_started = threading.Event(), threading.Event(), threading.Event()
        all_closed = asyncio.Event()
        images = []

        def closed():
            if all(image.closed for image in images):
                all_closed.set()

        images.extend([FakeImage('img-a', closed), FakeImage('img-b', closed)])
        closed_while_preprocessing = []

        def gpu(piece):
            if names(piece.payloads) == ['bulk-0']:
                assert gpu_release.wait(TIMEOUT_S)

        def cpu(piece):
            prefetch_started.set()
            assert cpu_release.wait(TIMEOUT_S)
            closed_while_preprocessing.append(any(image.closed for image in images))
            return 'features'

        harness = Harness(gpu, cpu)
        bulk0 = harness.scheduler.submit_embed(Lane.L2, [('text', 'bulk-0', 100)])
        doomed = harness.scheduler.submit_embed(
            Lane.L2, [('image', images[0], 256), ('joint', {'text': 'caption', 'image': images[1]}, 300)])
        harness.start()
        await in_thread(prefetch_started)
        doomed.cancel()  # the request goes away while its slice is held and preprocessing
        cpu_release.set()
        gpu_release.set()
        await asyncio.wait_for(bulk0, TIMEOUT_S)
        await asyncio.wait_for(all_closed.wait(), TIMEOUT_S)
        await harness.stop()
        self.assertEqual(closed_while_preprocessing, [False])  # never closed under the CPU thread
        self.assertEqual([image.closes for image in images], [1, 1])  # closed exactly once
        self.assertEqual([batch for batch, _ in harness.executed], [['bulk-0']])  # never run

    async def test_a_failed_prefetch_falls_back_to_inline_preprocessing(self):
        def cpu(piece):
            raise RuntimeError('Already borrowed')

        harness = Harness(lambda piece: None, cpu)
        first = harness.scheduler.submit_embed(Lane.L2, [('text', 'n0', 100)])
        second = harness.scheduler.submit_embed(Lane.L2, [('image', FakeImage('n1'), 256)])
        harness.start()
        await asyncio.wait_for(asyncio.gather(first, second), TIMEOUT_S)
        await harness.stop()
        self.assertEqual(harness.prefetched, [['n1']])
        self.assertEqual(harness.executed, [(['n0'], None), (['n1'], None)])

    async def test_a_gpu_error_fails_the_slice_and_closes_its_images_once_the_gpu_let_go(self):
        gpu_entered, gpu_release = threading.Event(), threading.Event()
        image = FakeImage('img')
        kept = FakeImage('kept')

        def gpu(piece):
            gpu_entered.set()
            assert gpu_release.wait(TIMEOUT_S)
            raise RuntimeError('cuda error')

        harness = Harness(gpu, lambda piece: 'features')
        doomed = harness.scheduler.submit_embed(Lane.L2, [('image', image, 256)])
        alive = harness.scheduler.submit_embed(Lane.L2, [('image', kept, 256)])
        harness.start()
        await in_thread(gpu_entered)
        doomed.cancel()
        gpu_release.set()
        with self.assertRaisesRegex(RuntimeError, 'cuda error'):
            await asyncio.wait_for(alive, TIMEOUT_S)
        await harness.stop()
        # The scheduler owns enqueued images: both close once the GPU let go of the failed slice.
        self.assertEqual(image.closes, 1)
        self.assertEqual(kept.closes, 1)

    async def test_worker_exit_returns_the_held_slice_to_its_queue(self):
        gpu_release, prefetched = threading.Event(), threading.Event()

        def gpu(piece):
            if names(piece.payloads) == ['bulk-0']:
                assert gpu_release.wait(TIMEOUT_S)

        def cpu(piece):
            prefetched.set()
            return 'features'

        harness = Harness(gpu, cpu)
        harness.scheduler.submit_embed(Lane.L2, [('text', 'bulk-0', 100)])
        doomed_image = FakeImage('doomed')
        doomed = harness.scheduler.submit_embed(Lane.L2, [('image', doomed_image, 256)])
        kept = harness.scheduler.submit_embed(Lane.L2, [('image', FakeImage('kept'), 256)])
        harness.start()
        await in_thread(prefetched)
        doomed.cancel()
        harness.worker.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await harness.worker
        gpu_release.set()
        harness.worker = None
        await harness.stop()
        # The live unit is queued again (nothing lost); the cancelled one is closed, not requeued.
        self.assertEqual(harness.scheduler.queue_depth(Lane.L2), 1)
        self.assertFalse(kept.done())
        self.assertEqual(doomed_image.closes, 1)

    async def test_frontend_cancellation_while_held_leaks_no_image(self):
        gpu_release, cpu_release, prefetch_started = threading.Event(), threading.Event(), threading.Event()
        decoded = []
        all_closed = asyncio.Event()

        def prepare(data, max_edge):
            def closed():
                if len(decoded) == 2 and all(image.closed for image in decoded):
                    all_closed.set()
            decoded.append(FakeImage(data.decode(), closed))
            return decoded[-1]

        gpu = concurrent.futures.ThreadPoolExecutor(max_workers=1)
        cpu = concurrent.futures.ThreadPoolExecutor(max_workers=1)
        executed = []

        async def execute(piece):
            def run():
                executed.append(names(piece.payloads))
                if names(piece.payloads) == ['bulk-0']:
                    assert gpu_release.wait(TIMEOUT_S)
                return [None] * len(piece.units)
            return await asyncio.get_running_loop().run_in_executor(gpu, run)

        async def prefetch(piece):
            def run():
                prefetch_started.set()
                assert cpu_release.wait(TIMEOUT_S)
                return 'features'
            return await asyncio.get_running_loop().run_in_executor(cpu, run)

        frontend = core.InferenceFrontend(execute, prepare=prepare, prefetch=prefetch, config=config())
        first = asyncio.get_running_loop().create_task(
            frontend.embed([{'type': 'text', 'text': 'bulk-0'}], Lane.L2))
        images = [{'type': 'image_base64', 'bytes': b'a', 'max_edge': 512},
                  {'type': 'image_base64', 'bytes': b'b', 'max_edge': 512, 'text': 'caption'}]
        doomed = asyncio.get_running_loop().create_task(frontend.embed(images, Lane.L2))
        await in_thread(prefetch_started)
        doomed.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await doomed
        self.assertFalse(any(image.closed for image in decoded))  # the CPU thread still reads them
        cpu_release.set()
        gpu_release.set()
        await asyncio.wait_for(first, TIMEOUT_S)
        await asyncio.wait_for(all_closed.wait(), TIMEOUT_S)
        frontend.close()
        gpu.shutdown(wait=True)
        cpu.shutdown(wait=True)
        self.assertEqual([image.closes for image in decoded], [1, 1])
        self.assertEqual(executed, [['bulk-0']])

SLICE_IMAGES = core.SchedulerConfig().bulk_image_max_units  # 16: a 32-image request is two slices


class ImageTracker:
    """Decodes `count` FakeImages and wakes the test once every image of a group is closed."""

    def __init__(self, count):
        self.images = []
        self._groups = []
        self._count = count

    def prepare(self, data, max_edge):
        # Decodes run concurrently on the default executor: build in item order, hand out by index.
        return self.images[int(data)]

    def build(self):
        self.images.extend(FakeImage(f'img-{index}', self._closed) for index in range(self._count))

    def items(self):
        return [{'type': 'image_base64', 'bytes': str(index).encode(), 'max_edge': 512}
                for index in range(self._count)]

    def watch(self, images):
        event = asyncio.Event()
        self._groups.append((list(images), event))
        self._closed()
        return event

    def _closed(self):
        for images, event in self._groups:
            if all(image.closed for image in images):
                event.set()

    def closes(self, images):
        return [image.closes for image in images]


class MultiSliceImageOwnershipTest(unittest.IsolatedAsyncioTestCase):
    """A 32-image request runs as two 16-image slices; no image closes while either slice reads it.

    The real Modal wiring is used: slice 2 is held inside `Inference._prefetch_slice` on the CPU
    thread while slice 1 runs on the GPU thread.
    """

    def make(self, run_slice, preprocess):
        module, _ = load_entrypoint()
        inference = module.Inference()
        inference.embedder = type('Embedder', (), {'preprocess': staticmethod(preprocess)})()
        inference._init_preprocess_worker()
        inference.gpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='cuda')
        inference.frontend = None
        inference._run_slice = run_slice
        self.addCleanup(inference.gpu_thread.shutdown, wait=True)
        self.addCleanup(inference.cpu_thread.shutdown, wait=True)
        tracker = ImageTracker(2 * SLICE_IMAGES)
        tracker.build()
        frontend = inference._frontend()
        frontend._prepare = tracker.prepare
        self.addCleanup(frontend.close)
        return frontend, tracker

    async def test_slice_1_gpu_failure_never_closes_images_slice_2_is_prefetching(self):
        overlap = threading.Barrier(2, timeout=TIMEOUT_S)  # GPU in slice 1 and CPU in slice 2 at once
        cpu_release = threading.Event()
        executed, closed_during_prefetch = [], []

        def run_slice(kind, key, payloads, prepared=None):
            executed.append(names(payloads))
            overlap.wait()
            raise RuntimeError('CUDA out of memory')

        def preprocess(payloads):
            overlap.wait()
            assert cpu_release.wait(TIMEOUT_S)
            closed_during_prefetch.append(any(image.closed for image in payloads))
            return {'pixel_values': len(payloads)}

        frontend, tracker = self.make(run_slice, preprocess)
        first, second = tracker.images[:SLICE_IMAGES], tracker.images[SLICE_IMAGES:]
        every_closed = tracker.watch(tracker.images)
        request = asyncio.get_running_loop().create_task(frontend.embed(tracker.items(), Lane.L2))
        with self.assertRaisesRegex(RuntimeError, 'CUDA out of memory'):
            await asyncio.wait_for(request, TIMEOUT_S)
        # The request failed while slice 2 is still inside `_prefetch_slice` on the CPU thread.
        self.assertEqual(tracker.closes(first), [1] * SLICE_IMAGES)  # the GPU let go of slice 1
        self.assertEqual(tracker.closes(second), [0] * SLICE_IMAGES)  # the CPU thread still reads them
        cpu_release.set()
        await asyncio.wait_for(every_closed.wait(), TIMEOUT_S)
        self.assertEqual(closed_during_prefetch, [False])
        self.assertEqual(tracker.closes(tracker.images), [1] * (2 * SLICE_IMAGES))  # exactly once
        self.assertEqual(executed, [[image.name for image in first]])  # slice 2 never reached the GPU

    async def test_slice_2_gpu_failure_after_slice_1_succeeded_closes_every_image(self):
        overlap = threading.Barrier(2, timeout=TIMEOUT_S)
        executed, closed_during_prefetch = [], []

        def run_slice(kind, key, payloads, prepared=None):
            executed.append((names(payloads), prepared))
            if len(executed) == 1:
                overlap.wait()  # slice 2 is prefetched while slice 1 runs
                return [b'v'] * len(payloads)
            raise RuntimeError('CUDA error: an illegal memory access was encountered')

        def preprocess(payloads):
            overlap.wait()
            closed_during_prefetch.append(any(image.closed for image in payloads))
            return {'pixel_values': len(payloads)}

        frontend, tracker = self.make(run_slice, preprocess)
        with self.assertRaisesRegex(RuntimeError, 'illegal memory access'):
            await asyncio.wait_for(frontend.embed(tracker.items(), Lane.L2), TIMEOUT_S)
        self.assertEqual(closed_during_prefetch, [False])
        self.assertEqual([batch for batch, _ in executed],
                         [[image.name for image in tracker.images[:SLICE_IMAGES]],
                          [image.name for image in tracker.images[SLICE_IMAGES:]]])
        self.assertEqual(executed[1][1], {'pixel_values': SLICE_IMAGES})  # slice 2 used its prefetch
        # Slice 1's images are closed although that slice succeeded; nothing leaks, nothing twice.
        self.assertEqual(tracker.closes(tracker.images), [1] * (2 * SLICE_IMAGES))

    async def test_cancellation_while_both_slices_are_in_flight_closes_each_image_after_its_reader(self):
        overlap = threading.Barrier(3, timeout=TIMEOUT_S)  # GPU thread, CPU thread and the test
        gpu_release, cpu_release = threading.Event(), threading.Event()
        closed_while_reading = []

        def run_slice(kind, key, payloads, prepared=None):
            overlap.wait()
            assert gpu_release.wait(TIMEOUT_S)
            closed_while_reading.append(('gpu', any(image.closed for image in payloads)))
            return [b'v'] * len(payloads)

        def preprocess(payloads):
            overlap.wait()
            assert cpu_release.wait(TIMEOUT_S)
            closed_while_reading.append(('cpu', any(image.closed for image in payloads)))
            return {'pixel_values': len(payloads)}

        frontend, tracker = self.make(run_slice, preprocess)
        first, second = tracker.images[:SLICE_IMAGES], tracker.images[SLICE_IMAGES:]
        first_closed, every_closed = tracker.watch(first), tracker.watch(tracker.images)
        request = asyncio.get_running_loop().create_task(frontend.embed(tracker.items(), Lane.L2))
        await asyncio.get_running_loop().run_in_executor(None, overlap.wait)  # both threads are inside
        request.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await request
        self.assertEqual(tracker.closes(tracker.images), [0] * (2 * SLICE_IMAGES))
        gpu_release.set()
        await asyncio.wait_for(first_closed.wait(), TIMEOUT_S)
        self.assertEqual(tracker.closes(second), [0] * SLICE_IMAGES)  # still under the CPU thread
        cpu_release.set()
        await asyncio.wait_for(every_closed.wait(), TIMEOUT_S)
        self.assertEqual(sorted(closed_while_reading), [('cpu', False), ('gpu', False)])
        self.assertEqual(tracker.closes(tracker.images), [1] * (2 * SLICE_IMAGES))

    async def test_a_synchronous_overload_closes_every_image_before_anything_is_queued(self):
        tracker = ImageTracker(2 * SLICE_IMAGES)
        tracker.build()
        frontend = core.InferenceFrontend(None, prepare=tracker.prepare,
                                          config=core.SchedulerConfig(l2_queue_cap_units=2 * SLICE_IMAGES - 1))
        self.addCleanup(frontend.close)
        with self.assertRaises(core.Overloaded):
            await frontend.embed(tracker.items(), Lane.L2)
        self.assertEqual(tracker.closes(tracker.images), [1] * (2 * SLICE_IMAGES))
        self.assertEqual(frontend.scheduler.queue_depth(Lane.L2), 0)


class ModalWiringTest(unittest.IsolatedAsyncioTestCase):
    def make(self, embedder):
        module, _ = load_entrypoint()
        inference = module.Inference()
        inference.embedder = embedder
        inference._init_preprocess_worker()
        inference.gpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='cuda')
        inference.frontend = None
        self.addCleanup(inference.gpu_thread.shutdown, wait=True)
        self.addCleanup(inference.cpu_thread.shutdown, wait=True)
        return inference

    async def test_prefetch_runs_on_the_cpu_thread_and_hands_features_to_the_gpu_thread(self):
        barrier = threading.Barrier(2, timeout=TIMEOUT_S)
        seen = []

        class Embedder:
            def preprocess(self, payloads):
                seen.append(('preprocess', threading.current_thread().name, payloads))
                barrier.wait()  # opens only while the GPU thread is inside slice N
                return {'features': len(payloads)}

        inference = self.make(Embedder())

        def run_slice(kind, key, payloads, prepared=None):
            if payloads == ['n0']:
                barrier.wait()
            seen.append(('gpu', threading.current_thread().name, prepared))
            return [b'v'] * len(payloads)

        inference._run_slice = run_slice
        frontend = inference._frontend()
        first = asyncio.get_running_loop().create_task(frontend.embed([{'type': 'text', 'text': 'n0'}], Lane.L2))
        image = FakeImage('img')
        frontend._prepare = lambda data, max_edge: image
        second = asyncio.get_running_loop().create_task(frontend.embed(
            [{'type': 'image_base64', 'bytes': b'x', 'max_edge': 512, 'text': 'caption'}], Lane.L2))
        await asyncio.wait_for(asyncio.gather(first, second), TIMEOUT_S)
        frontend.close()
        gpu_calls = [entry for entry in seen if entry[0] == 'gpu']
        cpu_calls = [entry for entry in seen if entry[0] == 'preprocess']
        self.assertTrue(all(name.startswith('cuda') for _, name, _ in gpu_calls))
        self.assertEqual(len(cpu_calls), 1)
        self.assertTrue(cpu_calls[0][1].startswith('preprocess'))
        # Joint payloads reach preprocess with `text` strictly before `image`.
        self.assertEqual([list(payload) for payload in cpu_calls[0][2]], [['text', 'image']])
        self.assertEqual([prepared for _, _, prepared in gpu_calls], [None, {'features': 1}])
        self.assertEqual(image.closes, 1)  # closed by the scheduler once its slice ran

    def test_prefetch_miss_and_errors_defer_to_the_inline_path(self):
        class Embedder:
            def preprocess(self, payloads):
                if payloads == ['bad']:
                    raise ValueError('bad text')
                return ['not', 'a', 'mapping']

        inference = self.make(Embedder())
        with self.assertRaises(LookupError):  # image features unsupported: inline -> encode()
            inference._prefetch_slice('image', [FakeImage('img')])
        with self.assertRaises(ValueError):  # text errors surface later from the inline path
            inference._prefetch_slice('text', ['bad'])
        self.assertIsNone(inference._preprocess('image', [FakeImage('img')]))
        self.assertFalse(inference.preprocess_lock.locked())

    def test_inline_preprocess_skips_the_lock_and_retries_under_it_only_on_a_tokenizer_clash(self):
        calls = []

        class Embedder:
            def __init__(self, owner):
                self.owner = owner

            def preprocess(self, payloads):
                calls.append(self.owner.preprocess_lock.locked())
                if len(calls) == 1 and payloads == ['clash']:
                    raise RuntimeError('Already borrowed')
                return {'ids': payloads}

        holder = type('Holder', (), {})()
        inference = self.make(Embedder(holder))
        holder.preprocess_lock = inference.preprocess_lock
        self.assertEqual(inference._preprocess_inline('text', ['ok']), {'ids': ['ok']})
        self.assertEqual(calls, [False])  # no lock: a live slice never waits on the CPU prefetch
        calls.clear()
        self.assertEqual(inference._preprocess_inline('text', ['clash']), {'ids': ['clash']})
        self.assertEqual(calls, [False, True])
        with self.assertRaisesRegex(RuntimeError, 'other'):
            inference.embedder.preprocess = lambda payloads: (_ for _ in ()).throw(RuntimeError('other'))
            inference._preprocess_inline('text', ['x'])


class ScoreOffloadAndPinTest(unittest.IsolatedAsyncioTestCase):
    def make_inference(self):
        module, _ = load_entrypoint({'MM_RERANKER_MODEL': 'Qwen/Qwen3-VL-Reranker-2B'})
        inference = object.__new__(module.Inference)
        inference.embedder = None
        inference.tokenizer = None
        inference.mm_processor = None
        inference.mm_reranker = None
        inference._init_preprocess_worker()
        inference.gpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='cuda')
        inference.frontend = None
        self.addCleanup(inference.gpu_thread.shutdown, wait=True)
        self.addCleanup(inference.cpu_thread.shutdown, wait=True)
        self.addCleanup(inference.score_cpu_thread.shutdown, wait=True)
        self.addCleanup(inference.classify_cpu_thread.shutdown, wait=True)
        self.addCleanup(inference.mm_cpu_thread.shutdown, wait=True)
        return module, inference

    async def test_4b_score_and_classify_preprocess_runs_on_score_cpu_thread_and_pins_tensors(self):
        fake_torch = fake_torch_module()
        module, inference = self.make_inference()
        threads = {'tok': [], 'pad': [], 'gpu': []}

        class Tokenizer:
            def __init__(self):
                self.truncation_side = 'right'

            def __call__(self, texts, add_special_tokens=False, truncation=False, max_length=None, verbose=False):
                threads['tok'].append(threading.current_thread().name)
                ids = [[ord(c) for c in text] for text in texts]
                return {'input_ids': [row[:max_length] if truncation else row for row in ids]}

            def encode(self, text, add_special_tokens=False):
                return [ord(c) for c in text]

            def decode(self, ids, skip_special_tokens=False, clean_up_tokenization_spaces=False):
                return ''.join(map(chr, ids))

            def pad(self, items, padding=True, return_tensors='pt'):
                threads['pad'].append(threading.current_thread().name)
                max_len = max(len(item['input_ids']) for item in items)
                ids = [[0] * (max_len - len(it['input_ids'])) + list(it['input_ids']) for it in items]
                masks = [[0] * (max_len - len(it['input_ids'])) + [1] * len(it['input_ids']) for it in items]
                return {'input_ids': MiniTensor(ids, dtype='long', device='cpu'),
                        'attention_mask': MiniTensor(masks, dtype='long', device='cpu')}

        inference.tokenizer = Tokenizer()
        inference.prefix = [1, 2, 3]
        inference.suffix = [4, 5]
        received_prepared = []

        def run_slice(kind, key, payloads, prepared=None):
            threads['gpu'].append(threading.current_thread().name)
            for req in payloads:
                received_prepared.append(req.prepared)
            return [[float(i) for i in range(len(req.pairs))] for req in payloads]

        inference._run_slice = run_slice
        with patch.dict(sys.modules, {'torch': fake_torch}):
            frontend = inference._frontend()
            self.addCleanup(frontend.close)
            rerank_req = rr.parse_request({'query': 'harbour', 'texts': ['doc alpha', 'doc beta longer']})
            margins = await asyncio.wait_for(frontend.rerank(rerank_req), TIMEOUT_S)
            self.assertEqual(margins, [0.0, 1.0])
            classify_req = core.parse_classify_request({
                'article': 'harbour storm warning', 'alerts': ['storm', 'strike'], 'role_order': 'article_first'})
            cls_margins = await asyncio.wait_for(frontend.classify(classify_req), TIMEOUT_S)
            self.assertEqual(cls_margins, [0.0, 1.0])

            # Overflow request returns None on CPU without dispatching any GPU slice!
            gpu_count_before = len(threads['gpu'])
            with patch.object(module, 'RERANKER_MAX_TOKENS', 20):
                overflow = await asyncio.wait_for(frontend.rerank(rerank_req), TIMEOUT_S)
            self.assertIsNone(overflow)
            self.assertEqual(len(threads['gpu']), gpu_count_before)

        self.assertTrue(threads['tok'] and any(name.startswith('score_prep') for name in threads['tok']))
        self.assertTrue(any(name.startswith('classify_prep') for name in threads['tok']))
        self.assertTrue(threads['pad'] and all(
            name.startswith(('score_prep', 'classify_prep')) for name in threads['pad']))
        self.assertTrue(threads['gpu'] and all(name.startswith('cuda') for name in threads['gpu']))
        # Host tensors were pinned on the CPU thread before reaching gpu_thread.
        self.assertEqual(len(received_prepared), 2)
        for prep in received_prepared:
            self.assertIsNotNone(prep)
            self.assertGreater(prep['prefix_len'], 0)
            _, _, suffix_batch, _ = prep['batches'][0]
            self.assertTrue(suffix_batch['input_ids'].is_pinned())
            self.assertTrue(suffix_batch['attention_mask'].is_pinned())

    async def test_mm_score_preprocess_runs_on_mm_cpu_thread_pins_tensors_and_closes_images(self):
        fake_torch = fake_torch_module()
        module, inference = self.make_inference()
        overlap = threading.Barrier(2, timeout=TIMEOUT_S)  # proves mm_processor overlaps busy gpu_thread!
        threads = {'mm_proc': [], 'gpu': []}
        seen_prepared = []
        opened = []

        class Img:
            def __init__(self, tag):
                self.width, self.height = 512, 352
                self.tag = tag
                self.closes = 0

            def close(self):
                self.closes += 1

        class MmProcessor:
            def __init__(self):
                self.tokenizer = None

            def apply_chat_template(self, messages, tokenize=False, add_generation_prompt=True):
                return 'SYS<Query>:q<Doc>:' + str(len(messages[1]['content']))

            def __call__(self, text, images=None, padding=True, do_resize=False, return_tensors='pt'):
                threads['mm_proc'].append(threading.current_thread().name)
                overlap.wait()  # opens ONLY while gpu_thread is simultaneously running another slice!
                rows = [[10, 20, 30, 40 + i] for i in range(len(text))]
                masks = [[1, 1, 1, 1] for _ in range(len(text))]
                return {
                    'input_ids': MiniTensor(rows, dtype='long', device='cpu'),
                    'attention_mask': MiniTensor(masks, dtype='long', device='cpu'),
                    'pixel_values': MiniTensor([1.0] * len(images or ()), dtype='float', device='cpu'),
                }

        inference.mm_processor = MmProcessor()
        inference.mm_reranker = object()

        def run_slice(kind, key, payloads, prepared=None):
            threads['gpu'].append(threading.current_thread().name)
            if kind == 'embed':
                overlap.wait()
                return [b'v'] * len(payloads)
            req = payloads[0]
            seen_prepared.append(req.prepared)
            # Every PIL image was already closed on mm_prep thread before gpu_thread even saw the slice!
            self.assertTrue(all(img is None for _, img in req.documents))
            return [[0.5, 1.5]]

        inference._run_slice = run_slice

        def prepare_mm(data, edge):
            img = Img(data)
            opened.append(img)
            return img

        with patch.dict(sys.modules, {'torch': fake_torch}):
            frontend = inference._frontend()
            frontend._prepare_mm = prepare_mm
            self.addCleanup(frontend.close)
            busy_embed = asyncio.create_task(frontend.embed([{'type': 'text', 'text': 'bulk'}], Lane.L2))
            mm_req = core.MultimodalRerankRequest('q', 'judge', (
                core.MultimodalDocument('cap a', b'a'), core.MultimodalDocument('cap b', b'b')))
            mm_task = asyncio.create_task(frontend.rerank_multimodal(mm_req))
            _, margins = await asyncio.wait_for(asyncio.gather(busy_embed, mm_task), TIMEOUT_S)

        self.assertEqual(margins, [0.5, 1.5])
        self.assertEqual(len(threads['mm_proc']), 1)
        self.assertTrue(threads['mm_proc'][0].startswith('mm_prep'))
        self.assertTrue(all(name.startswith('cuda') for name in threads['gpu']))
        self.assertEqual([img.closes for img in opened], [1, 1])
        # Verify host tensors were pinned on mm_prep thread; VLM prefix cache is off by default (suffix_feats=None).
        (prep,) = seen_prepared
        self.assertIsNotNone(prep)
        _, full_feats, suffix_feats = prep['batches'][0]
        self.assertTrue(full_feats['input_ids'].is_pinned())
        self.assertTrue(full_feats['pixel_values'].is_pinned())
        self.assertIsNone(suffix_feats)

    async def test_mm_score_cancellation_during_cpu_prep_closes_images_after_processor_finishes(self):
        fake_torch = fake_torch_module()
        _, inference = self.make_inference()
        entered, release = threading.Event(), threading.Event()
        all_closed = asyncio.Event()
        closed_while_reading = []
        opened = []

        class Img:
            def __init__(self):
                self.width, self.height = 512, 352
                self.closes = 0

            def close(self):
                self.closes += 1
                if len(opened) == 2 and all(img.closes > 0 for img in opened):
                    loop.call_soon_threadsafe(all_closed.set)

        class BlockingMmProcessor:
            tokenizer = None

            def apply_chat_template(self, messages, tokenize=False, add_generation_prompt=True):
                return 'SYS<Query>:q<Doc>:x'

            def __call__(self, text, images=None, padding=True, do_resize=False, return_tensors='pt'):
                entered.set()
                assert release.wait(TIMEOUT_S)
                closed_while_reading.append(any(img.closes > 0 for img in opened))
                return {'input_ids': MiniTensor([[1, 2]] * len(text)),
                        'attention_mask': MiniTensor([[1, 1]] * len(text))}

        inference.mm_processor = BlockingMmProcessor()
        inference.mm_reranker = object()
        inference._run_slice = lambda *args, **kwargs: (_ for _ in ()).throw(AssertionError('never reaches GPU'))
        loop = asyncio.get_running_loop()

        def prepare_mm(data, edge):
            img = Img()
            opened.append(img)
            return img

        with patch.dict(sys.modules, {'torch': fake_torch}):
            frontend = inference._frontend()
            frontend._prepare_mm = prepare_mm
            self.addCleanup(frontend.close)
            mm_req = core.MultimodalRerankRequest('q', 'judge', (
                core.MultimodalDocument('a', b'a'), core.MultimodalDocument('b', b'b')))
            task = asyncio.create_task(frontend.rerank_multimodal(mm_req))
            await in_thread(entered)
            task.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await task
            self.assertEqual([img.closes for img in opened], [0, 0])  # still under mm_processor
            release.set()
            await asyncio.wait_for(all_closed.wait(), TIMEOUT_S)

        self.assertEqual(closed_while_reading, [False])
        self.assertEqual([img.closes for img in opened], [1, 1])

    def test_embed_prefetch_pins_cpu_tensors_before_handoff(self):
        fake_torch = fake_torch_module()
        module, inference = self.make_inference()

        class Embedder:
            def preprocess(self, payloads):
                return {'input_ids': MiniTensor([[1, 2]], dtype='long', device='cpu'),
                        'pixel_values': MiniTensor([[0.5]], dtype='float', device='cpu')}

        inference.embedder = Embedder()
        with patch.dict(sys.modules, {'torch': fake_torch}):
            features = inference._prefetch_slice('text', ['hello'])
        self.assertTrue(features['input_ids'].is_pinned())
        self.assertTrue(features['pixel_values'].is_pinned())

    async def test_packed_varlen_score_prep_runs_on_score_cpu_thread_and_pins_cu_seqlens(self):
        fake_torch = fake_torch_module()
        fake_torch.int32 = 'int32'
        module, _ = load_entrypoint({'RERANKER_ATTN': 'fa2'})
        inference = object.__new__(module.Inference)
        inference.embedder = None
        inference.mm_processor = None
        inference.mm_reranker = None
        inference._init_preprocess_worker()
        inference.gpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='cuda')
        inference.frontend = None
        self.addCleanup(inference.gpu_thread.shutdown, wait=True)
        self.addCleanup(inference.cpu_thread.shutdown, wait=True)
        self.addCleanup(inference.score_cpu_thread.shutdown, wait=True)
        self.addCleanup(inference.classify_cpu_thread.shutdown, wait=True)
        self.addCleanup(inference.mm_cpu_thread.shutdown, wait=True)

        threads = {'tok': [], 'gpu': []}

        class Tokenizer:
            truncation_side = 'right'

            def __call__(self, texts, add_special_tokens=False, truncation=False, max_length=None, verbose=False):
                threads['tok'].append(threading.current_thread().name)
                return {'input_ids': [[ord(c) for c in text] for text in texts]}

            def encode(self, text, add_special_tokens=False):
                return [ord(c) for c in text]

            def pad(self, *args, **kwargs):
                raise AssertionError('packed varlen path must not pad on CPU')

        inference.tokenizer = Tokenizer()
        inference.prefix = [1, 2]
        inference.suffix = [3, 4]
        seen_prepared = []

        def run_slice(kind, key, payloads, prepared=None):
            threads['gpu'].append(threading.current_thread().name)
            seen_prepared.extend(req.prepared for req in payloads)
            return [[float(i) for i in range(len(req.pairs))] for req in payloads]

        inference._run_slice = run_slice
        with patch.dict(sys.modules, {'torch': fake_torch}):
            frontend = inference._frontend()
            self.addCleanup(frontend.close)
            req = rr.parse_request({
                'query': 'storm',
                'texts': [
                    'short doc one',
                    'a longer passage describing maritime weather and coastal tides in detail',
                    'third varied document',
                ],
            })
            margins = await asyncio.wait_for(frontend.rerank(req), TIMEOUT_S)

        self.assertEqual(margins, [0.0, 1.0, 2.0])
        self.assertTrue(threads['tok'] and all(name.startswith('score_prep') for name in threads['tok']))
        self.assertTrue(threads['gpu'] and all(name.startswith('cuda') for name in threads['gpu']))
        (prep,) = seen_prepared
        self.assertIsNotNone(prep['packed_batches'])
        _, _, packed = prep['packed_batches'][0]
        self.assertTrue(packed['input_ids'].is_pinned())
        self.assertTrue(packed['position_ids'].is_pinned())
        self.assertTrue(packed['cu_seq_lens_q'].is_pinned())
        self.assertTrue(packed['last_token_indices'].is_pinned())
        self.assertEqual(packed['num_seqs'], 3)

    async def test_l1_classify_cpu_prep_never_blocks_l0_rerank_cpu_prep(self):
        """P2-2: L0 /rerank and L1 /v1/classify tokenize concurrently on separate CPU threads."""
        fake_torch = fake_torch_module()
        _, inference = self.make_inference()
        overlap = threading.Barrier(2, timeout=TIMEOUT_S)
        threads = {'rerank': [], 'classify': []}

        class IsolatedTokenizer:
            def __init__(self, bucket):
                self.bucket = bucket
                self.truncation_side = 'right'

            def __call__(self, texts, add_special_tokens=False, truncation=False, max_length=None, verbose=False):
                threads[self.bucket].append(threading.current_thread().name)
                if len(threads[self.bucket]) == 1:
                    overlap.wait()  # opens ONLY if L0 rerank and L1 classify tokenize simultaneously!
                ids = [[ord(c) for c in text] for text in texts]
                return {'input_ids': [row[:max_length] if truncation else row for row in ids]}

            def encode(self, text, add_special_tokens=False):
                return [ord(c) for c in text]

            def decode(self, ids, skip_special_tokens=False, clean_up_tokenization_spaces=False):
                return ''.join(map(chr, ids))

            def pad(self, items, padding=True, return_tensors='pt'):
                max_len = max(len(item['input_ids']) for item in items)
                ids = [[0] * (max_len - len(it['input_ids'])) + list(it['input_ids']) for it in items]
                masks = [[0] * (max_len - len(it['input_ids'])) + [1] * len(it['input_ids']) for it in items]
                return {'input_ids': MiniTensor(ids, dtype='long', device='cpu'),
                        'attention_mask': MiniTensor(masks, dtype='long', device='cpu')}

        inference.tokenizer = IsolatedTokenizer('rerank')
        inference.classify_tokenizer = IsolatedTokenizer('classify')
        inference.prefix = [1, 2, 3]
        inference.suffix = [4, 5]
        inference._run_slice = lambda kind, key, payloads, prepared=None: [
            [float(i) for i in range(len(req.pairs))] for req in payloads
        ]

        with patch.dict(sys.modules, {'torch': fake_torch}):
            frontend = inference._frontend()
            self.addCleanup(frontend.close)
            cls_req = core.parse_classify_request({
                'article': 'harbour storm warning', 'alerts': ['storm', 'strike'], 'role_order': 'article_first'})
            rerank_req = rr.parse_request({'query': 'harbour', 'texts': ['doc alpha', 'doc beta']})
            cls_task = asyncio.create_task(frontend.classify(cls_req))
            rerank_task = asyncio.create_task(frontend.rerank(rerank_req))
            cls_out, rerank_out = await asyncio.wait_for(asyncio.gather(cls_task, rerank_task), TIMEOUT_S)

        self.assertEqual(cls_out, [0.0, 1.0])
        self.assertEqual(rerank_out, [0.0, 1.0])
        self.assertTrue(threads['rerank'] and all(n.startswith('score_prep') for n in threads['rerank']))
        self.assertTrue(threads['classify'] and all(n.startswith('classify_prep') for n in threads['classify']))


if __name__ == '__main__':
    unittest.main()
