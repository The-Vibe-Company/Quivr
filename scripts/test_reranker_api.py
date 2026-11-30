"""Exercise the deployed reranking wire contract with fake GPU inference."""
import contextlib
import importlib.util
import json
import os
import pathlib
import re
import sys
import types
import unittest
from unittest.mock import AsyncMock, patch

from deploy.modal import reranker_api as api

ROOT = pathlib.Path(__file__).resolve().parents[1]
AUTH = (b'authorization', b'Bearer test-token')
VALID = {'query': 'What is the capital of France?', 'texts': ['Berlin', 'Paris']}


class RerankerAPITest(unittest.IsolatedAsyncioTestCase):
    async def request(self, body=VALID, *, headers=(AUTH,), method='POST', path='/rerank',
                      chunks=None, margins=(-2.0, 2.0), failure=None):
        score = AsyncMock(return_value=margins, side_effect=failure)
        app = api.create_app('test-token', score, model='test/model', revision='test-revision')
        if chunks is None:
            chunks = [json.dumps(body).encode()]
        receive = AsyncMock(side_effect=[
            {'type': 'http.request', 'body': chunk, 'more_body': index < len(chunks) - 1}
            for index, chunk in enumerate(chunks)
        ])
        send = AsyncMock()
        await app({'type': 'http', 'headers': headers, 'method': method, 'path': path}, receive, send)
        start, payload = (call.args[0] for call in send.await_args_list)
        return start, json.loads(payload['body']), score, receive

    async def test_authentication_and_health_skip_inference_and_body(self):
        for path, method in [('/health', 'GET'), ('/rerank', 'POST')]:
            for headers in [(), ((b'authorization', b'Bearer wrong'),), (AUTH, AUTH)]:
                with self.subTest(path=path, headers=headers):
                    start, _, score, receive = await self.request(headers=headers, path=path, method=method)
                    self.assertEqual(start['status'], 401)
                    self.assertIn((b'www-authenticate', b'Bearer'), start['headers'])
                    receive.assert_not_awaited()
                    score.assert_not_awaited()
        start, body, score, receive = await self.request(path='/health', method='GET')
        self.assertEqual(start['status'], 200)
        self.assertEqual(body, {'status': 'ok', 'model': 'test/model', 'revision': 'test-revision'})
        receive.assert_not_awaited()
        score.assert_not_awaited()
        for invalid_key in ('', 'two words', 'line\nbreak', 'é', '\x00'):
            with self.assertRaises(ValueError):
                api.create_app(invalid_key, score, model='test/model', revision='test-revision')

    async def test_invalid_requests_never_dispatch(self):
        for patch, param in [
            ({'query': ' '}, 'query'), ({'query': 'x' * 8193}, 'query'),
            ({'texts': 'Paris'}, 'texts'), ({'texts': []}, 'texts'),
            ({'texts': ['x'] * 129}, 'texts'), ({'texts': [None]}, 'texts'),
            ({'texts': ['é' * 4097]}, 'texts'), ({'texts': ['\x00']}, 'texts'),
            ({'texts': ['\ud800']}, 'texts'), ({'instruction': 'x' * 2049}, 'instruction'),
            ({'raw_score': 1}, 'raw_score'), ({'raw_scores': 'true'}, 'raw_scores'),
            ({'raw_score': True, 'raw_scores': False}, 'raw_score'),
            ({'truncate': []}, 'truncate'), ({'return_text': None}, 'return_text'),
            ({'truncation_direction': 'center'}, 'truncation_direction'),
        ]:
            with self.subTest(param=param, patch=repr(patch)[:100]):
                start, body, score, _ = await self.request({**VALID, **patch})
                self.assertEqual(start['status'], 400)
                self.assertEqual(body['error']['param'], param)
                score.assert_not_awaited()
        for chunks in [
            [b'[]'], [b'{"query":'], [b'{"query":"x","query":"y","texts":["z"]}'],
            [b' ' * (4 * 1024 * 1024), b' ' * (4 * 1024 * 1024), b'x'],
        ]:
            start, _, score, _ = await self.request(chunks=chunks)
            self.assertEqual(start['status'], 400)
            score.assert_not_awaited()

    async def test_raw_and_probability_scores_keep_indices_and_rank_order(self):
        request = {**VALID, 'texts': ['first', 'second', 'third', 'fourth', 'fifth']}
        margins = (1000.0, 1001.0, -1000.0, 0.0, 2.0)
        for flags in ({'raw_score': True}, {'raw_scores': True}, {'raw_score': False}, {}):
            with self.subTest(flags=flags):
                start, ranks, score, _ = await self.request(
                    {**request, **flags, 'return_text': True, 'instruction': 'Find an exact match',
                     'truncate': True, 'truncation_direction': 'Left'}, margins=margins,
                )
                self.assertEqual(start['status'], 200)
                self.assertEqual([row['index'] for row in ranks], [1, 0, 4, 3, 2])
                self.assertEqual([row['text'] for row in ranks], ['second', 'first', 'fifth', 'fourth', 'third'])
                self.assertEqual([row['raw_score'] for row in ranks], [1001, 1000, 2, 0, -1000])
                scores = [row['score'] for row in ranks]
                if any(flags.values()):
                    self.assertEqual(scores, [1001, 1000, 2, 0, -1000])
                else:
                    self.assertEqual(scores[:2], [1, 1])
                    self.assertAlmostEqual(scores[2], 0.880797, places=6)
                    self.assertEqual(scores[3:], [0.5, 0])
                score.assert_awaited_once()
                scored = score.await_args.args[0]
                self.assertEqual((scored.instruction, scored.truncate, scored.truncation_direction),
                                 ('Find an exact match', True, 'left'))

    async def test_model_failures_are_sanitized(self):
        for margins, failure, status, code in [
            (None, None, 400, 'input_too_long'),
            ((1.0,), None, 503, 'reranking_failed'),
            ((0.0, float('nan')), None, 503, 'reranking_failed'),
            (None, RuntimeError('private model diagnostic'), 503, 'reranking_failed'),
        ]:
            start, body, _, _ = await self.request(margins=margins, failure=failure)
            self.assertEqual(start['status'], status)
            self.assertEqual(body['error']['code'], code)
            self.assertNotIn('private model diagnostic', json.dumps(body))


class ScoringTest(unittest.TestCase):
    def test_instruction_formats_for_both_model_kinds(self):
        self.assertEqual(api.qwen_pair('question', 'passage', 'Match the topic'),
                         '<Instruct>: Match the topic\n<Query>: question\n<Document>: passage')
        self.assertEqual(api.qwen_pair('question', 'passage', None),
                         '<Instruct>: Given a web search query, retrieve relevant passages that answer the query'
                         '\n<Query>: question\n<Document>: passage')
        self.assertEqual(api.classifier_query('question', 'Match the topic'), 'Match the topic\nquestion')
        self.assertEqual(api.classifier_query('question', None), 'question')

    def test_class_logits_yield_unsaturated_relevance_margins(self):
        self.assertEqual(api.logit_margin([-50.0, 30.0]), 80.0)
        self.assertEqual(api.logit_margin([30.0, -50.0]), -80.0)
        self.assertEqual(api.logit_margin([-30.0]), -30.0)
        with self.assertRaises(RuntimeError):
            api.logit_margin([1.0, 2.0, 3.0])


class DynamicBatchingTest(unittest.TestCase):
    def test_plan_sorts_ascending_respects_padded_token_and_size_budgets_and_unsorts(self):
        # Lengths: idx0=100, idx1=10, idx2=50, idx3=10, idx4=300, idx5=40
        items = [{'input_ids': [i] * length} for i, length in enumerate((100, 10, 50, 10, 300, 40))]
        # Sorted ascending: (10,1), (10,3), (40,5), (50,2), (100,0), (300,4)
        # Budget max_batch_tokens=150, max_batch_size=3:
        # [1, 3, 5] -> 3*40=120 <= 150 (full at max_batch_size=3)
        # [2, 0] -> 2*100=200 > 150 so [2] then [0]
        # [4] -> single item 300 > 150 still packed as singleton
        batches = api.plan_dynamic_batches(items, max_batch_tokens=150, max_batch_size=3)
        self.assertEqual(batches, [[1, 3, 5], [2], [0], [4]])

        seen_batches = []

        def fake_score(batch):
            seen_batches.append([len(row['input_ids']) for row in batch])
            return [row['input_ids'][0] * 10.0 + len(row['input_ids']) for row in batch]

        restored = api.score_dynamic_batches(items, fake_score, max_batch_tokens=150, max_batch_size=3)
        self.assertEqual(seen_batches, [[10, 10, 40], [50], [100], [300]])
        self.assertEqual(restored, [100.0, 20.0, 70.0, 40.0, 340.0, 90.0])

    def test_defaults_handle_empty_text_estimates_and_validation(self):
        self.assertEqual(api.DEFAULT_MAX_BATCH_TOKENS, 12288)
        self.assertEqual(api.DEFAULT_MAX_BATCH_SIZE, 32)
        self.assertEqual(api.plan_dynamic_batches([]), [])
        self.assertEqual(api.score_dynamic_batches([], lambda batch: []), [])
        # Raw strings use a conservative UTF-8 byte upper bound (>= true BPE token count).
        self.assertEqual(api.estimate_token_length(''), 1)
        self.assertEqual(api.estimate_token_length('é' * 5), 10)
        texts = ['x' * 40, 'a', 'y' * 12]
        batches = api.plan_dynamic_batches(texts, max_batch_tokens=24, max_batch_size=2)
        self.assertEqual(batches, [[1, 2], [0]])
        for bad_kwargs in (
            {'max_batch_tokens': 0}, {'max_batch_tokens': True},
            {'max_batch_size': 0}, {'max_batch_size': 2.5},
        ):
            with self.assertRaises(ValueError):
                api.plan_dynamic_batches([[1]], **bad_kwargs)
        with self.assertRaises(ValueError):
            api.unsort_scores([[0, 0]], [[1.0, 2.0]])
        with self.assertRaises(ValueError):
            api.unsort_scores([[0, 1]], [[1.0]])

    def test_shared_token_prefix_len_preserves_minimum_suffix_and_handles_divergence(self):
        self.assertEqual(api.shared_token_prefix_len([]), 0)
        self.assertEqual(api.shared_token_prefix_len([[1, 2, 3]]), 0)
        self.assertEqual(api.shared_token_prefix_len([[1, 2, 3, 4], [1, 2, 3, 9]]), 3)
        # Identical sequences still leave at least min_suffix_len=1 token for suffix pass.
        self.assertEqual(api.shared_token_prefix_len([[1, 2, 3], [1, 2, 3]]), 2)
        self.assertEqual(api.shared_token_prefix_len([[1, 2, 3], [9, 2, 3]]), 0)

    def test_plan_packed_batches_packs_by_unpadded_token_sum_and_respects_caps(self):
        # Lengths: idx0=100, idx1=10, idx2=50, idx3=10, idx4=300, idx5=40
        items = [{'input_ids': [i] * length} for i, length in enumerate((100, 10, 50, 10, 300, 40))]
        # Sorted ascending: (10,1), (10,3), (40,5), (50,2), (100,0), (300,4)
        # With unpadded token sum <= 150 and max_batch_size=4:
        # [1, 3, 5, 2] -> 10+10+40+50 = 110 <= 150 (4 items, hits max_batch_size=4; padded would be 4*50=200 > 150!)
        # [0] -> 100 <= 150
        # [4] -> 300 > 150 forms singleton
        batches = api.plan_packed_batches(items, max_batch_tokens=150, max_batch_size=4)
        self.assertEqual(batches, [[1, 3, 5, 2], [0], [4]])
        self.assertEqual(api.plan_packed_batches([]), [])
        for bad_kwargs in (
            {'max_batch_tokens': 0}, {'max_batch_tokens': True},
            {'max_batch_size': 0}, {'max_batch_size': 2.5},
        ):
            with self.assertRaises(ValueError):
                api.plan_packed_batches([[1]], **bad_kwargs)

    def test_pack_sequence_metadata_resets_positions_and_computes_cu_seqlens(self):
        meta = api.pack_sequence_metadata([[10, 11, 12], [20], [30, 31, 32, 33]])
        self.assertEqual(meta['input_ids'], [10, 11, 12, 20, 30, 31, 32, 33])
        self.assertEqual(meta['position_ids'], [0, 1, 2, 0, 0, 1, 2, 3])
        self.assertEqual(meta['cu_seqlens'], [0, 3, 4, 8])
        self.assertEqual(meta['max_seqlen'], 4)
        self.assertEqual(meta['last_token_indices'], [2, 3, 7])
        with self.assertRaises(ValueError):
            api.pack_sequence_metadata([])
        with self.assertRaises(ValueError):
            api.pack_sequence_metadata([[1, 2], []])

    def test_should_use_prefix_kv_with_varlen_dispatches_by_prefix_dominance(self):
        # No prefix -> always pack.
        self.assertFalse(api.should_use_prefix_kv_with_varlen([500, 400, 600], 0))
        # Single sequence -> zero padding, static prefix KV reuse wins.
        self.assertTrue(api.should_use_prefix_kv_with_varlen([500], 60))
        # Typical /rerank (50 docs of 200..600 tokens, short 60-token query prefix) -> pack varlen!
        rerank_lengths = [200 + (i % 10) * 40 for i in range(50)]
        self.assertFalse(api.should_use_prefix_kv_with_varlen(rerank_lengths, 60))
        # /v1/classify article_first (64 alerts of 30 tokens sharing a 1,500-token article prefix) -> prefix-KV!
        classify_lengths = [1500 + 20 + (i % 15) for i in range(64)]
        self.assertTrue(api.should_use_prefix_kv_with_varlen(classify_lengths, 1500))


def _load_modal_reranker(env):
    """Import deploy/modal/reranker.py with a lightweight in-memory Modal decorator recorder."""
    recorded = {'cls': [], 'function': [], 'enter': []}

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

    fake_modal = types.ModuleType('modal')
    fake_modal.App = FakeApp
    fake_modal.Image = types.SimpleNamespace(debian_slim=lambda **kwargs: FakeImage())
    fake_modal.Secret = types.SimpleNamespace(from_name=lambda name, **kwargs: (name, kwargs))
    fake_modal.enter = lambda **kwargs: (recorded['enter'].append(kwargs) or (lambda fn: fn))
    fake_modal.method = lambda **kwargs: (lambda fn: fn)
    fake_modal.concurrent = lambda **kwargs: (lambda fn: fn)
    fake_modal.asgi_app = lambda **kwargs: (lambda fn: fn)

    spec = importlib.util.spec_from_file_location('test_modal_reranker_module', ROOT / 'deploy/modal/reranker.py')
    module = importlib.util.module_from_spec(spec)
    with patch.dict(os.environ, env, clear=False), \
         patch.dict(sys.modules, {'modal': fake_modal, 'reranker_api': api}):
        spec.loader.exec_module(module)
    return module, recorded


class FakeTensor:
    def __init__(self, data):
        self.data = data

    @property
    def shape(self):
        if not isinstance(self.data, list):
            return ()
        if not self.data or not isinstance(self.data[0], list):
            return (len(self.data),)
        if not self.data[0] or not isinstance(self.data[0][0], list):
            return (len(self.data), len(self.data[0]))
        return (len(self.data), len(self.data[0]), len(self.data[0][0]))

    @property
    def dtype(self):
        return 'int64'

    def to(self, _device):
        return self

    def long(self):
        return self

    def float(self):
        return self

    def tolist(self):
        return self.data

    def cumsum(self, _dim):
        out = []
        for row in self.data:
            total, acc = 0, []
            for v in row:
                total += v
                acc.append(total)
            out.append(acc)
        return FakeTensor(out)

    def __sub__(self, scalar):
        return FakeTensor([[v - scalar for v in row] for row in self.data])

    def __eq__(self, scalar):
        return FakeTensor([[v == scalar for v in row] for row in self.data])

    def masked_fill_(self, mask, value):
        for r, mrow in enumerate(mask.data):
            for c, cond in enumerate(mrow):
                if cond:
                    self.data[r][c] = value
        return self

    def __getitem__(self, key):
        if isinstance(key, tuple) and len(key) == 2 and key[0] == slice(None) and isinstance(key[1], slice):
            return FakeTensor([row[key[1]] for row in self.data])
        if isinstance(key, tuple) and len(key) == 3 and key[0] == slice(None) and key[1] == -1:
            col_ids = key[2]
            return FakeTensor([[row[-1][cid] for cid in col_ids] for row in self.data])
        raise TypeError(f'unsupported index {key!r}')


class FakeBatch(dict):
    def to(self, _device):
        return self


class FakeCache:
    def __init__(self, seq_len, batch_size=1):
        self.seq_len = seq_len
        self.batch_size = batch_size

    def get_seq_length(self):
        return self.seq_len

    def batch_repeat_interleave(self, repeats):
        self.batch_size *= repeats


class ModalRerankerContractTest(unittest.TestCase):
    def test_pinned_models_and_warm_snapshot_defaults(self):
        module, rec_cold = _load_modal_reranker({
            'RERANKER_MODEL': 'Qwen/Qwen3-Reranker-0.6B',
            'RERANKER_MIN_CONTAINERS': '0',
            'RERANKER_MAX_CONTAINERS': '2',
        })
        self.assertEqual(
            set(module.MODELS),
            {
                'Qwen/Qwen3-Reranker-4B',
                'Qwen/Qwen3-Reranker-0.6B',
                'BAAI/bge-reranker-v2-m3',
                'BAAI/bge-reranker-base',
            },
        )
        for name, (revision, license_id, kind, max_tokens) in module.MODELS.items():
            with self.subTest(model=name):
                self.assertRegex(revision, re.compile(r'^[0-9a-f]{40}$'))
                self.assertIn(license_id, ('apache-2.0', 'mit'))
                self.assertIn(kind, ('qwen', 'classifier'))
                self.assertGreater(max_tokens, 0)
        self.assertEqual(module.MODELS['Qwen/Qwen3-Reranker-0.6B'][2], 'qwen')
        self.assertEqual(module.MODELS['BAAI/bge-reranker-v2-m3'][2], 'classifier')
        self.assertEqual(rec_cold['cls'][0]['scaledown_window'], 300)
        self.assertTrue(rec_cold['cls'][0]['enable_memory_snapshot'])
        self.assertEqual(rec_cold['enter'], [{'snap': True}, {'snap': False}])
        self.assertEqual(rec_cold['function'][0]['min_containers'], 0)
        self.assertEqual(rec_cold['function'][0]['scaledown_window'], 300)

        _, rec_warm = _load_modal_reranker({
            'RERANKER_MODEL': 'BAAI/bge-reranker-v2-m3',
            'RERANKER_MIN_CONTAINERS': '1',
            'RERANKER_MAX_CONTAINERS': '2',
        })
        self.assertEqual(rec_warm['cls'][0]['min_containers'], 1)
        self.assertEqual(rec_warm['function'][0]['min_containers'], 1)
        self.assertEqual(rec_warm['cls'][0]['memory'], 8192)

    def test_qwen_kv_prefix_cache_reuse_and_shape_mismatch_fallback(self):
        fake_torch = types.ModuleType('torch')
        fake_torch.long = 'int64'
        fake_torch.inference_mode = contextlib.nullcontext
        fake_torch.tensor = lambda data, **kwargs: FakeTensor(data)
        fake_torch.ones = lambda shape, **kwargs: FakeTensor([[1] * shape[1] for _ in range(shape[0])])
        fake_torch.cat = lambda tensors, dim=1: FakeTensor(
            [a + b for a, b in zip(tensors[0].data, tensors[1].data)]
        )

        class FakeTokenizer:
            def pad(self, items, padding=True, return_tensors='pt'):
                width = max(len(item['input_ids']) for item in items)
                ids, mask = [], []
                for item in items:
                    pad_len = width - len(item['input_ids'])
                    ids.append([0] * pad_len + list(item['input_ids']))
                    mask.append([0] * pad_len + [1] * len(item['input_ids']))
                return FakeBatch(input_ids=FakeTensor(ids), attention_mask=FakeTensor(mask))

        for mode in ('reuse', 'runtime_error', 'seq_len_mismatch'):
            with self.subTest(mode=mode):
                module, _ = _load_modal_reranker({
                    'RERANKER_MODEL': 'Qwen/Qwen3-Reranker-0.6B',
                    'RERANKER_MAX_BATCH_TOKENS': '18',
                    'RERANKER_MAX_BATCH_SIZE': '2',
                })
                calls = {'prefix': 0, 'cached': 0, 'standard': 0}
                prefix_logits_to_keep = []

                def fake_model(**kwargs):
                    if kwargs.get('use_cache') is True and 'past_key_values' not in kwargs:
                        calls['prefix'] += 1
                        prefix_logits_to_keep.append(kwargs.get('logits_to_keep'))
                        reported_len = kwargs['input_ids'].shape[1]
                        if mode == 'seq_len_mismatch':
                            reported_len -= 1
                        return types.SimpleNamespace(past_key_values=FakeCache(reported_len))
                    if 'past_key_values' in kwargs:
                        calls['cached'] += 1
                        if mode == 'runtime_error':
                            raise RuntimeError('cache shape mismatch')
                        rows = kwargs['input_ids'].data
                    else:
                        calls['standard'] += 1
                        rows = kwargs['input_ids'].data
                    # Last token id encodes the document score so unsorting is verified end to end.
                    logits = [[[-1.0, float(row[-1])]] for row in rows]
                    return types.SimpleNamespace(logits=FakeTensor(logits))

                reranker = module.Reranker()
                reranker.tokenizer = FakeTokenizer()
                reranker.model = fake_model
                reranker.label_ids = [0, 1]
                # Shared prefix [10, 11, 12], varying lengths to force length-sorted multi-batching.
                prepared = [
                    {'input_ids': [10, 11, 12, 20, 21, 22, 23, 5]},  # len 8, doc tag 5
                    {'input_ids': [10, 11, 12, 1]},                  # len 4, doc tag 1
                    {'input_ids': [10, 11, 12, 30, 31, 9]},          # len 6, doc tag 9
                ]
                reranker.prepare = lambda *args: prepared

                with patch.dict(sys.modules, {'torch': fake_torch, 'reranker_api': api}):
                    margins = reranker.score('q', ['a', 'b', 'c'], None, True, 'right')

                # logit_margin([-1.0, tag]) == tag - (-1.0) == tag + 1.0, restored to original order!
                self.assertEqual(margins, [6.0, 2.0, 10.0])
                self.assertEqual(calls['prefix'], 1)
                self.assertEqual(prefix_logits_to_keep, [1])
                if mode == 'reuse':
                    self.assertEqual(calls['cached'], 2)
                    self.assertEqual(calls['standard'], 0)
                elif mode == 'runtime_error':
                    self.assertEqual(calls['cached'], 1)
                    self.assertEqual(calls['standard'], 2)
                else:
                    self.assertEqual(calls['cached'], 0)
                    self.assertEqual(calls['standard'], 2)


if __name__ == '__main__':
    unittest.main()
