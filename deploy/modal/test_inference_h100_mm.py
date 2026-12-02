"""GPU-free tests of the opt-in co-located multimodal reranker (POST /v1/rerank-multimodal)."""
import asyncio
import base64
import io
import json
import math
import os
import pathlib
import random
import subprocess
import sys
import types
import unittest
from unittest.mock import patch

HERE = pathlib.Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import embedding_api as emb  # noqa: E402
import inference_h100_core as core  # noqa: E402
import reranker_api as rr  # noqa: E402
from inference_h100_core import Lane  # noqa: E402
from test_inference_h100 import (  # noqa: E402
    RERANKER,
    TOKEN,
    FakeBackend,
    FakeDynamicCache,
    FakeDynamicLayer,
    MiniTensor,
    fake_torch_module,
    load_entrypoint,
)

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
            self.assertEqual(image.env_vars['MM_IMAGE_MAX_EDGE'], '512')
            self.assertEqual(image.env_vars['RERANKER_MODEL'], RERANKER)
            self.assertEqual(image.env_vars['RERANKER_QUANT'], 'bf16')

    def test_mm_image_max_edge_env_default_override_and_validation(self):
        default_mod, _ = load_entrypoint()
        self.assertEqual(default_mod.MM_IMAGE_MAX_EDGE, 512)
        for edge in ('384', '448', '512'):
            with self.subTest(edge=edge):
                module, recorded = load_entrypoint({'MM_RERANKER_MODEL': MM_MODEL, 'MM_IMAGE_MAX_EDGE': edge})
                self.assertEqual(module.MM_IMAGE_MAX_EDGE, int(edge))
                (cls,) = recorded['cls']
                (gateway,) = recorded['function']
                self.assertEqual(cls['image'].env_vars['MM_IMAGE_MAX_EDGE'], edge)
                self.assertEqual(gateway['image'].env_vars['MM_IMAGE_MAX_EDGE'], edge)
        for bad in ('128', '2048', 'abc', '', '512.5'):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                load_entrypoint({'MM_IMAGE_MAX_EDGE': bad})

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
        with patch.dict(os.environ, {'MM_IMAGE_MAX_EDGE': '384'}, clear=False):
            env_default = self.parse()
            self.assertEqual(env_default.max_image_edge, 384)
            overridden = self.parse(max_image_edge=448)
            self.assertEqual(overridden.max_image_edge, 448)

    def test_image_query_with_and_without_caption_is_acknowledged(self):
        for text, mode in ((None, 'image'), ('query caption', 'image_text')):
            with self.subTest(mode=mode):
                request = self.parse(query=text, query_image_base64=b64(PNG_MAGIC))
                self.assertEqual((request.query, request.query_image), (text, PNG_MAGIC))
                (rank,) = core.mm_response_ranks([0.5], request)
                self.assertEqual(rank['query_mode'], mode)
        with self.assertRaises(core.InvalidRequest):
            self.parse(query=None, query_image_base64='not base64')
        control = self.parse()
        (rank,) = core.mm_response_ranks([0.5], control)
        self.assertNotIn('query_mode', rank)

    def test_rejections(self):
        big = b'\xff\xd8\xff' + b'\x00' * core.MM_MAX_IMAGE_BYTES
        cases = {
            'too many documents': dict(documents=[{'text': 'x'}] * 33),
            'no documents': dict(documents=[]),
            'empty document': dict(documents=[{}]),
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
            'aspect_verify not bool': dict(aspect_verify=1),
            'aspect_verify null': dict(aspect_verify=None),
            'aspect_verify string': dict(aspect_verify='true'),
            'weak_caption_image_only not bool': dict(weak_caption_image_only='on'),
            'weak_caption_image_only null': dict(weak_caption_image_only=None),
            'budget_ms zero': dict(budget_ms=0),
            'budget_ms too large': dict(budget_ms=core.MM_MAX_BUDGET_MS + 1),
            'budget_ms float': dict(budget_ms=250.0),
            'budget_ms bool': dict(budget_ms=True),
            'budget_ms string': dict(budget_ms='250'),
            'budget_ms null': dict(budget_ms=None),
            'unknown document key cannot stand in for content': dict(documents=[{'url': 'http://example.invalid/a.jpg'}]),
            'image object without data': dict(documents=[{'image': {'media_type': 'image/jpeg'}}]),
        }
        for name, overrides in cases.items():
            with self.subTest(name), self.assertRaises(core.InvalidRequest):
                self.parse(**overrides)
        with self.assertRaises(core.InvalidRequest):
            core.parse_multimodal_rerank_request(['not', 'an', 'object'])
        for name, param in (('aspect_verify', 'aspect_verify'), ('weak_caption_image_only', 'weak_caption_image_only'),
                            ('budget_ms', 'budget_ms')):
            with self.subTest(param=name), self.assertRaises(core.InvalidRequest) as caught:
                self.parse(**{name: 'x'})
            self.assertEqual(caught.exception.param, param)

    def test_unknown_keys_from_newer_plugins_are_ignored_at_every_level(self):
        # Rule 9: a newer plugin may send keys this server does not know; they never change the request.
        plain = self.parse(documents=[{'text': 'caption', 'image': {'data': b64(JPEG_MAGIC)}}],
                           aspects=[{'text': 'harbour', 'role': 'entity'}])
        noisy = self.parse(
            model='x', future_knob={'nested': [1, 2]}, rerank_policy='v9',
            documents=[{'text': 'caption', 'image': {'data': b64(JPEG_MAGIC), 'width': 640}, 'url': 'u',
                        'thumbnail_version': 3}],
            aspects=[{'text': 'harbour', 'role': 'entity', 'weight': 0.5}])
        self.assertEqual(noisy, plain)

    def test_opt_ins_default_off_and_parse_when_sent(self):
        default = self.parse()
        self.assertEqual((default.aspect_verify, default.weak_caption_image_only, default.budget_ms),
                         (False, False, None))
        request = self.parse(aspect_verify=True, weak_caption_image_only=True, budget_ms=400)
        self.assertEqual((request.aspect_verify, request.weak_caption_image_only, request.budget_ms),
                         (True, True, 400))
        self.assertEqual(self.parse(budget_ms=core.MM_MAX_BUDGET_MS).budget_ms, core.MM_MAX_BUDGET_MS)
        self.assertEqual(self.parse(budget_ms=1).budget_ms, 1)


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

    def test_extreme_aspect_ratio_strips_stay_within_the_visual_token_budget(self):
        # Clamping the short side up to one 32 px cell used to leave the long side scaled for the
        # original area: 2 x 100000 at edge 512 became 32 x 114464 (3,577 tokens, 14x the budget).
        for height, width in ((2, 100000), (10, 10000), (100000, 2), (10000, 10), (1, 50000), (33, 9000)):
            for edge in (core.MM_MIN_IMAGE_EDGE, 512, 640, core.MM_MAX_IMAGE_EDGE):
                with self.subTest(size=(height, width), edge=edge):
                    h, w = core.smart_resize(height, width, max_pixels=edge * edge)
                    self.assertEqual((h % 32, w % 32), (0, 0))
                    self.assertGreaterEqual(min(h, w), 32)
                    self.assertLessEqual(h * w, edge * edge)
                    self.assertLessEqual((h // 32) * (w // 32), (edge // 32) ** 2)
                    self.assertLessEqual(max(h, w), max(height, width))  # never grows the long side
        self.assertEqual(core.smart_resize(2, 100000, max_pixels=512 * 512), (32, 8192))
        self.assertEqual(core.smart_resize(10000, 10, max_pixels=512 * 512), (8192, 32))

    def test_smart_resize_area_bound_holds_for_any_shape_and_keeps_ordinary_photos(self):
        rng = random.Random(7672)
        for _ in range(3000):
            height, width = rng.randint(1, 120000), rng.randint(1, 120000)
            if height * width > 50_000_000:
                continue
            edge = rng.choice((256, 320, 384, 448, 512, 640, 768, 1024))
            h, w = core.smart_resize(height, width, max_pixels=edge * edge)
            self.assertTrue(h % 32 == 0 and w % 32 == 0 and 32 <= min(h, w) and h * w <= edge * edge,
                            (height, width, edge, h, w))
        # Ordinary photos resize exactly as before the strict bound.
        for (height, width), expected in {(4000, 3000): (576, 416), (1067, 1600): (416, 608),
                                          (512, 512): (512, 512), (341, 512): (352, 512)}.items():
            self.assertEqual(core.smart_resize(height, width), expected)

    def test_prepare_mm_image_single_pass_smart_resize_and_env_edge(self):
        resize_calls = []
        closed = []

        class StubImage:
            def __init__(self, width, height, mode='RGB', exif=None):
                self.width, self.height = width, height
                self.size = (width, height)
                self.mode = mode
                self._exif = exif or {}
                self.closed = False

            def __enter__(self):
                return self

            def __exit__(self, *args):
                self.close()

            def getexif(self):
                return self._exif

            def convert(self, mode):
                return StubImage(self.width, self.height, mode=mode)

            def resize(self, size, resampling):
                resize_calls.append((self.size, size, resampling))
                return StubImage(size[0], size[1], mode=self.mode)

            def close(self):
                self.closed = True
                closed.append(self)

        opened_size = [(1600, 1067)]
        fake_pil = types.ModuleType('PIL')
        fake_image_mod = types.SimpleNamespace(
            MAX_IMAGE_PIXELS=None,
            DecompressionBombError=ValueError,
            Resampling=types.SimpleNamespace(BICUBIC='BICUBIC'),
            open=lambda buf: StubImage(*opened_size[0]),
        )
        fake_ops = types.SimpleNamespace(exif_transpose=lambda img: img)
        fake_pil.Image = fake_image_mod
        fake_pil.ImageOps = fake_ops

        with patch.dict(sys.modules, {'PIL': fake_pil, 'PIL.Image': fake_image_mod, 'PIL.ImageOps': fake_ops}):
            # Non-grid large image: MUST resize in a SINGLE pass directly to smart_resize(h, w).
            out = core.prepare_mm_image(b'fake-jpeg', 512)
            exp_h, exp_w = core.smart_resize(1067, 1600, max_pixels=512 * 512)
            self.assertEqual((out.width, out.height), (exp_w, exp_h))
            self.assertEqual(resize_calls, [((1600, 1067), (exp_w, exp_h), 'BICUBIC')])
            self.assertFalse(out.closed)
            self.assertGreaterEqual(len(closed), 2)  # opened + intermediate rgb closed

            # Already grid-snapped image: 0 resizes.
            resize_calls.clear()
            opened_size[0] = (512, 352)
            out_grid = core.prepare_mm_image(b'fake-jpeg', 512)
            self.assertEqual((out_grid.width, out_grid.height), (512, 352))
            self.assertEqual(resize_calls, [])

            # Omitting max_edge reads MM_IMAGE_MAX_EDGE from env (single pass to 384^2 budget).
            resize_calls.clear()
            opened_size[0] = (1600, 1200)
            with patch.dict(os.environ, {'MM_IMAGE_MAX_EDGE': '384'}, clear=False):
                out_384 = core.prepare_mm_image(b'fake-jpeg')
            exp_h384, exp_w384 = core.smart_resize(1200, 1600, max_pixels=384 * 384)
            self.assertEqual((out_384.width, out_384.height), (exp_w384, exp_h384))
            self.assertEqual(resize_calls, [((1600, 1200), (exp_w384, exp_h384), 'BICUBIC')])
            self.assertLessEqual(core.visual_tokens(out_384), (384 // 32) ** 2)

            with self.assertRaises(emb.InvalidRequest):
                core.prepare_mm_image(b'fake-jpeg', 128)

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

    def test_echo_fields_only_when_requested(self):
        documents = (core.MultimodalDocument('t', JPEG_MAGIC), core.MultimodalDocument(None, JPEG_MAGIC, image_only=True))
        plain = core.mm_response_ranks([1.0, 2.0], core.MultimodalRerankRequest('q', None, documents))
        self.assertEqual([set(r) for r in plain], [{'index', 'score', 'raw_score', 'mode'}] * 2)
        self.assertEqual([r['mode'] for r in plain], ['image_only', 'image_text'])
        # A status passed for a request that did not opt in is not echoed: defaults stay byte-identical.
        self.assertEqual(core.mm_response_ranks([1.0, 2.0], core.MultimodalRerankRequest('q', None, documents),
                                                core.MM_ASPECT_VERIFIED), plain)
        opted = core.MultimodalRerankRequest('q', None, documents, aspect_verify=True)
        for status in (core.MM_ASPECT_VERIFIED, core.MM_ASPECT_DISABLED, core.MM_ASPECT_NO_ENTITY,
                       core.MM_ASPECT_SKIPPED_BUDGET, core.MM_ASPECT_FAILED):
            with self.subTest(status):
                ranks = core.mm_response_ranks([1.0, 2.0], opted, status)
                self.assertEqual([(r['aspect_verified'], r['aspect_status']) for r in ranks],
                                 [(status == 'verified', status)] * 2)
                self.assertEqual([{k: r[k] for k in plain[0]} for r in ranks], plain)
        with self.assertRaises(RuntimeError):  # never guess which distribution an opted-in request got
            core.mm_response_ranks([1.0, 2.0], opted)

    def test_margins_cross_the_modal_boundary_with_their_status(self):
        import pickle
        margins = core.MultimodalMargins([1.0, -2.0], core.MM_ASPECT_FAILED)
        for value in (pickle.loads(pickle.dumps(margins)), core.from_wire(margins)):
            self.assertIsInstance(value, core.MultimodalMargins)
            self.assertEqual((value, value.aspect_status), ([1.0, -2.0], 'failed'))
        self.assertIsNone(core.MultimodalMargins([0.5]).aspect_status)


class MultimodalBackend(FakeBackend):
    async def rerank_multimodal(self, request):
        self.calls.append(('rerank_multimodal', request))
        if self.error:
            raise self.error
        return self.margins


class RouteTest(unittest.IsolatedAsyncioTestCase):
    body = {'query': 'harbour storm', 'documents': [
        {'text': 'caption', 'image_base64': b64(JPEG_MAGIC)}, {'text': 'article text'}]}

    async def call(self, path, body=None, *, method='POST', backend=None, enabled=True, token=f'Bearer {TOKEN}',
                   mm_image_max_edge=None):
        backend = backend or MultimodalBackend()
        kwargs = {'mm_reranker_model': MM_MODEL, 'mm_reranker_revision': 'rev-mm'} if enabled else {}
        if mm_image_max_edge is not None:
            kwargs['mm_image_max_edge'] = mm_image_max_edge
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
        self.last_raw = response['body']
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
        # Byte-identical to the pre-handshake response when no opt-in is sent.
        self.assertEqual(self.last_raw, b'[{"index": 0, "score": 1.5, "raw_score": 1.5, "mode": "image_text"}, '
                                        b'{"index": 1, "score": -2.0, "raw_score": -2.0, "mode": "text"}]')
        ((kind, request),) = backend.calls
        self.assertEqual(kind, 'rerank_multimodal')
        self.assertEqual(request.documents[0].image, JPEG_MAGIC)
        status, _, _, backend_384 = await self.call(core.MM_RERANK_ROUTE, self.body, mm_image_max_edge=384)
        self.assertEqual(status, 200)
        self.assertEqual(backend_384.calls[0][1].max_image_edge, 384)
        status, _, _, backend_ovr = await self.call(
            core.MM_RERANK_ROUTE, {**self.body, 'max_image_edge': 448}, mm_image_max_edge=384)
        self.assertEqual(status, 200)
        self.assertEqual(backend_ovr.calls[0][1].max_image_edge, 448)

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
    def make(self, yes_minus_no, *, prefix_cache=False):
        module, _ = load_entrypoint({'MM_RERANKER_MODEL': MM_MODEL,
                                    'MM_PREFIX_CACHE': '1' if prefix_cache else '0'})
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

    @unittest.skipIf(Image is None, 'Pillow is required')
    def test_image_query_uses_standard_forward_and_keeps_pixel_order(self):
        buffer = io.BytesIO()
        Image.new('RGB', (2, 100000)).save(buffer, 'PNG')
        query = core.prepare_mm_image(buffer.getvalue(), 384)
        first, second = FakeImage(80, 80), FakeImage(80, 80)
        inference, calls = self.make([1.0, 2.0], prefix_cache=True)
        inference.mm_reranker.model = types.SimpleNamespace(rope_deltas='stale')
        self.assertLessEqual(query.width * query.height, 384**2)

        margins = inference._mm_score(core.MultimodalScoreRequest(
            None, 'judge', ((None, first), ('caption', second)), query_image=query))
        self.assertEqual(margins, [0.75, 1.75])
        (processor_call,) = calls['processor']
        self.assertEqual(processor_call['images'], [query, first, query, second])
        for messages, _ in calls['templates']:
            content = messages[1]['content']
            self.assertEqual([entry['type'] for entry in content[2:5]], ['image', 'text', 'image'])
        (model_call,) = calls['model']
        self.assertFalse(model_call['use_cache'])
        self.assertIsNone(inference.mm_reranker.model.rope_deltas)
        self.assertTrue(first.closed and second.closed)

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


class MmLoaderTest(unittest.TestCase):
    def test_load_mm_reranker_uses_torchvision_backend_with_safe_fallback(self):
        module, _ = load_entrypoint({'MM_RERANKER_MODEL': MM_MODEL})
        card = types.SimpleNamespace(
            load=lambda path: types.SimpleNamespace(data=types.SimpleNamespace(license=module.MM_RERANKER_LICENSE)))

        def make_processor():
            tok = types.SimpleNamespace(padding_side='right', get_vocab=lambda: {'yes': 9693, 'no': 2152})
            return types.SimpleNamespace(tokenizer=tok)

        class FakeModel:
            def to(self, device):
                return self

            def eval(self):
                return self

        # 1. Primary path: passes backend='torchvision'.
        proc_calls = []

        def from_pretrained_ok(directory, **kwargs):
            proc_calls.append((directory, kwargs))
            return make_processor()

        fakes = {
            'torch': types.SimpleNamespace(bfloat16='bfloat16'),
            'huggingface_hub': types.SimpleNamespace(ModelCard=card),
            'transformers': types.SimpleNamespace(
                AutoProcessor=types.SimpleNamespace(from_pretrained=from_pretrained_ok),
                AutoModelForImageTextToText=types.SimpleNamespace(from_pretrained=lambda *a, **kw: FakeModel()),
            ),
        }
        inference = object.__new__(module.Inference)
        with patch.dict(sys.modules, fakes):
            inference._load_mm_reranker()
        self.assertEqual(proc_calls, [('/models/mm_reranker', {'local_files_only': True, 'backend': 'torchvision'})])
        self.assertEqual(inference.mm_processor.tokenizer.padding_side, 'left')

        # 2. Fallback path: if backend='torchvision' raises TypeError/ValueError/ImportError, retries default.
        for exc_type in (TypeError, ValueError, ImportError):
            with self.subTest(exc_type=exc_type.__name__):
                proc_calls.clear()

                def from_pretrained_fallback(directory, **kwargs):
                    proc_calls.append((directory, kwargs))
                    if 'backend' in kwargs:
                        raise exc_type('torchvision backend unavailable')
                    return make_processor()

                fakes['transformers'].AutoProcessor = types.SimpleNamespace(from_pretrained=from_pretrained_fallback)
                inference = object.__new__(module.Inference)
                with patch.dict(sys.modules, fakes):
                    inference._load_mm_reranker()
                self.assertEqual(proc_calls, [
                    ('/models/mm_reranker', {'local_files_only': True, 'backend': 'torchvision'}),
                    ('/models/mm_reranker', {'local_files_only': True}),
                ])


class VlmPrefixCacheTest(unittest.TestCase):
    VISION_START = 151652
    VISION_END = 151653
    IMAGE_PAD = 151655

    def test_mm_shared_text_prefix_stops_before_vision_tokens_and_mm_token_types(self):
        # Two identical-resolution photos share leading <|vision_start|> + <|image_pad|> token IDs,
        # but prefix caching MUST stop strictly before the first vision token.
        prefix = [10, 20, 30, 40]
        seq_a = prefix + [self.VISION_START, self.IMAGE_PAD, self.IMAGE_PAD, self.VISION_END, 50]
        seq_b = prefix + [self.VISION_START, self.IMAGE_PAD, self.IMAGE_PAD, self.VISION_END, 60]
        self.assertEqual(
            core.mm_shared_text_prefix_len([seq_a, seq_b], {self.VISION_START, self.IMAGE_PAD}),
            len(prefix),
        )
        # Also stops before non-zero mm_token_type_ids even if stop_token_ids were empty.
        types_a = [0, 0, 0, 0, 1, 1, 1, 1, 0]
        types_b = [0, 0, 0, 0, 1, 1, 1, 1, 0]
        self.assertEqual(
            core.mm_shared_text_prefix_len([seq_a, seq_b], (), token_type_sequences=[types_a, types_b]),
            len(prefix),
        )
        # Left-padded gather indices preserve leading pads and strip prefix_len real tokens.
        masks = [[1, 1, 1, 1, 1, 1], [0, 0, 1, 1, 1, 1]]
        pads, gather = core.left_padded_suffix_gather_indices(masks, 2)
        self.assertEqual(pads, [0, 2])
        self.assertEqual(gather, [[2, 3, 4, 5], [0, 1, 4, 5]])
        # Non-left-padded or too-short rows return None.
        self.assertIsNone(core.left_padded_suffix_gather_indices([[1, 0, 1, 1]], 2))
        self.assertIsNone(core.left_padded_suffix_gather_indices([[0, 0, 1, 1]], 2))

    def _build_vlm_fixture(self):
        fake_torch = fake_torch_module()
        module, _ = load_entrypoint({'MM_RERANKER_MODEL': MM_MODEL, 'MM_PREFIX_CACHE': '1'})
        vision_start, vision_end, image_pad = self.VISION_START, self.VISION_END, self.IMAGE_PAD

        class FakeVlmTokenizer:
            def __init__(self):
                self.padding_side = 'left'
                self.unk_token_id = 0

            def encode(self, text, add_special_tokens=False):
                return [ord(c) for c in text]

            def convert_tokens_to_ids(self, token):
                return {'<|vision_start|>': vision_start, '<|vision_end|>': vision_end,
                        '<|image_pad|>': image_pad}.get(token, 0)

        class FakeVlmProcessor:
            def __init__(self):
                self.tokenizer = FakeVlmTokenizer()

            def apply_chat_template(self, messages, tokenize=False, add_generation_prompt=True):
                parts = [messages[0]['content'][0]['text'], '|']
                for item in messages[1]['content']:
                    if item['type'] == 'image':
                        parts.append('<IMG>')
                    else:
                        parts.append(item['text'])
                if add_generation_prompt:
                    parts.append('|A:')
                return ''.join(parts)

            def __call__(self, text, images=None, padding=True, do_resize=False, return_tensors='pt'):
                img_iter = iter(images or ())
                seqs, type_seqs, pixels, grids = [], [], [], []
                for prompt in text:
                    ids, mtypes = [], []
                    chunks = prompt.split('<IMG>')
                    for idx, chunk in enumerate(chunks):
                        chunk_ids = [ord(c) for c in chunk]
                        ids.extend(chunk_ids)
                        mtypes.extend([0] * len(chunk_ids))
                        if idx < len(chunks) - 1:
                            img = next(img_iter)
                            # 2x2 merged grid (thw = [1, 4, 4] -> 4 visual tokens)
                            ids.extend([vision_start, image_pad, image_pad, image_pad, image_pad, vision_end])
                            mtypes.extend([0, 1, 1, 1, 1, 0])
                            pixels.append(float(getattr(img, 'pixel_tag', 1.0)))
                            grids.append([1, 4, 4])
                    seqs.append(ids)
                    type_seqs.append(mtypes)
                max_len = max(len(s) for s in seqs)
                padded_ids, masks, padded_types = [], [], []
                for s, t in zip(seqs, type_seqs):
                    pad = max_len - len(s)
                    padded_ids.append([0] * pad + s)
                    masks.append([0] * pad + [1] * len(s))
                    padded_types.append([0] * pad + t)
                out = {
                    'input_ids': MiniTensor(padded_ids, dtype='long', device='cpu'),
                    'attention_mask': MiniTensor(masks, dtype='long', device='cpu'),
                    'mm_token_type_ids': MiniTensor(padded_types, dtype='long', device='cpu'),
                }
                if pixels:
                    out['pixel_values'] = MiniTensor(pixels, dtype='float', device='cpu')
                    out['image_grid_thw'] = MiniTensor(grids, dtype='long', device='cpu')
                return out

        class FakeQwen3VLInner:
            def __init__(self):
                self.rope_deltas = None

            def get_rope_index(self, input_ids, image_grid_thw=None, attention_mask=None, mm_token_type_ids=None):
                id_rows = input_ids.tolist()
                mask_rows = attention_mask.tolist() if attention_mask is not None else [
                    [1] * len(r) for r in id_rows]
                bs, seq_len = len(id_rows), len(id_rows[0])
                t_pos = [[1] * seq_len for _ in range(bs)]
                h_pos = [[1] * seq_len for _ in range(bs)]
                w_pos = [[1] * seq_len for _ in range(bs)]
                for b in range(bs):
                    cur = 0
                    i = 0
                    while i < seq_len:
                        if mask_rows[b][i] == 0:
                            i += 1
                            continue
                        if id_rows[b][i] == image_pad:
                            # 2x2 spatial grid at (t=cur, h=cur+{0,1}, w=cur+{0,1}), then advance cur by 2
                            coords = [(cur, cur, cur), (cur, cur, cur + 1),
                                      (cur, cur + 1, cur), (cur, cur + 1, cur + 1)]
                            for dt, dh, dw in coords:
                                t_pos[b][i], h_pos[b][i], w_pos[b][i] = dt, dh, dw
                                i += 1
                            cur += 2
                        else:
                            t_pos[b][i] = h_pos[b][i] = w_pos[b][i] = cur
                            cur += 1
                            i += 1
                return MiniTensor([t_pos, h_pos, w_pos], dtype='long', device=input_ids.device.type), None

        class FakeQwen3VLForConditionalGeneration:
            def __init__(self):
                self.config = types.SimpleNamespace(
                    image_token_id=image_pad, vision_start_token_id=vision_start, vision_end_token_id=vision_end)
                self.model = FakeQwen3VLInner()
                self.calls = []
                self.fail_on_past = False

            def __call__(self, *, input_ids, attention_mask=None, position_ids=None, past_key_values=None,
                         pixel_values=None, image_grid_thw=None, mm_token_type_ids=None,
                         use_cache=False, logits_to_keep=1):
                id_rows = input_ids.tolist()
                bs, seq_len = len(id_rows), len(id_rows[0])
                self.calls.append({
                    'batch_size': bs, 'seq_len': seq_len,
                    'has_past': past_key_values is not None,
                    'use_cache': use_cache,
                    'pos_shape': position_ids.shape if position_ids is not None else None,
                    'has_pixels': pixel_values is not None,
                })
                if self.fail_on_past and past_key_values is not None:
                    raise RuntimeError('simulated vlm suffix cache error')
                mask_rows = ([[1] * seq_len for _ in range(bs)] if attention_mask is None
                             else attention_mask.tolist())
                suffix_masks = [row[-seq_len:] for row in mask_rows]
                if position_ids is None:
                    self.model.rope_deltas = 'stale'
                    if image_grid_thw is not None:
                        vis_pos, _ = self.model.get_rope_index(
                            input_ids, image_grid_thw=image_grid_thw, attention_mask=attention_mask,
                            mm_token_type_ids=mm_token_type_ids)
                        vis_pos_list = vis_pos.tolist()
                    else:
                        txt = []
                        for row in suffix_masks:
                            p, acc = [], 0
                            for m in row:
                                p.append(acc if m else 1)
                                acc += m
                            txt.append(p)
                        vis_pos_list = [txt, txt, txt]
                else:
                    if position_ids.ndim == 3 and position_ids.shape[0] == 4:
                        vis_pos_list = position_ids[1:].tolist()
                    elif position_ids.ndim == 2:
                        p2 = position_ids.tolist()
                        vis_pos_list = [p2, p2, p2]
                    else:
                        raise ValueError('unexpected position_ids shape')

                # Embed each image's pixel_tag into its 4 image_pad tokens.
                pix_iter = iter(pixel_values.tolist() if pixel_values is not None else [])
                k_data = []
                for b in range(bs):
                    row_kv = []
                    cur_pix = None
                    img_tok_left = 0
                    for s in range(seq_len):
                        m = suffix_masks[b][s]
                        tok = id_rows[b][s]
                        if not m:
                            row_kv.append([0.0, 0.0, 0.0, 0.0])
                            continue
                        if tok == image_pad:
                            if img_tok_left == 0:
                                cur_pix = next(pix_iter)
                                img_tok_left = 4
                            val = cur_pix * 100.0
                            img_tok_left -= 1
                        else:
                            val = float(tok)
                        t, h, w = vis_pos_list[0][b][s], vis_pos_list[1][b][s], vis_pos_list[2][b][s]
                        row_kv.append([val, float(t), float(h), float(w)])
                    k_data.append([row_kv])
                k_tensor = MiniTensor(k_data, dtype='float', device='cuda')
                if past_key_values is None:
                    cache = FakeDynamicCache([FakeDynamicLayer(k_tensor, k_tensor)]) if use_cache else None
                    full_kv = k_data
                else:
                    cache = past_key_values
                    merged_k, _ = cache.layers[0].update(k_tensor, k_tensor)
                    full_kv = merged_k.tolist()

                rows = []
                for b in range(bs):
                    yes_v, no_v = 0.0, 0.0
                    for val, t, h, w in full_kv[b][0]:
                        if val != 0.0:
                            yes_v += val * (0.01 + 0.001 * t + 0.0007 * h + 0.0003 * w)
                            no_v += val * 0.004
                    vocab = [0.0] * (core.MM_YES_TOKEN_ID + 1)
                    vocab[core.MM_YES_TOKEN_ID] = yes_v
                    vocab[core.MM_NO_TOKEN_ID] = no_v
                    rows.append([vocab])
                return types.SimpleNamespace(logits=MiniTensor(rows, dtype='float', device='cuda'),
                                             past_key_values=cache)

        inference = object.__new__(module.Inference)
        inference.mm_processor = FakeVlmProcessor()
        inference.mm_reranker = FakeQwen3VLForConditionalGeneration()
        return module, fake_torch, inference

    def test_vlm_prefix_cache_exact_equivalence_with_3d_mrope_and_static_reuse(self):
        module, fake_torch, inference = self._build_vlm_fixture()

        def tagged_image(tag):
            img = FakeImage(512, 352)
            img.pixel_tag = tag
            return img

        with patch.dict(sys.modules, {'torch': fake_torch}):
            # Two identical-resolution photos with DIFFERENT pixels + one text-only doc (different lengths).
            docs1 = (('short cap', tagged_image(3.5)), ('a much longer caption text', tagged_image(7.25)),
                     ('text only doc', None))
            req1 = core.MultimodalScoreRequest('harbour storm', 'judge photos', docs1)

            # Compute exact uncached reference margins via _mm_score_standard.
            raw_prompts = [inference.mm_processor.apply_chat_template(
                core.mm_messages(req1.instruction, req1.query, t, img is not None),
                tokenize=False, add_generation_prompt=True) for t, img in req1.documents]
            raw_imgs = [img for _, img in req1.documents if img is not None]
            raw_feats = dict(inference.mm_processor(text=raw_prompts, images=raw_imgs, padding=True,
                                                    do_resize=False, return_tensors='pt'))
            ref1 = inference._mm_score_standard(raw_feats, len(docs1))
            inference.mm_reranker.calls.clear()

            # Score via _mm_score (with shared text-prefix KV cache + 3D M-RoPE + static cache).
            got1 = inference._mm_score(req1)
            for a, b in zip(got1, ref1):
                self.assertAlmostEqual(a, b, places=8)
            # Identical-resolution photos with different pixels MUST get distinct scores!
            self.assertNotAlmostEqual(got1[0], got1[1], places=3)
            # Verify calls: static prefix (batch=1, has_past=False) + query delta (batch=1, has_past=True)
            # + suffix batch (batch=3, has_past=True, 4-channel position_ids (4, 3, S), has_pixels=True).
            self.assertEqual(len(inference.mm_reranker.calls), 3)
            self.assertFalse(inference.mm_reranker.calls[0]['has_past'])
            self.assertTrue(inference.mm_reranker.calls[1]['has_past'])
            suffix_call = inference.mm_reranker.calls[2]
            self.assertTrue(suffix_call['has_past'])
            self.assertTrue(suffix_call['use_cache'])
            self.assertTrue(suffix_call['has_pixels'])
            self.assertEqual(suffix_call['pos_shape'][:2], (4, 3))
            self.assertTrue(all(img.closed for _, img in docs1 if img is not None))

            # Second query with SAME instruction: static system+instruction KV cache is REUSED!
            docs2 = (('boat photo', tagged_image(2.0)), ('harbour text only', None))
            req2 = core.MultimodalScoreRequest('sunny dock', 'judge photos', docs2)
            raw_prompts2 = [inference.mm_processor.apply_chat_template(
                core.mm_messages(req2.instruction, req2.query, t, img is not None),
                tokenize=False, add_generation_prompt=True) for t, img in req2.documents]
            raw_feats2 = dict(inference.mm_processor(text=raw_prompts2, images=[docs2[0][1]], padding=True,
                                                     do_resize=False, return_tensors='pt'))
            ref2 = inference._mm_score_standard(raw_feats2, len(docs2))
            inference.mm_reranker.calls.clear()

            got2 = inference._mm_score(req2)
            for a, b in zip(got2, ref2):
                self.assertAlmostEqual(a, b, places=8)
            # Static prefix hit: ONLY query delta + suffix batch (both have has_past=True).
            self.assertEqual(len(inference.mm_reranker.calls), 2)
            self.assertTrue(all(call['has_past'] for call in inference.mm_reranker.calls))

    def test_vlm_prefix_cache_falls_back_safely_on_error_or_missing_rope_index(self):
        module, fake_torch, inference = self._build_vlm_fixture()

        def tagged_image(tag):
            img = FakeImage(512, 352)
            img.pixel_tag = tag
            return img

        with patch.dict(sys.modules, {'torch': fake_torch}):
            docs = (('cap a', tagged_image(1.5)), ('cap b', tagged_image(4.5)))
            req = core.MultimodalScoreRequest('storm', 'judge', docs)
            raw_prompts = [inference.mm_processor.apply_chat_template(
                core.mm_messages(req.instruction, req.query, t, img is not None),
                tokenize=False, add_generation_prompt=True) for t, img in req.documents]
            raw_feats = dict(inference.mm_processor(text=raw_prompts, images=[d[1] for d in docs],
                                                    padding=True, do_resize=False, return_tensors='pt'))
            ref = inference._mm_score_standard(raw_feats, len(docs))

            # 1. Runtime error during cached suffix forward falls back to standard use_cache=False.
            inference.mm_reranker.calls.clear()
            inference.mm_reranker.fail_on_past = True
            got_err = inference._mm_score(core.MultimodalScoreRequest(
                'storm', 'judge', (('cap a', tagged_image(1.5)), ('cap b', tagged_image(4.5)))))
            for a, b in zip(got_err, ref):
                self.assertAlmostEqual(a, b, places=8)
            self.assertFalse(inference.mm_reranker.calls[-1]['use_cache'])
            self.assertFalse(inference.mm_reranker.calls[-1]['has_past'])

            # 2. Missing get_rope_index on image batch also falls back cleanly to standard forward.
            inference.mm_reranker.fail_on_past = False
            inference.mm_reranker.model = types.SimpleNamespace(rope_deltas='stale')
            inference.mm_reranker.calls.clear()
            # Re-add get_rope_index only for standard fallback? No, standard forward in real Qwen3VL works
            # without our helper calling get_rope_index; verify our helper returned None and cleared rope_deltas.
            docs_txt = (('cap a', None), ('cap b', None))
            # For an image batch with missing get_rope_index, _compute_mm_position_ids returns None.
            full_mask = fake_torch.ones((1, 5))
            suffix_feats = {
                'input_ids': MiniTensor([[1, 2, 3]], dtype='long', device='cuda'),
                'attention_mask': MiniTensor([[1, 1, 1]], dtype='long', device='cuda'),
                'image_grid_thw': MiniTensor([[1, 4, 4]], dtype='long', device='cuda'),
            }
            self.assertIsNone(module._compute_mm_position_ids(inference.mm_reranker, suffix_feats, 2, full_mask))
            # Text-only batch still computes 4-channel position_ids without get_rope_index.
            suffix_txt = {
                'input_ids': MiniTensor([[1, 2, 3]], dtype='long', device='cuda'),
                'attention_mask': MiniTensor([[1, 1, 1]], dtype='long', device='cuda'),
            }
            pos_txt = module._compute_mm_position_ids(inference.mm_reranker, suffix_txt, 2, full_mask)
            self.assertEqual(pos_txt.shape, (4, 1, 3))
            self.assertEqual(pos_txt[0].tolist(), [[2, 3, 4]])
            self.assertEqual(pos_txt[1].tolist(), [[2, 3, 4]])
            self.assertIsNotNone(docs_txt)


ASPECTS = [{'text': 'Lena Varga', 'role': 'entity'}, {'text': 'portrait', 'role': 'descriptor'}]


class AspectParseTest(unittest.TestCase):
    def parse(self, allowed=False, **overrides):
        body = {'query': 'Lena Varga portrait',
                'documents': [{'text': 'caption', 'image_base64': b64(JPEG_MAGIC)}]}
        body.update(overrides)
        return core.parse_multimodal_rerank_request(body, weak_caption_image_only=allowed)

    def test_accepts_aspects_in_query_order(self):
        self.assertEqual(self.parse().aspects, ())
        request = self.parse(aspects=ASPECTS)
        self.assertEqual(request.aspects, (('Lena Varga', 'entity'), ('portrait', 'descriptor')))
        self.assertEqual(core.mm_entity_query(request.aspects), 'Lena Varga')
        two = self.parse(aspects=[{'role': 'entity', 'text': 'Lena Varga'}, {'text': 'Lisbon', 'role': 'entity'},
                                  {'text': 'handshake', 'role': 'descriptor'}])
        self.assertEqual(core.mm_entity_query(two.aspects), 'Lena Varga Lisbon')
        descriptor_only = self.parse(aspects=[{'text': 'portrait', 'role': 'descriptor'}])
        self.assertIsNone(core.mm_entity_query(descriptor_only.aspects))

    def test_rejects_malformed_aspects(self):
        entity = {'text': 'Lena Varga', 'role': 'entity'}
        cases = {
            'null': None,
            'not a list': {'text': 'Lena', 'role': 'entity'},
            'empty list': [],
            'too many': [entity] + [{'text': f'd{i}', 'role': 'descriptor'} for i in range(core.MM_MAX_ASPECTS)],
            'three entities': [entity] * 3,
            'not an object': ['Lena Varga'],
            'missing role': [{'text': 'Lena Varga'}],
            'missing text': [{'role': 'entity'}],
            'unknown role': [{'text': 'Lena Varga', 'role': 'person'}],
            'unhashable role': [{'text': 'Lena Varga', 'role': ['entity']}],
            'blank text': [{'text': '  ', 'role': 'entity'}],
            'text not a string': [{'text': 7, 'role': 'entity'}],
            'long text': [{'text': 'x' * (core.MM_MAX_ASPECT_TEXT_BYTES + 1), 'role': 'entity'}],
        }
        for name, aspects in cases.items():
            with self.subTest(name), self.assertRaises(core.InvalidRequest) as caught:
                self.parse(aspects=aspects)
            self.assertEqual(caught.exception.param, 'aspects')

    def test_weak_caption_is_image_only_only_when_requested_allowed_and_an_image_remains(self):
        documents = [{'text': 'A view.', 'image_base64': b64(JPEG_MAGIC), 'weak_caption': True},
                     {'text': 'caption only', 'weak_caption': True},
                     {'text': 'Lena Varga in her studio', 'image_base64': b64(JPEG_MAGIC), 'weak_caption': False},
                     {'text': 'unflagged', 'image_base64': b64(JPEG_MAGIC)},
                     {'image_base64': b64(JPEG_MAGIC), 'weak_caption': True}]
        sent = ['A view.', 'caption only', 'Lena Varga in her studio', 'unflagged', None]

        def modes(request):
            return [r['mode'] for r in sorted(core.mm_response_ranks([5.0, 4.0, 3.0, 2.0, 1.0], request),
                                              key=lambda r: r['index'])]

        # The server env is only the ceiling: without the per-request opt-in nothing changes, even when allowed.
        for allowed, requested in ((False, False), (True, False), (False, True)):
            with self.subTest(allowed=allowed, requested=requested):
                request = self.parse(allowed, documents=documents, weak_caption_image_only=requested)
                self.assertEqual([d.text for d in request.documents], sent)
                self.assertEqual([d.image_only for d in request.documents], [False] * 5)
                self.assertEqual(request.weak_caption_image_only, requested)
                self.assertEqual(modes(request), ['image_text', 'text', 'image_text', 'image_text', 'image'])
        on = self.parse(True, documents=documents, weak_caption_image_only=True)
        self.assertEqual([d.text for d in on.documents],
                         [None, 'caption only', 'Lena Varga in her studio', 'unflagged', None])
        self.assertEqual([d.image_only for d in on.documents], [True, False, False, False, False])
        # Echoed per document: only a caption the server actually dropped reads `image_only`.
        self.assertEqual(modes(on), ['image_only', 'text', 'image_text', 'image_text', 'image'])
        for bad in (1, 'true', None):
            with self.subTest(bad), self.assertRaises(core.InvalidRequest):
                self.parse(documents=[{'text': 't', 'image_base64': b64(JPEG_MAGIC), 'weak_caption': bad}])
        with patch.dict(os.environ, {'MM_WEAK_CAPTION_IMAGE_ONLY': 'on'}):
            env_default = core.parse_multimodal_rerank_request({'query': 'q', 'documents': documents[:1]})
            env_requested = core.parse_multimodal_rerank_request(
                {'query': 'q', 'documents': documents[:1], 'weak_caption_image_only': True})
        self.assertEqual(env_default.documents[0].text, 'A view.')
        self.assertIsNone(env_requested.documents[0].text)


class AspectConfigTest(unittest.TestCase):
    def test_defaults_are_off_with_the_documented_knobs(self):
        config = core.mm_aspect_config_from_env({})
        self.assertEqual(config, core.MultimodalAspectConfig())
        self.assertEqual((config.verify, config.top_k, config.image_edge, config.lam, config.theta),
                         (False, 8, 640, 1.0, 0.0))
        self.assertEqual(config.instruction, core.MM_ASPECT_INSTRUCTION)
        self.assertFalse(core.mm_weak_caption_image_only_from_env({}))
        self.assertTrue(core.mm_weak_caption_image_only_from_env({'MM_WEAK_CAPTION_IMAGE_ONLY': ' ON '}))

    def test_overrides(self):
        config = core.mm_aspect_config_from_env({
            'MM_ASPECT_VERIFY': 'on', 'MM_ASPECT_TOP_K': '12', 'MM_ASPECT_INSTRUCTION': 'is it them',
            'MM_ASPECT_IMAGE_EDGE': '768', 'MM_ASPECT_LAMBDA': '0.5', 'MM_ASPECT_THETA': '-1.5'})
        self.assertEqual(config, core.MultimodalAspectConfig(True, 12, 'is it them', 768, 0.5, -1.5))

    def test_invalid_values_fail_fast(self):
        for name, value in [('MM_ASPECT_VERIFY', 'yes'), ('MM_ASPECT_VERIFY', ''), ('MM_ASPECT_TOP_K', '0'),
                            ('MM_ASPECT_TOP_K', '33'), ('MM_ASPECT_TOP_K', '8.0'), ('MM_ASPECT_IMAGE_EDGE', '128'),
                            ('MM_ASPECT_IMAGE_EDGE', '2048'), ('MM_ASPECT_LAMBDA', '-1'), ('MM_ASPECT_LAMBDA', 'nan'),
                            ('MM_ASPECT_THETA', 'inf'), ('MM_ASPECT_THETA', 'x'), ('MM_ASPECT_INSTRUCTION', ' '),
                            ('MM_ASPECT_INSTRUCTION', 'i' * (core.MM_MAX_INSTRUCTION_BYTES + 1))]:
            with self.subTest(name=name, value=value), self.assertRaises(ValueError):
                core.mm_aspect_config_from_env({name: value})
        with self.assertRaises(ValueError):
            core.mm_weak_caption_image_only_from_env({'MM_WEAK_CAPTION_IMAGE_ONLY': '1'})
        with patch.dict(os.environ, {'MM_WEAK_CAPTION_IMAGE_ONLY': 'maybe'}), self.assertRaises(ValueError):
            core.create_app(TOKEN, MultimodalBackend(), reranker_model=RERANKER, reranker_revision='rev')

    def test_a_bad_aspect_env_fails_the_import_not_each_request(self):
        def import_core(**env):
            return subprocess.run([sys.executable, '-c', 'import inference_h100_core as c; print(c.MM_ASPECT_CONFIG)'],
                                  cwd=HERE, env={**os.environ, **env}, capture_output=True, text=True, timeout=60)
        ok = import_core(MM_ASPECT_VERIFY='on', MM_ASPECT_TOP_K='4')
        self.assertEqual(ok.returncode, 0, ok.stderr)
        self.assertIn('verify=True, top_k=4', ok.stdout)
        bad = import_core(MM_ASPECT_VERIFY='yes')
        self.assertNotEqual(bad.returncode, 0)
        self.assertIn('MM_ASPECT_VERIFY must be on or off', bad.stderr)


class AspectMathTest(unittest.TestCase):
    def test_softplus_is_stable(self):
        self.assertAlmostEqual(core.softplus(0.0), math.log(2.0))
        self.assertAlmostEqual(core.softplus(3.0), math.log1p(math.exp(3.0)))
        self.assertEqual(core.softplus(1000.0), 1000.0)
        self.assertEqual(core.softplus(-1000.0), 0.0)

    def test_top_indices_best_first_with_stable_ties(self):
        self.assertEqual(core.mm_aspect_top_indices([1.0, 3.0, 3.0, -2.0, 5.0], 3), [4, 1, 2])
        self.assertEqual(core.mm_aspect_top_indices([1.0, 2.0], 8), [1, 0])

    def test_soft_min_penalty_and_max_penalty_outside_the_verified_set(self):
        margins = [4.0, 3.0, 2.0, -1.0, -3.0]
        verified = [0, 1, 2]
        entity = [6.0, -4.0, 0.0]
        lam, theta = 2.0, 0.5
        penalty = [lam * math.log1p(math.exp(theta - e)) for e in entity]
        out = core.mm_aspect_margins(margins, verified, entity, lam, theta)
        expected = [4.0 - penalty[0], 3.0 - penalty[1], 2.0 - penalty[2], -1.0 - penalty[1], -3.0 - penalty[1]]
        for got, want in zip(out, expected):
            self.assertAlmostEqual(got, want)
        # A clear entity match keeps (almost) its margin; a descriptor-only match sinks below it.
        self.assertLess(penalty[0], 0.01)
        self.assertEqual(sorted(range(5), key=out.__getitem__, reverse=True)[:3], [0, 2, 1])
        self.assertEqual(core.mm_aspect_margins(margins, verified, entity, 0.0, theta), margins)
        for bad in (([], []), ([0, 1], [1.0]), ([0, 0], [1.0, 1.0])):
            with self.subTest(bad), self.assertRaises(RuntimeError):
                core.mm_aspect_margins(margins, *bad, lam, theta)

    def test_order_safety_property(self):
        rng = random.Random(7672)
        for _ in range(500):
            n = rng.randint(1, core.MM_MAX_DOCUMENTS)
            # Coarse values force ties between verified and unverified documents.
            margins = [rng.choice([rng.uniform(-8, 8), float(rng.randint(-2, 2))]) for _ in range(n)]
            top_k = rng.randint(1, n)
            verified = core.mm_aspect_top_indices(margins, top_k)
            entity = [rng.uniform(-12, 12) for _ in verified]
            out = core.mm_aspect_margins(margins, verified, entity, rng.uniform(0, 4), rng.uniform(-3, 3))
            ranking = [r['index'] for r in core.mm_response_ranks(out, core.MultimodalRerankRequest(
                'q', None, tuple(core.MultimodalDocument('t', None) for _ in range(n))))]
            self.assertEqual(sorted(ranking[:top_k]), sorted(verified))  # nobody below the top-K overtakes it
            outside = [i for i in range(n) if i not in verified]
            # Unverified documents share one penalty, so their pass-1 order is kept.
            self.assertEqual([i for i in ranking if i in outside],
                             sorted(outside, key=lambda i: (-margins[i], i)))


class FakeClock:
    """Deterministic monotonic clock: `execute` advances it by the simulated GPU time of a slice."""

    def __init__(self):
        self.now = 1000.0

    def __call__(self):
        return self.now


class AspectFrontendTest(unittest.IsolatedAsyncioTestCase):
    """Pass 2 runs through the real frontend and scheduler; `execute` counts the GPU slices."""

    ENTITY = (('Lena Varga', 'entity'), ('portrait', 'descriptor'))

    async def run_frontend(self, n, aspects, config, *, pass2_error=None, pass2_none=False, max_image_edge=512,
                           aspect_verify=True, budget_ms=None, pass1_s=0.0, prepare_error_edge=None):
        slices, decoded, opened = [], [], []
        clock = FakeClock()

        async def execute(piece):
            (score,) = piece.payloads
            slices.append(score)
            if len(slices) == 1:  # pass 1: doc i scores i, so the top-K is the last K documents
                clock.now += pass1_s
                return [[float(int(text[3:])) for text, _ in score.documents]]
            if pass2_error is not None:
                raise pass2_error
            if pass2_none:
                return [None]
            # pass 2: odd documents show the entity, even ones only match the descriptor
            return [[4.0 if int(text[3:]) % 2 else -4.0 for text, _ in score.documents]]

        def prepare_mm(data, edge):
            decoded.append(edge)
            if edge == prepare_error_edge and decoded.count(edge) == 2:
                raise core.InvalidRequest('documents')
            image = FakeImage()
            opened.append(image)
            return image

        frontend = core.InferenceFrontend(execute, prepare_mm=prepare_mm, mm_aspect=config, clock=clock)
        try:
            request = core.MultimodalRerankRequest('Lena Varga portrait', None, tuple(
                core.MultimodalDocument(f'doc{i}', JPEG_MAGIC) for i in range(n)), max_image_edge=max_image_edge,
                aspects=aspects, aspect_verify=aspect_verify, budget_ms=budget_ms)
            margins = await frontend.rerank_multimodal(request)
        finally:
            frontend.close()
        self.opened = opened
        return margins, slices, decoded

    async def test_not_requested_is_identical_with_zero_pass2_calls_whatever_the_env(self):
        baseline, slices, decoded = await self.run_frontend(20, (), core.MultimodalAspectConfig(), aspect_verify=False)
        self.assertEqual((len(slices), decoded), (1, [512] * 20))
        self.assertIs(type(baseline), list)  # the default path returns the bare margins, as before
        # Env on (the ceiling) but no per-request opt-in: the score distribution never changes.
        for config in (core.MultimodalAspectConfig(), core.MultimodalAspectConfig(verify=True)):
            with self.subTest(config=config):
                margins, slices, decoded = await self.run_frontend(20, self.ENTITY, config, aspect_verify=False)
                self.assertEqual(margins, baseline)
                self.assertIs(type(margins), list)
                self.assertEqual((len(slices), decoded), (1, [512] * 20))
        with patch.object(core, 'MM_ASPECT_CONFIG', core.MultimodalAspectConfig(verify=True)):
            margins, slices, _ = await self.run_frontend(20, self.ENTITY, None, aspect_verify=False)
        self.assertEqual((margins, len(slices)), (baseline, 1))

    async def test_requested_but_refused_echoes_why_with_pass1_margins(self):
        baseline, _, _ = await self.run_frontend(20, (), core.MultimodalAspectConfig(), aspect_verify=False)
        cases = ((core.MultimodalAspectConfig(), self.ENTITY, 'disabled'),
                 (core.MultimodalAspectConfig(verify=True), (), 'no_entity'),
                 (core.MultimodalAspectConfig(verify=True), (('portrait', 'descriptor'),), 'no_entity'))
        for config, aspects, status in cases:
            with self.subTest(status=status, aspects=aspects):
                margins, slices, decoded = await self.run_frontend(20, aspects, config)
                self.assertEqual((margins, margins.aspect_status), (baseline, status))
                self.assertEqual((len(slices), decoded), (1, [512] * 20))
        # Without mm_aspect, the frontend uses MM_ASPECT_CONFIG, read from the environment at import.
        with patch.object(core, 'MM_ASPECT_CONFIG', core.mm_aspect_config_from_env({})):
            margins, slices, _ = await self.run_frontend(20, self.ENTITY, None)
        self.assertEqual((margins, margins.aspect_status, len(slices)), (baseline, 'disabled', 1))
        with patch.object(core, 'MM_ASPECT_CONFIG', core.MultimodalAspectConfig(verify=True)):
            margins, slices, _ = await self.run_frontend(20, self.ENTITY, None)
        self.assertEqual((margins.aspect_status, len(slices)), ('verified', 2))

    async def test_on_verifies_min_k_n_top_documents_at_the_aspect_edge(self):
        config = core.MultimodalAspectConfig(verify=True)
        for n, expected in ((20, 8), (5, 5)):
            with self.subTest(n=n):
                margins, slices, decoded = await self.run_frontend(n, self.ENTITY, config)
                self.assertEqual(margins.aspect_status, 'verified')
                self.assertEqual(len(slices), 2)
                first, second = slices
                self.assertEqual((first.query, first.instruction), ('Lena Varga portrait', core.MM_INSTRUCTION))
                self.assertEqual((second.query, second.instruction), ('Lena Varga', core.MM_ASPECT_INSTRUCTION))
                top = list(range(n - 1, n - 1 - expected, -1))
                self.assertEqual([text for text, _ in second.documents], [f'doc{i}' for i in top])
                self.assertEqual(decoded, [512] * n + [640] * expected)
                penalty = {i: core.softplus(-(4.0 if i % 2 else -4.0)) for i in top}
                worst = max(penalty.values())
                for i, margin in enumerate(margins):
                    self.assertAlmostEqual(margin, i - penalty.get(i, worst))
        # The aspect edge never zooms out below the request's own edge.
        _, _, decoded = await self.run_frontend(4, self.ENTITY, config, max_image_edge=768)
        self.assertEqual(decoded, [768] * 8)

    async def test_descriptor_only_photos_sink_below_entity_photos(self):
        # Entity margins +4 / -4 differ in penalty by lam * ~8; with lam = 3 that outweighs the pass-1
        # spread (7), so every entity photo outranks every descriptor-only one. With lam = 1 the gap
        # is ~4 logits: a soft demotion, by design.
        strict, _, _ = await self.run_frontend(8, self.ENTITY, core.MultimodalAspectConfig(verify=True, lam=3.0))
        self.assertEqual(sorted(range(8), key=strict.__getitem__, reverse=True), [7, 5, 3, 1, 6, 4, 2, 0])
        soft, _, _ = await self.run_frontend(8, self.ENTITY, core.MultimodalAspectConfig(verify=True))
        self.assertEqual(sorted(range(8), key=soft.__getitem__, reverse=True), [7, 5, 3, 6, 1, 4, 2, 0])

    async def test_any_pass2_failure_keeps_pass1_margins_with_a_flag(self):
        config = core.MultimodalAspectConfig(verify=True)
        baseline, _, _ = await self.run_frontend(10, (), config, aspect_verify=False)
        cases = {'overloaded': dict(pass2_error=core.Overloaded(1)),
                 'gpu error': dict(pass2_error=RuntimeError('gpu')),
                 'cuda oom': dict(pass2_error=MemoryError()),
                 'input too long': dict(pass2_none=True),
                 'decode at the aspect edge': dict(prepare_error_edge=640)}
        for name, kwargs in cases.items():
            with self.subTest(name):
                margins, slices, _ = await self.run_frontend(10, self.ENTITY, config, **kwargs)
                self.assertEqual((margins, margins.aspect_status), (baseline, 'failed'))
                self.assertEqual(len(slices), 1 if name == 'decode at the aspect edge' else 2)
        # A decode failure in pass 2 still closes every pass-2 image it had opened.
        await self.run_frontend(10, self.ENTITY, config, prepare_error_edge=640)
        self.assertTrue(all(image.closed for image in self.opened[10:]))
        # Pass-1 failures are not swallowed: there are no margins to fall back to.
        with self.assertRaises(RuntimeError):
            await self._pass1_failure(config)

    async def _pass1_failure(self, config):
        async def execute(piece):
            raise RuntimeError('gpu')

        frontend = core.InferenceFrontend(execute, prepare_mm=lambda data, edge: FakeImage(), mm_aspect=config)
        try:
            await frontend.rerank_multimodal(core.MultimodalRerankRequest(
                'q', None, (core.MultimodalDocument('doc0', JPEG_MAGIC),), aspects=self.ENTITY, aspect_verify=True))
        finally:
            frontend.close()

    async def test_pass2_is_skipped_when_the_remaining_budget_is_short(self):
        config = core.MultimodalAspectConfig(verify=True)
        baseline, _, _ = await self.run_frontend(10, (), config, aspect_verify=False)
        # Pass 1 takes 125 ms (exact in binary); pass 2 is estimated to take as long, so it needs
        # >= 125 ms of the budget left, i.e. budget_ms >= 250.
        for budget_ms, status, count in ((50, 'skipped_budget', 1), (125, 'skipped_budget', 1),
                                         (249, 'skipped_budget', 1), (250, 'verified', 2),
                                         (5000, 'verified', 2), (None, 'verified', 2)):
            with self.subTest(budget_ms=budget_ms):
                margins, slices, _ = await self.run_frontend(10, self.ENTITY, config, budget_ms=budget_ms,
                                                             pass1_s=0.125)
                self.assertEqual((margins.aspect_status, len(slices)), (status, count))
                if status == 'skipped_budget':
                    self.assertEqual(margins, baseline)
        # The budget never affects a request that did not opt in.
        margins, slices, _ = await self.run_frontend(10, self.ENTITY, config, budget_ms=1, pass1_s=0.125,
                                                     aspect_verify=False)
        self.assertEqual((margins, len(slices)), (baseline, 1))

    async def test_cancellation_during_pass2_still_propagates(self):
        started, slices = asyncio.Event(), []

        async def execute(piece):
            slices.append(piece)
            if len(slices) == 1:
                return [[0.0]]
            started.set()
            await asyncio.Event().wait()  # pass 2 never finishes on its own

        frontend = core.InferenceFrontend(execute, prepare_mm=lambda data, edge: FakeImage(),
                                          mm_aspect=core.MultimodalAspectConfig(verify=True))
        try:
            task = asyncio.create_task(frontend.rerank_multimodal(core.MultimodalRerankRequest(
                'q', None, (core.MultimodalDocument('doc0', JPEG_MAGIC),), aspects=self.ENTITY, aspect_verify=True)))
            await asyncio.wait_for(started.wait(), 5)
            task.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await task
        finally:
            frontend.close()


class AspectRouteTest(RouteTest):
    async def test_aspects_and_weak_captions_reach_the_backend(self):
        body = {'query': 'Lena Varga portrait', 'aspects': ASPECTS, 'raw_score': True, 'documents': [
            {'text': 'A view.', 'image_base64': b64(JPEG_MAGIC), 'weak_caption': True}, {'text': 'article text'}]}
        # The env alone (old or new plugin without the opt-in) never changes what is scored.
        for env in ('off', 'on'):
            with self.subTest(env=env), patch.dict(os.environ, {'MM_WEAK_CAPTION_IMAGE_ONLY': env}):
                status, _, ranks, backend = await self.call(core.MM_RERANK_ROUTE, body)
                self.assertEqual(status, 200)
                ((_, request),) = backend.calls
                self.assertEqual(request.aspects, (('Lena Varga', 'entity'), ('portrait', 'descriptor')))
                self.assertFalse(request.aspect_verify)
                self.assertEqual(request.documents[0].text, 'A view.')
                self.assertEqual([r['mode'] for r in ranks], ['image_text', 'text'])
                self.assertNotIn('aspect_verified', ranks[0])
        opted = {**body, 'weak_caption_image_only': True}
        with patch.dict(os.environ, {'MM_WEAK_CAPTION_IMAGE_ONLY': 'off'}):
            status, _, ranks, backend = await self.call(core.MM_RERANK_ROUTE, opted)
        self.assertEqual((status, backend.calls[0][1].documents[0].text), (200, 'A view.'))
        self.assertEqual([r['mode'] for r in ranks], ['image_text', 'text'])  # refused: echoed as image_text
        with patch.dict(os.environ, {'MM_WEAK_CAPTION_IMAGE_ONLY': 'on'}):
            status, _, ranks, backend = await self.call(core.MM_RERANK_ROUTE, opted)
        self.assertEqual(status, 200)
        self.assertIsNone(backend.calls[0][1].documents[0].text)
        self.assertEqual([r['mode'] for r in ranks], ['image_only', 'text'])
        status, _, error, _ = await self.call(core.MM_RERANK_ROUTE, {**body, 'aspects': [{'text': 'x'}]})
        self.assertEqual((status, error['error']['param']), (400, 'aspects'))

    async def test_unknown_keys_are_tolerated_and_malformed_opt_ins_rejected(self):
        status, _, ranks, _ = await self.call(core.MM_RERANK_ROUTE, {**self.body, 'future_knob': {'x': 1}})
        self.assertEqual(status, 200)
        baseline_raw = self.last_raw
        await self.call(core.MM_RERANK_ROUTE, self.body)
        self.assertEqual(baseline_raw, self.last_raw)
        for name, value in (('aspect_verify', 'yes'), ('weak_caption_image_only', 1), ('budget_ms', -5)):
            with self.subTest(name):
                status, _, error, backend = await self.call(core.MM_RERANK_ROUTE, {**self.body, name: value})
                self.assertEqual((status, error['error']['code'], error['error']['param']),
                                 (400, 'invalid_request', name))
                self.assertEqual(backend.calls, [])

    async def test_aspect_outcome_is_echoed_on_every_rank(self):
        body = {**self.body, 'aspects': ASPECTS, 'aspect_verify': True}
        for status_value in ('verified', 'failed'):
            with self.subTest(status_value):
                backend = MultimodalBackend(margins=core.MultimodalMargins([1.5, -2.0], status_value))
                status, _, ranks, _ = await self.call(core.MM_RERANK_ROUTE, body, backend=backend)
                self.assertEqual(status, 200)
                self.assertEqual([(r['aspect_verified'], r['aspect_status']) for r in ranks],
                                 [(status_value == 'verified', status_value)] * 2)
        # A backend that does not report the outcome cannot be labelled: fail rather than guess.
        status, _, error, _ = await self.call(core.MM_RERANK_ROUTE, body)
        self.assertEqual((status, error['error']['code']), (503, 'reranking_failed'))

    async def test_all_opt_ins_compose_through_the_real_frontend(self):
        # Every score-changing opt-in at once (aspect_verify + weak_caption_image_only + budget_ms +
        # raw_score + max_image_edge), through create_app and the real frontend and scheduler.
        slices, decoded = [], []

        async def execute(piece):
            (score,) = piece.payloads
            slices.append(score)
            if len(slices) == 1:
                return [[2.0, 1.0, 0.5]]
            return [[4.0 if text is None else -4.0 for text, _ in score.documents]]

        def prepare_mm(data, edge):
            decoded.append(edge)
            return FakeImage()

        frontend = core.InferenceFrontend(execute, prepare_mm=prepare_mm,
                                          mm_aspect=core.MultimodalAspectConfig(verify=True, top_k=2))
        body = {'query': 'Lena Varga portrait', 'aspects': ASPECTS, 'raw_score': True, 'max_image_edge': 384,
                'aspect_verify': True, 'weak_caption_image_only': True, 'budget_ms': 60000, 'future_knob': 1,
                'documents': [{'text': 'A view.', 'image_base64': b64(JPEG_MAGIC), 'weak_caption': True},
                              {'text': 'Lena Varga at home', 'image_base64': b64(JPEG_MAGIC)},
                              {'text': 'article text'}]}
        try:
            with patch.dict(os.environ, {'MM_WEAK_CAPTION_IMAGE_ONLY': 'on'}):
                status, _, ranks, _ = await self.call(core.MM_RERANK_ROUTE, body, backend=frontend)
        finally:
            frontend.close()
        self.assertEqual(status, 200)
        first, second = slices
        self.assertEqual([text for text, _ in first.documents], [None, 'Lena Varga at home', 'article text'])
        self.assertEqual([text for text, _ in second.documents], [None, 'Lena Varga at home'])
        self.assertEqual(decoded, [384, 384, 640, 640])
        penalty = {0: core.softplus(-4.0), 1: core.softplus(4.0)}
        expected = {0: 2.0 - penalty[0], 1: 1.0 - penalty[1], 2: 0.5 - max(penalty.values())}
        self.assertEqual([r['index'] for r in ranks], sorted(expected, key=expected.get, reverse=True))
        for rank in ranks:
            self.assertAlmostEqual(rank['raw_score'], expected[rank['index']])
            self.assertEqual(rank['score'], rank['raw_score'])
            self.assertEqual((rank['aspect_verified'], rank['aspect_status']), (True, 'verified'))
        self.assertEqual({r['index']: r['mode'] for r in ranks}, {0: 'image_only', 1: 'image_text', 2: 'text'})


if __name__ == '__main__':
    unittest.main()
