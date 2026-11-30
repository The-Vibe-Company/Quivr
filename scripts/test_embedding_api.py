"""Authenticated OpenAI wire contract with fake inference; never launch Modal."""
import asyncio
import base64
import importlib.util
import json
import math
import os
import pathlib
import struct
import sys
import types
import unittest
from unittest.mock import AsyncMock, patch

ROOT = pathlib.Path(__file__).resolve().parents[1]
PATH = ROOT / 'deploy/modal/embedding_api.py'
spec = importlib.util.spec_from_file_location('embedding_api', PATH)
api = importlib.util.module_from_spec(spec)
spec.loader.exec_module(api)

# Real minimal decodable fixtures: checked-in JPEG/PNG plus a canonical 1x1 lossless WebP (VP8L).
JPEG_BYTES = (ROOT / 'plugins/image-metadata/fixtures/harbour.jpg').read_bytes()
PNG_BYTES = (ROOT / 'plugins/crossmodal-image/fixtures/sample-red.png').read_bytes()
WEBP_BYTES = base64.b64decode('UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=')
JPEG_B64 = base64.b64encode(JPEG_BYTES).decode('ascii')
PNG_B64 = base64.b64encode(PNG_BYTES).decode('ascii')
WEBP_B64 = base64.b64encode(WEBP_BYTES).decode('ascii')


def _vec(seed):
    return [float(seed)] + [0.0] * (api.DIMENSIONS - 1)


def _image_item(media_type='image/jpeg', data=JPEG_B64, **extra):
    return {'type': 'image_base64', 'media_type': media_type, 'data': data, **extra}


def _load_modal_embeddinggemma(env=None):
    """Import deploy/modal/embeddinggemma.py with a lightweight in-memory Modal recorder."""
    recorded = {'cls': [], 'function': [], 'enter': [], 'batched': []}

    class FakeImage:
        def __getattr__(self, _name):
            return lambda *args, **kwargs: self

    class FakeApp:
        def __init__(self, name):
            self.name = name

        def cls(self, **kwargs):
            recorded['cls'].append(kwargs)
            return lambda target: target

        def function(self, **kwargs):
            recorded['function'].append(kwargs)
            return lambda target: target

    def fake_batched(**kwargs):
        def decorator(fn):
            recorded['batched'].append((fn.__name__, kwargs))
            return fn
        return decorator

    def fake_method(**kwargs):
        def decorator(fn):
            recorded.setdefault('method', []).append((fn.__name__, kwargs))
            return fn
        return decorator

    fake_modal = types.ModuleType('modal')
    fake_modal.App = FakeApp
    fake_modal.Image = types.SimpleNamespace(debian_slim=lambda **kwargs: FakeImage())
    fake_modal.Secret = types.SimpleNamespace(from_name=lambda name, **kwargs: (name, kwargs))
    fake_modal.enter = lambda **kwargs: (recorded['enter'].append(kwargs) or (lambda fn: fn))
    fake_modal.batched = fake_batched
    fake_modal.method = fake_method
    fake_modal.concurrent = lambda **kwargs: (lambda fn: fn)
    fake_modal.asgi_app = lambda **kwargs: (lambda fn: fn)

    module_spec = importlib.util.spec_from_file_location(
        'test_modal_embeddinggemma_module', ROOT / 'deploy/modal/embeddinggemma.py',
    )
    module = importlib.util.module_from_spec(module_spec)
    with patch.dict(os.environ, env or {}, clear=False), \
         patch.dict(sys.modules, {'modal': fake_modal, 'embedding_api': api}):
        module_spec.loader.exec_module(module)
    return module, recorded


class EmbeddingAPITest(unittest.IsolatedAsyncioTestCase):
    async def request(self, body=None, *, token='Bearer placeholder-token', method='POST',
                      path='/v1/embeddings', raw=None, vectors=None, error=None,
                      multimodal=False, multimodal_vectors=None, multimodal_error=None):
        inference = AsyncMock(return_value=vectors if vectors is not None else [_vec(1.0)],
                              side_effect=error)
        mm_inference = None
        if multimodal:
            mm_inference = AsyncMock(
                return_value=multimodal_vectors if multimodal_vectors is not None else [_vec(2.0)],
                side_effect=multimodal_error,
            )
            app = api.create_app('placeholder-token', inference, embed_multimodal=mm_inference)
        else:
            app = api.create_app('placeholder-token', inference)
        messages = []
        raw = json.dumps(body).encode() if raw is None else raw
        receive = AsyncMock(return_value={'type': 'http.request', 'body': raw, 'more_body': False})
        async def send(message):
            messages.append(message)
        headers = [] if token is None else [(b'authorization', token.encode())]
        await app({'type': 'http', 'method': method, 'path': path, 'headers': headers}, receive, send)
        result = (messages[0]['status'], json.loads(messages[1]['body']), inference, receive)
        if multimodal:
            return (*result, mm_inference)
        return result

    def test_embedding_api_imports_with_stdlib_only(self):
        blocked = {name: None for name in ('PIL', 'PIL.Image', 'PIL.ImageOps', 'torch', 'numpy', 'modal')}
        with patch.dict(sys.modules, blocked):
            fresh_spec = importlib.util.spec_from_file_location('embedding_api_pure_stdlib', PATH)
            fresh = importlib.util.module_from_spec(fresh_spec)
            fresh_spec.loader.exec_module(fresh)
        items = fresh.request_inputs({'model': fresh.MODEL, 'input': ['hello', _image_item()]})
        self.assertEqual(items[0], {'type': 'text', 'text': 'hello'})
        self.assertEqual(items[1]['bytes'], JPEG_BYTES)
        self.assertEqual(items[1]['max_edge'], 512)

    async def test_authentication_precedes_payloads_health_and_gpu_dispatch(self):
        for path in ('/v1/embeddings', '/health'):
            for token in (None, '', 'Bearer wrong', 'Basic placeholder-token', 'Bearer '):
                with self.subTest(path=path, token=token):
                    status, body, inference, receive = await self.request(path=path, token=token)
                    self.assertEqual(status, 401)
                    self.assertEqual(body['error']['code'], 'unauthorized')
                    inference.assert_not_called()
                    receive.assert_not_called()
        status, body, inference, _ = await self.request(path='/health', method='GET')
        self.assertEqual(
            (status, body),
            (200, {'status': 'ok', 'model': 'google/embeddinggemma-2',
                   'revision': api.REVISION, 'modalities': ['text']}),
        )
        inference.assert_not_called()
        status, body, inference, _, mm = await self.request(path='/health', method='GET', multimodal=True)
        self.assertEqual(
            (status, body),
            (200, {'status': 'ok', 'model': 'google/embeddinggemma-2',
                   'revision': api.REVISION, 'modalities': ['text', 'image']}),
        )
        inference.assert_not_called()
        mm.assert_not_called()
        for token in ('', ' ', 'has\nnewline'):
            with self.assertRaises(ValueError):
                api.create_app(token, AsyncMock())

    async def test_requests_validate_inputs_and_return_ordered_float_vectors(self):
        valid = {'model': 'google/embeddinggemma-2', 'input': ['title: none | text: A document'],
                 'dimensions': 768, 'encoding_format': 'float'}
        for patch_body, param in [({'model': 'other'}, 'model'), ({'dimensions': True}, 'dimensions'),
                                  ({'dimensions': 256}, 'dimensions'), ({'input': []}, 'input'),
                                  ({'input': [1]}, 'input'), ({'input': ['']}, 'input'),
                                  ({'input': ['x'] * 65}, 'input'),
                                  ({'input': ['é' * (16 * 1024 + 1)]}, 'input'),
                                  ({'input': ['\x00']}, 'input'), ({'input': ['\ud800']}, 'input'),
                                  ({'input': [{'type': 'text', 'text': 'dict'}]}, 'input'),
                                  ({'input': [_image_item()]}, 'input'),
                                  ({'encoding_format': 'int8'}, 'encoding_format'),
                                  ({'encoding_format': None}, 'encoding_format')]:
            with self.subTest(patch=patch_body):
                status, body, inference, _ = await self.request({**valid, **patch_body})
                self.assertEqual(status, 400)
                self.assertEqual(body['error']['param'], param)
                inference.assert_not_called()
        for raw in (b'[]', b'null', b'{', b'{"model":"other","model":"google/embeddinggemma-2","input":"a"}',
                    b'x' * (16 * 1024 * 1024 + 1), b'[' * 10000 + b'0' + b']' * 10000):
            status, _, inference, _ = await self.request(raw=raw)
            self.assertEqual(status, 400)
            inference.assert_not_called()
        vectors = [[1.0] + [0.0] * 767, [0.0, 1.0] + [0.0] * 766]
        status, body, inference, _ = await self.request({**valid, 'input': ['first', 'second']}, vectors=vectors)
        self.assertEqual(status, 200)
        self.assertEqual(body, {'object': 'list', 'model': 'google/embeddinggemma-2',
                               'data': [{'object': 'embedding', 'index': 0, 'embedding': vectors[0]},
                                        {'object': 'embedding', 'index': 1, 'embedding': vectors[1]}]})
        inference.assert_awaited_once_with(['first', 'second'])
        status, _, inference, _ = await self.request({**valid, 'input': 'a string'})
        self.assertEqual(status, 200)
        inference.assert_awaited_once_with(['a string'])
        # A packed passage (512 body tokens plus its headline) is several KiB of
        # accented UTF-8 text and must be accepted.
        passage = 'title: Élection | text: ' + 'é' * 4000
        status, _, inference, _ = await self.request({**valid, 'input': [passage]}, vectors=[vectors[0]])
        self.assertEqual(status, 200)
        inference.assert_awaited_once_with([passage])
        # Go's encoding/json escapes HTML characters. A valid full provider
        # batch must fit the wire limit even when each byte expands sixfold.
        texts = ['<' * (32 * 1024)] * 32
        raw = json.dumps({**valid, 'input': texts}).replace('<', '\\u003c').encode()
        status, _, inference, _ = await self.request(raw=raw, vectors=[vectors[0]] * 32)
        self.assertEqual(status, 200)
        inference.assert_awaited_once_with(texts)

    async def test_base64_encoding_is_opt_in_little_endian_float32(self):
        valid = {'model': 'google/embeddinggemma-2', 'input': ['first', 'second'], 'dimensions': 768}
        vectors = [[struct.unpack('<f', struct.pack('<f', math.sin(i + j)))[0] for j in range(768)]
                   for i in range(2)]
        # `float` stays the default; a base64 request only changes the wire encoding.
        _, default, _, _ = await self.request(valid, vectors=vectors)
        _, as_float, _, _ = await self.request({**valid, 'encoding_format': 'float'}, vectors=vectors)
        status, as_base64, inference, _ = await self.request({**valid, 'encoding_format': 'base64'}, vectors=vectors)
        self.assertEqual((status, default), (200, as_float))
        inference.assert_awaited_once_with(['first', 'second'])
        for index, row in enumerate(as_base64['data']):
            raw = base64.b64decode(row['embedding'], validate=True)
            self.assertEqual(raw, struct.pack('<768f', *vectors[index]))
            self.assertEqual(list(struct.unpack('<768f', raw)), as_float['data'][index]['embedding'])
            self.assertEqual(api.unpack_float32_base64(row['embedding']), vectors[index])
            self.assertEqual((row['object'], row['index']), ('embedding', index))
        self.assertEqual(as_base64['model'], 'google/embeddinggemma-2')
        self.assertEqual(api.pack_float32_base64([1.0]), base64.b64encode(b'\x00\x00\x80\x3f').decode())
        # Multimodal requests honour it too.
        status, body, _, _, _ = await self.request(
            {**valid, 'input': [_image_item()], 'encoding_format': 'base64'}, multimodal=True,
            multimodal_vectors=[vectors[0]])
        self.assertEqual(status, 200)
        self.assertEqual(api.unpack_float32_base64(body['data'][0]['embedding']), vectors[0])

    async def test_multimodal_requests_validate_and_dispatch_by_modality(self):
        valid = {'model': api.MODEL, 'dimensions': 768, 'encoding_format': 'float'}

        # Pure-text requests (including typed text dicts) route to embed, not embed_multimodal.
        text_vecs = [_vec(1.0), _vec(2.0)]
        status, body, embed, _, mm = await self.request(
            {**valid, 'input': ['plain', {'type': 'text', 'text': 'structured'}]},
            vectors=text_vecs, multimodal=True,
        )
        self.assertEqual(status, 200)
        self.assertEqual([row['embedding'] for row in body['data']], text_vecs)
        embed.assert_awaited_once_with(['plain', 'structured'])
        mm.assert_not_called()

        # Mixed batch: JPEG, PNG, WebP, joint image+text, text str and text dict preserve order.
        mixed_input = [
            'caption zero',
            _image_item('image/jpeg', JPEG_B64),
            _image_item('image/png', PNG_B64, text='joint caption', max_edge=64),
            _image_item('image/webp', WEBP_B64, max_edge=1024),
            {'type': 'text', 'text': 'caption four'},
        ]
        mixed_vecs = [_vec(i) for i in range(len(mixed_input))]
        status, body, embed, _, mm = await self.request(
            {**valid, 'input': mixed_input}, multimodal=True, multimodal_vectors=mixed_vecs,
        )
        self.assertEqual(status, 200)
        self.assertEqual([row['index'] for row in body['data']], [0, 1, 2, 3, 4])
        self.assertEqual([row['embedding'] for row in body['data']], mixed_vecs)
        embed.assert_not_called()
        mm.assert_awaited_once()
        dispatched = mm.await_args.args[0]
        self.assertEqual(dispatched[0], {'type': 'text', 'text': 'caption zero'})
        self.assertEqual(dispatched[1], {
            'type': 'image_base64', 'media_type': 'image/jpeg', 'bytes': JPEG_BYTES, 'max_edge': 512,
        })
        self.assertEqual(dispatched[2], {
            'type': 'image_base64', 'media_type': 'image/png', 'bytes': PNG_BYTES,
            'max_edge': 64, 'text': 'joint caption',
        })
        self.assertEqual(dispatched[3], {
            'type': 'image_base64', 'media_type': 'image/webp', 'bytes': WEBP_BYTES, 'max_edge': 1024,
        })
        self.assertEqual(dispatched[4], {'type': 'text', 'text': 'caption four'})

        # Boundary maxima: 32 images alone, 32 texts + 32 images (64 total), exact 4 MiB image,
        # and multimodal body between 8 MiB and 16 MiB all succeed.
        status, _, _, _, mm = await self.request(
            {**valid, 'input': [_image_item()] * 32},
            multimodal=True, multimodal_vectors=[_vec(1.0)] * 32,
        )
        self.assertEqual(status, 200)
        self.assertEqual(len(mm.await_args.args[0]), 32)

        status, _, _, _, mm = await self.request(
            {**valid, 'input': ['t'] * 32 + [_image_item()] * 32},
            multimodal=True, multimodal_vectors=[_vec(1.0)] * 64,
        )
        self.assertEqual(status, 200)
        self.assertEqual(len(mm.await_args.args[0]), 64)

        exact_max_img = base64.b64encode(b'\xff\xd8\xff' + b'a' * (api.MAX_IMAGE_BYTES - 3)).decode('ascii')
        status, _, _, _, mm = await self.request(
            {**valid, 'input': [_image_item('image/jpeg', exact_max_img)]},
            multimodal=True, multimodal_vectors=[_vec(1.0)],
        )
        self.assertEqual(status, 200)
        self.assertEqual(len(mm.await_args.args[0][0]['bytes']), api.MAX_IMAGE_BYTES)

        # Three 3 MiB images (~12 MiB JSON) exceed MAX_BODY (8 MiB) but fit MAX_MULTIMODAL_BODY (16 MiB).
        three_mb_img = base64.b64encode(b'\xff\xd8\xff' + b'b' * (3 * 1024 * 1024 - 3)).decode('ascii')
        status, _, _, _, _ = await self.request(
            {**valid, 'input': [_image_item('image/jpeg', three_mb_img)] * 3},
            multimodal=True, multimodal_vectors=[_vec(1.0)] * 3,
        )
        self.assertEqual(status, 200)

    async def test_multimodal_requests_reject_invalid_payloads_before_dispatch(self):
        valid = {'model': api.MODEL, 'dimensions': 768, 'encoding_format': 'float'}
        oversized_img = base64.b64encode(b'\xff\xd8\xff' + b'a' * (api.MAX_IMAGE_BYTES - 2)).decode('ascii')
        bad_webp = base64.b64encode(b'RIFF\x14\x00\x00\x00XXXX' + b'\x00' * 12).decode('ascii')
        short_jpeg = base64.b64encode(b'\xff\xd8').decode('ascii')
        cases = [
            ('unsupported_media_type', [_image_item('image/gif', JPEG_B64)]),
            ('svg_media_type', [_image_item('image/svg+xml', JPEG_B64)]),
            ('magic_mismatch_png_as_jpeg', [_image_item('image/jpeg', PNG_B64)]),
            ('magic_mismatch_jpeg_as_png', [_image_item('image/png', JPEG_B64)]),
            ('magic_mismatch_bad_webp', [_image_item('image/webp', bad_webp)]),
            ('short_jpeg_magic', [_image_item('image/jpeg', short_jpeg)]),
            ('invalid_base64_chars', [_image_item('image/jpeg', '!!!not-base64!!!')]),
            ('base64_with_newline', [_image_item('image/jpeg', JPEG_B64[:4] + '\n' + JPEG_B64[4:])]),
            ('base64_with_space', [_image_item('image/jpeg', JPEG_B64 + ' ')]),
            ('base64_bad_padding', [_image_item('image/jpeg', JPEG_B64.rstrip('='))]),
            ('base64_non_ascii', [_image_item('image/jpeg', 'é' + JPEG_B64)]),
            ('base64_nul', [_image_item('image/jpeg', JPEG_B64 + '\x00')]),
            ('empty_data', [_image_item('image/jpeg', '')]),
            ('decoded_over_4mib', [_image_item('image/jpeg', oversized_img)]),
            ('thirty_three_images', [_image_item()] * 33),
            ('mixed_thirty_three_images', ['ok'] + [_image_item()] * 33),
            ('total_over_64', ['t'] * 57 + [_image_item()] * 8),
            ('text_over_64', [{'type': 'text', 'text': 'x'}] * 65),
            ('unknown_text_key', [{'type': 'text', 'text': 'ok', 'extra': 1}]),
            ('missing_text_key', [{'type': 'text'}]),
            ('unknown_image_key', [_image_item(extra='nope')]),
            ('missing_media_type', [{'type': 'image_base64', 'data': JPEG_B64}]),
            ('missing_data', [{'type': 'image_base64', 'media_type': 'image/jpeg'}]),
            ('unknown_type', [{'type': 'audio', 'data': JPEG_B64}]),
            ('max_edge_too_small', [_image_item(max_edge=63)]),
            ('max_edge_too_large', [_image_item(max_edge=1025)]),
            ('max_edge_bool', [_image_item(max_edge=True)]),
            ('max_edge_float', [_image_item(max_edge=512.0)]),
            ('max_edge_none', [_image_item(max_edge=None)]),
            ('joint_text_empty', [_image_item(text='')]),
            ('joint_text_whitespace', [_image_item(text='   ')]),
            ('joint_text_nul', [_image_item(text='hello\x00world')]),
            ('joint_text_surrogate', [_image_item(text='\ud800')]),
            ('joint_text_none', [_image_item(text=None)]),
            ('joint_text_int', [_image_item(text=123)]),
            ('joint_text_too_long', [_image_item(text='a' * (api.MAX_TEXT_BYTES + 1))]),
            ('dict_instead_of_list', _image_item()),
        ]
        for label, bad_input in cases:
            with self.subTest(case=label):
                status, body, embed, _, mm = await self.request(
                    {**valid, 'input': bad_input}, multimodal=True,
                )
                self.assertEqual(status, 400)
                self.assertEqual(body['error']['param'], 'input')
                embed.assert_not_called()
                mm.assert_not_called()

        # Oversized body (> 16 MiB) and duplicate keys in nested dicts return 400.
        dup_nested = (
            '{"model":"google/embeddinggemma-2","input":[{"type":"image_base64",'
            f'"media_type":"image/jpeg","media_type":"image/png","data":"{JPEG_B64}"}}]}}'
        ).encode()
        for raw in (b'x' * (api.MAX_MULTIMODAL_BODY + 1), dup_nested):
            status, _, embed, _, mm = await self.request(raw=raw, multimodal=True)
            self.assertEqual(status, 400)
            embed.assert_not_called()
            mm.assert_not_called()

    async def test_inference_failures_are_sanitized_and_bad_vectors_never_escape(self):
        body = {'model': 'google/embeddinggemma-2', 'input': 'document'}
        for vectors, error in [([[float('nan')] * 768], None), ([[1.0]], None), ([], None),
                               (None, RuntimeError('private diagnostic'))]:
            status, response, _, _ = await self.request(body, vectors=vectors, error=error)
            self.assertEqual(status, 503)
            self.assertEqual(response['error']['code'], 'encoding_failed')
            self.assertNotIn('private diagnostic', json.dumps(response))
        status, response, _, _, _ = await self.request(
            {'model': api.MODEL, 'input': [_image_item()]},
            multimodal=True, multimodal_error=RuntimeError('private image detail'),
        )
        self.assertEqual(status, 503)
        self.assertEqual(response['error']['code'], 'encoding_failed')
        self.assertNotIn('private image detail', json.dumps(response))

        # Client-controlled decode/pixel-bound InvalidRequest propagates as HTTP 400.
        status, response, _, _, _ = await self.request(
            {'model': api.MODEL, 'input': [_image_item()]},
            multimodal=True, multimodal_error=api.InvalidRequest('input'),
        )
        self.assertEqual(status, 400)
        self.assertEqual(response['error']['code'], 'invalid_request')
        self.assertEqual(response['error']['param'], 'input')


class _FakePILImage:
    def __init__(self, size, mode='RGBA', *, tag='raw'):
        self.size = size
        self.mode = mode
        self.tag = tag
        self.closed = False
        self.events = []

    def __enter__(self):
        return self

    def __exit__(self, *_args):
        self.close()
        return False

    def convert(self, mode):
        child = _FakePILImage(self.size, mode=mode, tag=f'{self.tag}:convert({mode})')
        child.events = self.events + [('convert', mode)]
        return child

    def resize(self, size, resampling):
        child = _FakePILImage(size, mode=self.mode, tag=f'{self.tag}:resize({size},{resampling})')
        child.events = self.events + [('resize', size, resampling)]
        return child

    def close(self):
        self.closed = True


def _fake_pil_modules(size_by_payload):
    """Build in-memory PIL / PIL.Image / PIL.ImageOps fakes for GPU helper testing."""
    pil_pkg = types.ModuleType('PIL')
    pil_image = types.ModuleType('PIL.Image')
    pil_image_ops = types.ModuleType('PIL.ImageOps')
    pil_image.MAX_IMAGE_PIXELS = None
    pil_image.Resampling = types.SimpleNamespace(BICUBIC='BICUBIC')
    opened_images = []

    def open_image(buf):
        payload = buf.read()
        size = size_by_payload[payload]
        if isinstance(size, Exception):
            raise size
        img = _FakePILImage(size, mode='RGBA', tag=f'open({size})')
        opened_images.append(img)
        return img

    def exif_transpose(img):
        transposed = _FakePILImage(img.size, mode=img.mode, tag=f'{img.tag}:exif')
        transposed.events = img.events + [('exif_transpose',)]
        opened_images.append(transposed)
        return transposed

    pil_image.open = open_image
    pil_image_ops.exif_transpose = exif_transpose
    pil_pkg.Image = pil_image
    pil_pkg.ImageOps = pil_image_ops
    return {'PIL': pil_pkg, 'PIL.Image': pil_image, 'PIL.ImageOps': pil_image_ops}, pil_image, opened_images


def _f32(value):
    return struct.unpack('<f', struct.pack('<f', float(value)))[0]


def _unit_vec(seed):
    a = float(seed)
    b = 1.0
    n = math.sqrt(a * a + b * b)
    return [_f32(a / n), _f32(b / n)] + [0.0] * (api.DIMENSIONS - 2)


class _FakeArray:
    def __init__(self, rows, dtype='float64'):
        self._rows = [list(row) for row in rows]
        self.dtype = dtype
        cols = len(self._rows[0]) if self._rows else api.DIMENSIONS
        self.shape = (len(self._rows), cols)

    def astype(self, dtype):
        if dtype == 'float32':
            return _FakeArray([[_f32(v) for v in row] for row in self._rows], dtype='float32')
        return _FakeArray(self._rows, dtype=dtype)

    def __itruediv__(self, other):
        if isinstance(other, _FakeArray):
            for idx, row in enumerate(self._rows):
                denom = other._rows[idx][0]
                self._rows[idx] = [_f32(v / denom) if self.dtype == 'float32' else v / denom for v in row]
            return self
        raise TypeError('unsupported divisor')

    def tolist(self):
        return [list(row) for row in self._rows]


def _fake_numpy_module():
    np_mod = types.ModuleType('numpy')
    np_mod.float32 = 'float32'

    def norm(arr, axis=None, keepdims=False):
        if axis != 1 or not keepdims:
            raise ValueError('expected axis=1, keepdims=True')
        return _FakeArray([[math.sqrt(sum(v * v for v in row))] for row in arr._rows], dtype=arr.dtype)

    def maximum(arr, floor):
        return _FakeArray([[max(v, floor) for v in row] for row in arr._rows], dtype=arr.dtype)

    np_mod.linalg = types.SimpleNamespace(norm=norm)
    np_mod.maximum = maximum
    return np_mod


class ModalEmbeddingGemmaContractTest(unittest.IsolatedAsyncioTestCase):
    def test_encoder_loads_vision_weights_and_registers_batching(self):
        module, recorded = _load_modal_embeddinggemma()
        self.assertEqual(recorded['batched'], [
            ('encode', {'max_batch_size': 32, 'wait_ms': 20}),
        ])
        self.assertEqual(recorded.get('method', []), [])

        loaded_calls = []

        class FakeSentenceTransformer:
            def __init__(self, *args, **kwargs):
                loaded_calls.append((args, kwargs))

        fake_hf = types.ModuleType('huggingface_hub')
        fake_hf.ModelCard = types.SimpleNamespace(
            load=lambda path: types.SimpleNamespace(data=types.SimpleNamespace(license='apache-2.0'))
        )
        fake_st = types.ModuleType('sentence_transformers')
        fake_st.SentenceTransformer = FakeSentenceTransformer
        fake_torch = types.ModuleType('torch')
        fake_torch.bfloat16 = 'torch.bfloat16'

        encoder = module.Encoder()
        with patch.dict(sys.modules, {
            'huggingface_hub': fake_hf,
            'sentence_transformers': fake_st,
            'torch': fake_torch,
        }):
            encoder.load()

        self.assertEqual(len(loaded_calls), 1)
        args, kwargs = loaded_calls[0]
        self.assertEqual(args, ('/model',))
        self.assertEqual(kwargs['device'], 'cuda')
        self.assertTrue(kwargs['local_files_only'])
        self.assertEqual(kwargs['config_kwargs'], {'audio_config': None})
        self.assertNotIn('vision_config', kwargs['config_kwargs'])
        self.assertEqual(kwargs['model_kwargs'], {'torch_dtype': 'torch.bfloat16'})

    def test_prepare_image_bounds_exif_rgb_and_bicubic_downscale(self):
        module, _ = _load_modal_embeddinggemma()
        payloads = {
            JPEG_BYTES: (1024, 512),
            PNG_BYTES: (400, 1000),
            WEBP_BYTES: (300, 200),
            b'bomb': (8000, 6000),  # 48M pixels > 40M limit
            b'corrupt': OSError('cannot identify image file'),
        }
        fake_mods, pil_image, opened = _fake_pil_modules(payloads)
        with patch.dict(sys.modules, {**fake_mods, 'embedding_api': api}):
            land = module._prepare_image(JPEG_BYTES)
            self.assertEqual(pil_image.MAX_IMAGE_PIXELS, 40_000_000)
            self.assertEqual((land.size, land.mode), ((512, 256), 'RGB'))
            self.assertEqual(land.events, [
                ('exif_transpose',), ('convert', 'RGB'), ('resize', (512, 256), 'BICUBIC'),
            ])

            port = module._prepare_image(PNG_BYTES, max_edge=256)
            self.assertEqual((port.size, port.mode), ((102, 256), 'RGB'))

            small = module._prepare_image(WEBP_BYTES)
            self.assertEqual((small.size, small.mode), ((300, 200), 'RGB'))
            self.assertEqual(small.events, [('exif_transpose',), ('convert', 'RGB')])

            for bad_payload, bad_edge in ((b'bomb', 512), (b'corrupt', 512), (WEBP_BYTES, 32)):
                with self.assertRaises(api.InvalidRequest) as ctx:
                    module._prepare_image(bad_payload, max_edge=bad_edge)
                self.assertEqual(ctx.exception.param, 'input')

        self.assertTrue(all(img.closed for img in opened))

    def test_encode_image_handles_pure_joint_and_mixed_batches_in_order(self):
        module, _ = _load_modal_embeddinggemma()
        payloads = {
            JPEG_BYTES: (800, 400),
            PNG_BYTES: (600, 600),
            WEBP_BYTES: (300, 200),
            b'corrupt': OSError('truncated image'),
        }
        fake_mods, _, _ = _fake_pil_modules(payloads)

        encode_calls = []

        class FakeModel:
            def encode(self, batch, **kwargs):
                encode_calls.append((list(batch), kwargs))
                rows = []
                for entry in batch:
                    if isinstance(entry, dict):
                        seed = 100.0 + len(entry['text'])
                    else:
                        seed = float(entry.size[0])
                    # Distinct 2D direction scaled slightly off unit norm to exercise float32 renorm.
                    rows.append([seed, 1.0] + [0.0] * (api.DIMENSIONS - 2))
                return _FakeArray(rows)

        encoder = module.Encoder()
        encoder.model = FakeModel()
        items = [
            {'bytes': JPEG_BYTES, 'max_edge': 512},
            {'bytes': PNG_BYTES, 'max_edge': 256, 'text': 'hello'},
            {'bytes': b'corrupt', 'max_edge': 512},
            {'bytes': WEBP_BYTES, 'max_edge': 512},
        ]
        patch_mods = {**fake_mods, 'embedding_api': api, 'numpy': _fake_numpy_module()}
        with patch.dict(sys.modules, patch_mods):
            vectors = encoder.encode(items)

        self.assertEqual(len(encode_calls), 2)
        pure_batch, pure_kwargs = encode_calls[0]
        joint_batch, joint_kwargs = encode_calls[1]
        self.assertEqual(len(pure_batch), 2)
        self.assertIsInstance(pure_batch[0], _FakePILImage)
        self.assertIsInstance(pure_batch[1], _FakePILImage)
        self.assertEqual(len(joint_batch), 1)
        self.assertEqual(list(joint_batch[0].keys()), ['text', 'image'])
        self.assertEqual(joint_batch[0]['text'], 'hello')
        self.assertEqual(joint_batch[0]['image'].size, (256, 256))
        expected_kwargs = {
            'prompt': '',
            'batch_size': 8,
            'show_progress_bar': False,
            'convert_to_numpy': True,
            'normalize_embeddings': True,
        }
        self.assertEqual(pure_kwargs, expected_kwargs)
        self.assertEqual(joint_kwargs, expected_kwargs)
        # Exact input order preserved with unit-norm float32 vectors; corrupt item isolated as None.
        self.assertIsNone(vectors[2])
        for actual, expected in zip((vectors[0], vectors[1], vectors[3]), (_unit_vec(512.0), _unit_vec(105.0), _unit_vec(300.0))):
            self.assertEqual(len(actual), api.DIMENSIONS)
            self.assertAlmostEqual(actual[0], expected[0], places=5)
            self.assertAlmostEqual(actual[1], expected[1], places=5)
            self.assertAlmostEqual(math.sqrt(sum(v * v for v in actual)), 1.0, places=5)
        # Every prepared PIL image is closed after encode_image completes.
        self.assertTrue(pure_batch[0].closed and pure_batch[1].closed and joint_batch[0]['image'].closed)

    async def test_web_preserves_index_order_across_out_of_order_text_and_image_calls(self):
        module, _ = _load_modal_embeddinggemma()
        text_calls = []
        image_calls = []
        image_done = asyncio.Event()
        bad_jpeg = b'\xff\xd8\xff\x00truncated'

        async def encode_aio(item):
            if isinstance(item, str):
                text_calls.append(item)
                # Wait for image calls to finish first so completions arrive strictly out of order.
                await image_done.wait()
                return _vec(10.0 if item == 'first text' else 40.0)
            if item['bytes'] == bad_jpeg:
                return None
            image_calls.append(item)
            if len(image_calls) == 2:
                image_done.set()
            return _vec(30.0 if 'text' in item else 20.0)

        class FakeEncoderInstance:
            encode = types.SimpleNamespace(remote=types.SimpleNamespace(aio=encode_aio))

        with patch.dict(os.environ, {'EMBED_API_KEY': 'secret-token'}, clear=False), \
             patch.dict(sys.modules, {'embedding_api': api}), \
             patch.object(module, 'Encoder', return_value=FakeEncoderInstance()):
            asgi_app = module.web()

        async def call_asgi(method, path, body=None):
            raw = b'' if body is None else json.dumps(body).encode()
            messages = []
            receive = AsyncMock(return_value={'type': 'http.request', 'body': raw, 'more_body': False})
            async def send(msg):
                messages.append(msg)
            await asgi_app(
                {'type': 'http', 'method': method, 'path': path,
                 'headers': [(b'authorization', b'Bearer secret-token')]},
                receive, send,
            )
            return messages[0]['status'], json.loads(messages[1]['body'])

        status, health = await call_asgi('GET', '/health')
        self.assertEqual(status, 200)
        self.assertEqual(health['modalities'], ['text', 'image'])

        status, response = await call_asgi('POST', '/v1/embeddings', {
            'model': api.MODEL,
            'input': [
                'first text',
                _image_item('image/jpeg', JPEG_B64),
                _image_item('image/png', PNG_B64, text='joint'),
                {'type': 'text', 'text': 'last text'},
            ],
        })
        self.assertEqual(status, 200)
        self.assertEqual(text_calls, ['first text', 'last text'])
        self.assertEqual(len(image_calls), 2)
        self.assertEqual([row['index'] for row in response['data']], [0, 1, 2, 3])
        self.assertEqual(
            [row['embedding'] for row in response['data']],
            [_vec(10.0), _vec(20.0), _vec(30.0), _vec(40.0)],
        )

        # Malformed image bytes that pass magic-byte prefix checks return HTTP 400, not 503.
        status, err_body = await call_asgi('POST', '/v1/embeddings', {
            'model': api.MODEL,
            'input': [_image_item('image/jpeg', base64.b64encode(bad_jpeg).decode('ascii'))],
        })
        self.assertEqual(status, 400)
        self.assertEqual(err_body['error']['code'], 'invalid_request')
        self.assertEqual(err_body['error']['param'], 'input')


if __name__ == '__main__':
    unittest.main()
