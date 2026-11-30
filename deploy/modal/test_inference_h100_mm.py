"""GPU-free tests of the opt-in co-located multimodal reranker (POST /v1/rerank-multimodal)."""
import asyncio
import base64
import io
import json
import pathlib
import sys
import unittest

HERE = pathlib.Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import inference_h100_core as core  # noqa: E402
import reranker_api as rr  # noqa: E402
from inference_h100_core import Lane  # noqa: E402
from test_inference_h100 import RERANKER, TOKEN, FakeBackend, load_entrypoint  # noqa: E402

try:
    from PIL import Image
except ImportError:  # pragma: no cover - PIL is in the deploy image and the CI requirements
    Image = None

MM_MODEL = 'Qwen/Qwen3-VL-Reranker-2B'
JPEG_MAGIC = b'\xff\xd8\xff\xe0' + b'\x00' * 32
PNG_MAGIC = b'\x89PNG\r\n\x1a\n' + b'\x00' * 32


def b64(data):
    return base64.b64encode(data).decode()


def jpeg_bytes(width, height, color=(200, 30, 30)):
    buffer = io.BytesIO()
    Image.new('RGB', (width, height), color).save(buffer, 'JPEG', quality=80)
    return buffer.getvalue()


class EntrypointTest(unittest.TestCase):
    def test_disabled_by_default_and_never_loaded(self):
        module, recorded = load_entrypoint()
        self.assertFalse(module.MM_RERANKER_ENABLED)
        self.assertEqual(module.MM_RERANKER_MODEL, 'off')
        self.assertIsNone(module.MM_RERANKER_REVISION)
        (cls,) = recorded['cls']
        self.assertEqual((cls['gpu'], cls['min_containers'], cls['max_containers']), ('H100', 1, 1))
        self.assertEqual(module.EMBEDDER[0], 'google/embeddinggemma-2')

    def test_opt_in_pins_the_apache_2b_revision_on_the_same_single_h100(self):
        module, recorded = load_entrypoint({'MM_RERANKER_MODEL': MM_MODEL})
        self.assertTrue(module.MM_RERANKER_ENABLED)
        self.assertEqual(module.MM_RERANKER_REVISION, '4bd860ac4f15ad1897a214615cccc700f8f71818')
        self.assertEqual(module.MM_RERANKER_LICENSE, 'apache-2.0')
        (cls,) = recorded['cls']  # still exactly one GPU class: co-located, never a second container
        self.assertEqual((cls['gpu'], cls['max_containers']), ('H100', 1))
        self.assertEqual(module.EMBEDDER[0], 'google/embeddinggemma-2')
        (gateway,) = recorded['function']
        for image in (cls['image'], gateway['image']):
            self.assertEqual(image.env_vars['MM_RERANKER_MODEL'], MM_MODEL)
            self.assertEqual(image.env_vars['RERANKER_MODEL'], RERANKER)
            self.assertEqual(image.env_vars['RERANKER_QUANT'], 'bf16')

    def test_unknown_model_is_refused_at_import(self):
        for model in ('Qwen/Qwen3-VL-Reranker-8B', 'some/other-model', ''):
            with self.subTest(model=model), self.assertRaises(ValueError):
                load_entrypoint({'MM_RERANKER_MODEL': model})


class ParseRequestTest(unittest.TestCase):
    def parse(self, **overrides):
        body = {'query': 'harbour storm', 'documents': [{'text': 'caption', 'image_base64': b64(JPEG_MAGIC)}]}
        body.update(overrides)
        return core.parse_multimodal_rerank_request(body)

    def test_valid_forms(self):
        request = self.parse(documents=[
            {'text': 'caption only'},
            {'image_base64': b64(JPEG_MAGIC)},
            {'text': 't', 'image': {'data': b64(PNG_MAGIC), 'media_type': 'image/png'}},
            {'image': {'data': b64(b'RIFF\x00\x00\x00\x00WEBPVP8 ')}},
        ], instruction='judge', max_image_edge=384, raw_score=True)
        self.assertEqual(request.query, 'harbour storm')
        self.assertEqual(request.instruction, 'judge')
        self.assertEqual(request.max_image_edge, 384)
        self.assertTrue(request.raw_score)
        self.assertEqual([(d.text, d.image is not None) for d in request.documents],
                         [('caption only', False), (None, True), ('t', True), (None, True)])
        self.assertEqual(request.documents[1].image, JPEG_MAGIC)
        default = self.parse()
        self.assertIsNone(default.instruction)
        self.assertEqual((default.max_image_edge, default.raw_score), (512, False))

    def test_rejections(self):
        big = b'\xff\xd8\xff' + b'\x00' * core.MM_MAX_IMAGE_BYTES
        cases = {
            'too many documents': dict(documents=[{'text': 'x'}] * 33),
            'no documents': dict(documents=[]),
            'empty document': dict(documents=[{}]),
            'unknown document key': dict(documents=[{'text': 'x', 'url': 'http://example.invalid/a.jpg'}]),
            'both image forms': dict(documents=[{'image': {'data': b64(JPEG_MAGIC)}, 'image_base64': b64(JPEG_MAGIC)}]),
            'oversized image': dict(documents=[{'image_base64': b64(big)}]),
            'invalid base64': dict(documents=[{'image_base64': '***'}]),
            'not an image': dict(documents=[{'image_base64': b64(b'<svg>' + b'0' * 32)}]),
            'media type mismatch': dict(documents=[{'image': {'data': b64(JPEG_MAGIC), 'media_type': 'image/png'}}]),
            'unsupported media type': dict(documents=[{'image': {'data': b64(JPEG_MAGIC), 'media_type': 'image/gif'}}]),
            'long text': dict(documents=[{'text': 'x' * (core.MM_MAX_TEXT_BYTES + 1)}]),
            'long query': dict(query='q' * (core.MM_MAX_QUERY_BYTES + 1)),
            'blank query': dict(query='   '),
            'long instruction': dict(instruction='i' * (core.MM_MAX_INSTRUCTION_BYTES + 1)),
            'edge too small': dict(max_image_edge=128),
            'edge too large': dict(max_image_edge=2048),
            'edge not int': dict(max_image_edge=512.0),
            'raw_score not bool': dict(raw_score=1),
            'unknown top-level key': dict(model='x'),
        }
        for name, overrides in cases.items():
            with self.subTest(name), self.assertRaises(core.InvalidRequest):
                self.parse(**overrides)
        with self.assertRaises(core.InvalidRequest):
            core.parse_multimodal_rerank_request(['not', 'an', 'object'])


class PromptTest(unittest.TestCase):
    def test_exact_model_card_template(self):
        messages = core.mm_messages('judge photos', 'storm', 'A caption', True)
        self.assertEqual(messages, [
            {'role': 'system', 'content': [{'type': 'text', 'text': (
                'Judge whether the Document meets the requirements based on the Query and the Instruct '
                'provided. Note that the answer can only be "yes" or "no".')}]},
            {'role': 'user', 'content': [
                {'type': 'text', 'text': '<Instruct>: judge photos'},
                {'type': 'text', 'text': '<Query>:'}, {'type': 'text', 'text': 'storm'},
                {'type': 'text', 'text': '\n<Document>:'},
                {'type': 'image'},
                {'type': 'text', 'text': 'A caption'}]}])

    def test_defaults_and_empty_documents(self):
        text_only = core.mm_messages(None, 'q', 'caption', False)[1]['content']
        self.assertEqual(text_only[0]['text'], '<Instruct>: ' + core.MM_INSTRUCTION)
        self.assertNotIn({'type': 'image'}, text_only)
        self.assertEqual(text_only[-1], {'type': 'text', 'text': 'caption'})
        image_only = core.mm_messages('i', 'q', None, True)[1]['content']
        self.assertEqual(image_only[-1], {'type': 'image'})
        empty = core.mm_messages('i', 'q', None, False)[1]['content']
        self.assertEqual(empty[-1], {'type': 'text', 'text': 'NULL'})

    def test_label_ids_are_asserted(self):
        core.check_mm_label_ids(9693, 2152)
        for ids in ((2152, 9693), (9693, None), (1, 2)):
            with self.subTest(ids=ids), self.assertRaises(ValueError):
                core.check_mm_label_ids(*ids)
        core.check_mm_logit_score_config({'true_token_id': 9693, 'false_token_id': 2152})
        core.check_mm_logit_score_config({})
        with self.assertRaises(ValueError):
            core.check_mm_logit_score_config({'true_token_id': 2152, 'false_token_id': 9693})

    def test_margins_are_yes_minus_no_and_finite(self):
        self.assertEqual(core.mm_margins([[1.0, 4.5], [3.0, -1.0]], 2), [3.5, -4.0])
        for rows, count in (([[1.0, 2.0]], 2), ([[float('nan'), 1.0]], 1), ([[1.0, float('inf')]], 1)):
            with self.subTest(rows=rows), self.assertRaises(RuntimeError):
                core.mm_margins(rows, count)


class ImageGridTest(unittest.TestCase):
    def test_smart_resize_snaps_to_the_32px_grid_within_the_budget(self):
        for height, width in ((341, 512), (512, 512), (300, 1024), (40, 40), (1000, 700)):
            with self.subTest(size=(height, width)):
                h, w = core.smart_resize(height, width)
                self.assertEqual((h % 32, w % 32), (0, 0))
                self.assertLessEqual(h * w, 512 * 512)
                self.assertGreaterEqual(h * w, 4 * 32 * 32)

    @unittest.skipIf(Image is None, 'PIL not installed')
    def test_prepare_mm_image_bounds_visual_tokens(self):
        image = core.prepare_mm_image(jpeg_bytes(1600, 1200), 512)
        try:
            self.assertEqual((image.width % 32, image.height % 32), (0, 0))
            self.assertLessEqual(core.visual_tokens(image), 256)
            self.assertEqual(image.mode, 'RGB')
        finally:
            image.close()
        with self.assertRaises(Exception):
            core.prepare_mm_image(JPEG_MAGIC, 512)  # a truncated JPEG never reaches the GPU


class ResponseTest(unittest.TestCase):
    def test_same_shape_and_order_as_rerank(self):
        request = core.MultimodalRerankRequest('q', None, (
            core.MultimodalDocument('t', None), core.MultimodalDocument(None, JPEG_MAGIC),
            core.MultimodalDocument('t', JPEG_MAGIC)))
        ranks = core.mm_response_ranks([0.5, 3.0, -2.0], request)
        self.assertEqual([r['index'] for r in ranks], [1, 0, 2])
        self.assertEqual([r['mode'] for r in ranks], ['image', 'text', 'image_text'])
        self.assertEqual([r['raw_score'] for r in ranks], [3.0, 0.5, -2.0])
        self.assertAlmostEqual(ranks[0]['score'], rr.sigmoid(3.0))
        raw = core.mm_response_ranks([0.5, 3.0, -2.0], core.MultimodalRerankRequest(
            'q', None, request.documents, raw_score=True))
        self.assertEqual([r['score'] for r in raw], [3.0, 0.5, -2.0])
        text_ranks = rr.response_ranks([0.5, 3.0, -2.0], rr.parse_request({'query': 'q', 'texts': ['a', 'b', 'c']}))
        self.assertEqual([set(r) - {'mode'} for r in ranks], [set(r) for r in text_ranks])
        with self.assertRaises(RuntimeError):
            core.mm_response_ranks([1.0], request)


class MultimodalBackend(FakeBackend):
    async def rerank_multimodal(self, request):
        self.calls.append(('rerank_multimodal', request))
        if self.error:
            raise self.error
        return self.margins


class RouteTest(unittest.IsolatedAsyncioTestCase):
    body = {'query': 'harbour storm', 'documents': [
        {'text': 'caption', 'image_base64': b64(JPEG_MAGIC)}, {'text': 'article text'}]}

    async def call(self, path, body=None, *, method='POST', backend=None, enabled=True, token=f'Bearer {TOKEN}'):
        backend = backend or MultimodalBackend()
        kwargs = {'mm_reranker_model': MM_MODEL, 'mm_reranker_revision': 'rev-mm'} if enabled else {}
        app = core.create_app(TOKEN, backend, reranker_model=RERANKER, reranker_revision='rev', **kwargs)
        messages = []
        payload = json.dumps(body).encode() if body is not None else b''

        async def receive():
            return {'type': 'http.request', 'body': payload, 'more_body': False}

        async def send(message):
            messages.append(message)

        headers = [] if token is None else [(b'authorization', token.encode())]
        await app({'type': 'http', 'method': method, 'path': path, 'headers': headers}, receive, send)
        start, response = messages
        return start['status'], dict(start['headers']), json.loads(response['body']), backend

    async def test_disabled_answers_503_after_auth_and_never_calls_the_backend(self):
        status, _, body, backend = await self.call(core.MM_RERANK_ROUTE, self.body, enabled=False)
        self.assertEqual((status, body['error']['code']), (503, 'multimodal_reranker_disabled'))
        self.assertEqual(backend.calls, [])
        status, headers, _, _ = await self.call(core.MM_RERANK_ROUTE, self.body, enabled=False, token=None)
        self.assertEqual(status, 401)  # auth is identical to /rerank and runs first
        self.assertEqual(headers[b'www-authenticate'], b'Bearer')
        status, _, _, _ = await self.call(core.MM_RERANK_ROUTE, method='GET', enabled=False)
        self.assertEqual(status, 405)

    async def test_existing_routes_are_unchanged_when_disabled_or_enabled(self):
        outputs = []
        for enabled in (False, True):
            rerank = await self.call('/rerank', {'query': 'q', 'texts': ['a', 'b']}, enabled=enabled)
            health = await self.call('/health', method='GET', enabled=enabled)
            outputs.append((rerank[0], rerank[2], health[2]))
        (rerank_off, ranks_off, health_off), (rerank_on, ranks_on, health_on) = outputs
        self.assertEqual((rerank_off, ranks_off), (rerank_on, ranks_on))
        self.assertNotIn('mm_reranker', health_off)
        self.assertEqual(health_on.pop('mm_reranker'), {'model': MM_MODEL, 'revision': 'rev-mm'})
        self.assertEqual(health_on, health_off)

    async def test_scores_and_returns_the_rerank_shape(self):
        status, _, body, backend = await self.call(core.MM_RERANK_ROUTE, {**self.body, 'raw_score': True})
        self.assertEqual(status, 200)
        self.assertEqual(body, [{'index': 0, 'score': 1.5, 'raw_score': 1.5, 'mode': 'image_text'},
                                {'index': 1, 'score': -2.0, 'raw_score': -2.0, 'mode': 'text'}])
        ((kind, request),) = backend.calls
        self.assertEqual(kind, 'rerank_multimodal')
        self.assertEqual(request.documents[0].image, JPEG_MAGIC)

    async def test_errors_follow_rerank(self):
        status, _, body, _ = await self.call(core.MM_RERANK_ROUTE, {'query': 'q', 'documents': [{}]})
        self.assertEqual((status, body['error']['code'], body['error']['param']), (400, 'invalid_request', 'documents'))
        status, headers, _, _ = await self.call(core.MM_RERANK_ROUTE, self.body,
                                                backend=MultimodalBackend(error=core.Overloaded(3)))
        self.assertEqual((status, headers[b'retry-after']), (429, b'3'))
        status, _, body, _ = await self.call(core.MM_RERANK_ROUTE, self.body,
                                             backend=MultimodalBackend(error=RuntimeError('secret input')))
        self.assertEqual((status, body['error']['code']), (503, 'reranking_failed'))
        self.assertNotIn('secret', json.dumps(body))
        import embedding_api as emb
        status, _, body, _ = await self.call(core.MM_RERANK_ROUTE, self.body,
                                             backend=MultimodalBackend(error=emb.InvalidRequest('input')))
        self.assertEqual(status, 400)


class FakeImage:
    def __init__(self, width=512, height=352):
        self.width, self.height, self.closed = width, height, False

    def close(self):
        self.closed = True


class FrontendTest(unittest.IsolatedAsyncioTestCase):
    async def test_one_l0_slice_with_decoded_images_in_order(self):
        seen = []

        async def execute(piece):
            seen.append(piece)
            return [[float(i) for i in range(len(piece.payloads[0].documents))]]

        decoded = []

        def prepare_mm(data, edge):
            image = FakeImage()
            decoded.append((data, edge, image))
            return image

        frontend = core.InferenceFrontend(execute, prepare_mm=prepare_mm)
        try:
            request = core.MultimodalRerankRequest('q', None, (
                core.MultimodalDocument('a', JPEG_MAGIC), core.MultimodalDocument('b', None),
                core.MultimodalDocument(None, PNG_MAGIC)), max_image_edge=384)
            margins = await frontend.rerank_multimodal(request)
        finally:
            frontend.close()
        self.assertEqual(margins, [0.0, 1.0, 2.0])
        (piece,) = seen
        self.assertEqual((piece.lane, piece.kind), (Lane.L0, 'score'))
        (score,) = piece.payloads
        self.assertIsInstance(score, core.MultimodalScoreRequest)
        self.assertEqual(score.instruction, core.MM_INSTRUCTION)
        self.assertEqual([text for text, _ in score.documents], ['a', 'b', None])
        self.assertIs(score.documents[0][1], decoded[0][2])
        self.assertIsNone(score.documents[1][1])
        self.assertEqual([(data, edge) for data, edge, _ in decoded], [(JPEG_MAGIC, 384), (PNG_MAGIC, 384)])

    async def test_an_invalid_image_closes_its_decoded_siblings(self):
        opened = []

        def prepare_mm(data, edge):
            if data == PNG_MAGIC:
                raise core.InvalidRequest('documents')
            image = FakeImage()
            opened.append(image)
            return image

        async def execute(piece):  # pragma: no cover - never reached
            raise AssertionError('must not dispatch')

        frontend = core.InferenceFrontend(execute, prepare_mm=prepare_mm)
        try:
            request = core.MultimodalRerankRequest('q', None, (
                core.MultimodalDocument('a', JPEG_MAGIC), core.MultimodalDocument(None, PNG_MAGIC)))
            with self.assertRaises(core.InvalidRequest):
                await frontend.rerank_multimodal(request)
        finally:
            frontend.close()
        self.assertTrue(opened and all(image.closed for image in opened))


class FakeTensor:
    """Just enough of a logits tensor: [:, -1, :], [:, ids], .float(), .tolist()."""

    def __init__(self, rows):
        self.rows = rows

    def __getitem__(self, key):
        if len(key) == 3:  # [:, -1, :] -> last position of every row
            return FakeTensor([row[-1] for row in self.rows])
        _, ids = key
        return FakeTensor([[row[i] for i in ids] for row in self.rows])

    def float(self):
        return self

    def tolist(self):
        return self.rows


class GpuScoreTest(unittest.TestCase):
    def make(self, yes_minus_no):
        module, _ = load_entrypoint({'MM_RERANKER_MODEL': MM_MODEL})
        module._to_cuda_bf16 = lambda value: value
        inference = object.__new__(module.Inference)
        calls = {'processor': [], 'model': [], 'templates': []}
        margins = iter(yes_minus_no)

        class Processor:
            def apply_chat_template(self, messages, **kwargs):
                calls['templates'].append((messages, kwargs))
                return json.dumps(messages)

            def __call__(self, **kwargs):
                calls['processor'].append(kwargs)
                return {'input_ids': kwargs['text']}

        class Model:
            def __call__(self, **kwargs):
                calls['model'].append(kwargs)
                rows = []
                for _ in kwargs['input_ids']:
                    vocab = [0.0] * (core.MM_YES_TOKEN_ID + 1)
                    vocab[core.MM_YES_TOKEN_ID] = next(margins)
                    vocab[core.MM_NO_TOKEN_ID] = 0.25
                    rows.append([[9.0] * 4, vocab])  # two positions; only the last is read
                return type('Out', (), {'logits': FakeTensor(rows)})()

        inference.mm_processor, inference.mm_reranker = Processor(), Model()
        return inference, calls

    def test_one_batched_forward_for_top30_with_exact_margins(self):
        yes = [float(i) for i in range(30)]
        inference, calls = self.make(yes)
        images = [FakeImage() if i % 2 == 0 else None for i in range(30)]
        request = core.MultimodalScoreRequest('storm', 'judge', tuple((f'caption {i}', images[i]) for i in range(30)))
        margins = inference._mm_score(request)
        # Pairs are batched by length, so the fake logits come back in planned order; recompute expected.
        (call,) = calls['model']
        self.assertEqual((call['use_cache'], call['logits_to_keep']), (False, 1))
        (proc,) = calls['processor']
        self.assertEqual(len(proc['text']), 30)
        self.assertFalse(proc['do_resize'])
        self.assertEqual(len(proc['images']), 15)
        self.assertEqual(sorted(margins), [y - 0.25 for y in yes])
        for messages, kwargs in calls['templates']:
            self.assertEqual(kwargs, {'tokenize': False, 'add_generation_prompt': True})
            self.assertEqual(messages[1]['content'][0]['text'], '<Instruct>: judge')
        self.assertTrue(all(image.closed for image in images if image is not None))

    def test_large_slices_split_under_the_token_budget_and_keep_order(self):
        count = 32
        inference, calls = self.make([0.0] * count)
        texts = [('x' * 8000 if i % 3 == 0 else 'short') for i in range(count)]
        request = core.MultimodalScoreRequest('q', 'i', tuple((t, FakeImage()) for t in texts))
        margins = inference._mm_score(request)
        self.assertGreater(len(calls['model']), 1)
        for proc in calls['processor']:
            self.assertLessEqual(len(proc['text']), core.MM_MAX_BATCH_SIZE)
        self.assertEqual(len(margins), count)

    def test_disabled_model_fails_the_slice_and_still_closes_images(self):
        module, _ = load_entrypoint()
        inference = object.__new__(module.Inference)
        inference.mm_reranker = inference.mm_processor = None
        image = FakeImage()
        with self.assertRaises(RuntimeError):
            inference._mm_score(core.MultimodalScoreRequest('q', 'i', (('t', image),)))
        self.assertTrue(image.closed)


if __name__ == '__main__':
    unittest.main()
