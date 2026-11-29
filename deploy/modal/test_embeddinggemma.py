"""Unit tests for deploy/modal/embeddinggemma.py multimodal encoding behavior."""
import importlib.util
import math
import pathlib
import struct
import sys
import types
import unittest
from unittest.mock import patch

MODAL_DIR = pathlib.Path(__file__).resolve().parent
EMBEDDING_API_PATH = MODAL_DIR / 'embedding_api.py'
EMBEDDINGGEMMA_PATH = MODAL_DIR / 'embeddinggemma.py'


def _load_embedding_api():
    spec = importlib.util.spec_from_file_location('embedding_api', EMBEDDING_API_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _load_embeddinggemma():
    class FakeImage:
        def __getattr__(self, _name):
            return lambda *args, **kwargs: self

    class FakeApp:
        def __init__(self, name):
            self.name = name

        def cls(self, **kwargs):
            return lambda target: target

        def function(self, **kwargs):
            return lambda target: target

    fake_modal = types.ModuleType('modal')
    fake_modal.App = FakeApp
    fake_modal.Image = types.SimpleNamespace(debian_slim=lambda **kwargs: FakeImage())
    fake_modal.Secret = types.SimpleNamespace(from_name=lambda *args, **kwargs: ('secret', args, kwargs))
    fake_modal.enter = lambda: (lambda fn: fn)
    fake_modal.batched = lambda **kwargs: (lambda fn: fn)
    fake_modal.concurrent = lambda **kwargs: (lambda fn: fn)
    fake_modal.asgi_app = lambda: (lambda fn: fn)

    spec = importlib.util.spec_from_file_location('embeddinggemma_unit_test', EMBEDDINGGEMMA_PATH)
    module = importlib.util.module_from_spec(spec)
    with patch.dict(sys.modules, {'modal': fake_modal}):
        spec.loader.exec_module(module)
    return module


def _f32(value: float) -> float:
    return struct.unpack('<f', struct.pack('<f', float(value)))[0]


class _FakeFloat32Array:
    """Minimal float32 2D array shim when numpy is not installed."""

    def __init__(self, rows, dtype='float64'):
        self._rows = [list(row) for row in rows]
        self.dtype = dtype
        cols = len(self._rows[0]) if self._rows else 0
        self.shape = (len(self._rows), cols)

    def astype(self, dtype):
        if dtype == 'float32':
            return _FakeFloat32Array([[_f32(v) for v in row] for row in self._rows], dtype='float32')
        return _FakeFloat32Array(self._rows, dtype=dtype)

    def __itruediv__(self, other):
        if isinstance(other, _FakeFloat32Array):
            for r_idx, row in enumerate(self._rows):
                denom = other._rows[r_idx][0]
                self._rows[r_idx] = [_f32(v / denom) if self.dtype == 'float32' else v / denom for v in row]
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
        out = [[math.sqrt(sum(v * v for v in row))] for row in arr._rows]
        return _FakeFloat32Array(out, dtype=arr.dtype)

    def maximum(arr, floor):
        out = [[max(v, floor) for v in row] for row in arr._rows]
        return _FakeFloat32Array(out, dtype=arr.dtype)

    np_mod.linalg = types.SimpleNamespace(norm=norm)
    np_mod.maximum = maximum
    return np_mod


class _FakePILImage:
    def __init__(self, size=(256, 256)):
        self.size = size
        self.closed = False

    def close(self):
        self.closed = True


class EmbeddingGemmaMultimodalTest(unittest.TestCase):
    def test_joint_key_order_and_float32_l2_renormalization(self):
        api = _load_embedding_api()
        module = _load_embeddinggemma()

        try:
            import numpy as np
            use_real_numpy = True
        except ModuleNotFoundError:
            np = _fake_numpy_module()
            use_real_numpy = False

        encode_calls = []
        raw_dtypes = []

        def _make_array(rows):
            if use_real_numpy:
                return np.asarray(rows, dtype=np.float16)
            return _FakeFloat32Array(rows, dtype='bfloat16')

        class _TrackingArray:
            def __init__(self, inner):
                self._inner = inner
                self.shape = inner.shape

            def astype(self, dtype):
                raw_dtypes.append(dtype)
                return self._inner.astype(dtype)

        class FakeModel:
            def encode(self, batch, **kwargs):
                encode_calls.append(list(batch))
                rows = []
                for idx, entry in enumerate(batch):
                    row = [0.0] * api.DIMENSIONS
                    if isinstance(entry, dict):
                        # Simulated bfloat16 +0.26% norm jitter (norm ~ 1.0026).
                        row[0] = 0.6 * 1.0026
                        row[1] = 0.8 * 1.0026
                    elif idx == 0:
                        # Simulated bfloat16 -0.26% norm jitter (norm ~ 0.9974).
                        row[0] = 0.8 * 0.9974
                        row[1] = 0.6 * 0.9974
                    else:
                        # All-zero vector exercises the 1e-12 denominator floor.
                        pass
                    rows.append(row)
                return _TrackingArray(_make_array(rows))

        encoder = module.Encoder()
        encoder.model = FakeModel()
        items = [
            {'bytes': b'pure-1', 'max_edge': 512},
            {'bytes': b'joint-1', 'max_edge': 512, 'text': 'title: Harbour | text: Fishing boats at dusk'},
            {'bytes': b'pure-zero', 'max_edge': 512},
        ]

        patch_mods = {'embedding_api': api}
        if not use_real_numpy:
            patch_mods['numpy'] = np

        with patch.dict(sys.modules, patch_mods), \
             patch.object(module, '_prepare_image', side_effect=lambda raw, edge=512: _FakePILImage()):
            vectors = encoder.encode(items)

        self.assertEqual(len(encode_calls), 2)
        pure_batch, joint_batch = encode_calls[0], encode_calls[1]
        self.assertEqual(len(pure_batch), 2)
        self.assertEqual(len(joint_batch), 1)

        # Verify joint dict puts 'text' strictly before 'image'.
        self.assertEqual(list(joint_batch[0].keys()), ['text', 'image'])
        self.assertEqual(joint_batch[0]['text'], 'title: Harbour | text: Fishing boats at dusk')

        # Verify float32 cast was invoked for both pure and joint batches.
        self.assertEqual(raw_dtypes, [np.float32, np.float32])

        # Verify row-wise L2 re-normalization restores unit length and handles zero rows safely.
        norm_pure = math.sqrt(sum(v * v for v in vectors[0]))
        norm_joint = math.sqrt(sum(v * v for v in vectors[1]))
        self.assertAlmostEqual(norm_pure, 1.0, places=5)
        self.assertAlmostEqual(norm_joint, 1.0, places=5)
        self.assertAlmostEqual(vectors[0][0], 0.8, places=3)
        self.assertAlmostEqual(vectors[0][1], 0.6, places=3)
        self.assertAlmostEqual(vectors[1][0], 0.6, places=3)
        self.assertAlmostEqual(vectors[1][1], 0.8, places=3)
        self.assertTrue(all(math.isfinite(v) and v == 0.0 for v in vectors[2]))


if __name__ == '__main__':
    unittest.main()
