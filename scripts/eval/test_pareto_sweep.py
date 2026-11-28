"""Deterministic unit tests for the Autoresearch Pareto quality-vs-latency sweep harness."""
import contextlib
import io
import json
import pathlib
import sys
import tempfile
import unittest
from unittest import mock

EVAL_DIR = pathlib.Path(__file__).resolve().parent
if str(EVAL_DIR) not in sys.path:
    sys.path.insert(0, str(EVAL_DIR))

import pareto_sweep as ps


def make_run_report(set_name, *, ndcg, p50_ms, p95_ms, hydrate_p50_ms,
                    profile=ps.DEFAULT_PROFILE, corpus_id='corpus-gemma-1', failures=0):
    """Build a minimal scripts/eval/run.py report.json payload."""
    return {
        'status': 'completed',
        'sets': {
            set_name: {
                'corpus_id': corpus_id,
                'systems': {
                    f'hybrid/{profile}': {
                        'profile': profile,
                        'scored_limit': 10,
                        'mean': {'ndcg@10': ndcg, 'recall@10': ndcg + 0.05, 'mrr@10': ndcg - 0.02},
                        'latency_ms': {'p50': p50_ms + 25.0, 'p95': p95_ms + 40.0, 'max': p95_ms + 90.0},
                        'time_by_limit': {
                            '10': {
                                'searches': 100,
                                'failures': failures,
                                'client_ms': {'p50': p50_ms, 'p95': p95_ms},
                                'elapsed_ms': {'p50': p50_ms - 5.0, 'p95': p95_ms - 5.0},
                                'hydration_ms': {'p50': hydrate_p50_ms, 'p95': hydrate_p50_ms * 1.8},
                            },
                        },
                        'failures': failures,
                    },
                },
            },
        },
    }


class CandidateAndEmbedderTest(unittest.TestCase):
    def test_mandatory_embeddinggemma_invariant_and_cascade_validation(self):
        with self.assertRaisesRegex(ValueError, 'google/embeddinggemma-2'):
            ps.SweepCandidate(name='bad-embed', rerank_model='Qwen/Qwen3-Reranker-0.6B',
                              embedder='intfloat/multilingual-e5-large')

        with self.assertRaisesRegex(ValueError, 'medium cascade thresholds'):
            ps.SweepCandidate(
                name='inverted-cascade',
                rerank_model='Qwen/Qwen3-Reranker-0.6B',
                adaptive_cascade=True,
                cascade_jaccard_threshold=0.40,
                cascade_medium_jaccard_threshold=0.60,
            )

        candidate = ps.SweepCandidate(
            name='qwen-fast-cascade',
            rerank_model='Qwen/Qwen3-Reranker-0.6B',
            rerank_top_k=30,
            rerank_max_doc_chars=1200,
            adaptive_cascade=True,
            cascade_medium_top_k=16,
            cascade_medium_max_doc_chars=800,
            rerank_endpoint='https://reranker.example.org/rerank',
        )
        cfg = candidate.to_retrieval_config()
        self.assertEqual(cfg['rerank_model'], 'Qwen/Qwen3-Reranker-0.6B')
        self.assertEqual(cfg['rerank_top_k'], 30)
        self.assertEqual(cfg['rerank_max_doc_chars'], 1200)
        self.assertTrue(cfg['adaptive_cascade'])
        self.assertEqual(cfg['cascade_medium_top_k'], 16)
        self.assertEqual(cfg['cascade_medium_max_doc_chars'], 800)
        self.assertEqual(cfg['rerank_endpoint'], 'https://reranker.example.org/rerank')

    def test_default_candidates_cover_fast_multilingual_rerankers_and_embedder(self):
        candidates = ps.default_candidates()
        models = {candidate.rerank_model for candidate in candidates}
        self.assertTrue({'Qwen/Qwen3-Reranker-4B', 'Qwen/Qwen3-Reranker-0.6B', 'BAAI/bge-reranker-v2-m3'} <= models)
        self.assertTrue(all(candidate.embedder == 'google/embeddinggemma-2' for candidate in candidates))
        self.assertTrue(any(candidate.adaptive_cascade for candidate in candidates))


class CorpusReuseAndRunInterfaceTest(unittest.TestCase):
    def test_corpus_reuse_maps_all_four_eval_sets_and_builds_run_py_commands(self):
        with tempfile.TemporaryDirectory() as tmp:
            state_dir = pathlib.Path(tmp) / 'states'
            reuse = ps.resolve_corpus_reuse(
                ps.DEFAULT_SETS,
                corpus_ids=['miracl-fr=c-miracl,scifact=c-scifact'],
                corpus_states=[str(state_dir)],
            )
            self.assertEqual(set(reuse), {'miracl-fr', 'mldr-fr', 'xpqa-fr', 'scifact'})
            self.assertEqual(reuse['miracl-fr']['corpus_id'], 'c-miracl')
            self.assertIsNone(reuse['mldr-fr']['corpus_id'])
            self.assertEqual(reuse['mldr-fr']['corpus_state'], state_dir / 'mldr-fr.json')

            cand = ps.default_candidates()[0]
            cmd = ps.build_eval_run_command(
                cand, 'miracl-fr', reuse['miracl-fr'],
                api_url='http://127.0.0.1:8080',
                out_dir=pathlib.Path(tmp) / 'out',
                cache_dir=pathlib.Path(tmp) / 'cache',
            )
            self.assertIn('--sets', cmd)
            self.assertEqual(cmd[cmd.index('--sets') + 1], 'miracl-fr')
            self.assertEqual(cmd[cmd.index('--corpus-id') + 1], 'c-miracl')
            self.assertEqual(cmd[cmd.index('--corpus-state') + 1], str(state_dir / 'miracl-fr.json'))
            self.assertEqual(cmd[cmd.index('--profiles') + 1], ps.DEFAULT_PROFILE)

        with self.assertRaisesRegex(ValueError, 'unknown set'):
            ps.resolve_corpus_reuse(('miracl-fr',), corpus_ids=['other=c-1'])


class ParetoFrontierAndGateTest(unittest.TestCase):
    def test_sweep_reuses_single_corpus_per_set_computes_pareto_gate_and_writes_outputs(self):
        candidates = [
            ps.SweepCandidate(name='champion-4b', rerank_model='Qwen/Qwen3-Reranker-4B',
                              rerank_top_k=50, rerank_max_doc_chars=2000, adaptive_cascade=False),
            ps.SweepCandidate(name='qwen-0.6b-pareto-keep', rerank_model='Qwen/Qwen3-Reranker-0.6B',
                              rerank_top_k=30, rerank_max_doc_chars=1200, adaptive_cascade=True),
            ps.SweepCandidate(name='bge-m3-fast-keep', rerank_model='BAAI/bge-reranker-v2-m3',
                              rerank_top_k=30, rerank_max_doc_chars=1000, adaptive_cascade=True),
            ps.SweepCandidate(name='dominated-slow', rerank_model='BAAI/bge-reranker-v2-m3',
                              rerank_top_k=50, rerank_max_doc_chars=2000, adaptive_cascade=False),
            ps.SweepCandidate(name='hydrate-regression', rerank_model='Qwen/Qwen3-Reranker-0.6B',
                              rerank_top_k=20, rerank_max_doc_chars=800, adaptive_cascade=True),
            ps.SweepCandidate(name='quality-drop', rerank_model='BAAI/bge-reranker-base',
                              rerank_top_k=20, rerank_max_doc_chars=800, adaptive_cascade=True),
        ]
        # Metrics chosen to exercise every Pareto + keep/discard gate branch across all 4 sets.
        # Champion mean nDCG@10 = 0.7000 (0.99 * champion = 0.6930), p95 = 620 ms (>= 400 -> discard).
        # qwen-0.6b-pareto-keep: nDCG = 0.6960 (>= 0.6930), p95 = 310 ms (< 400), hydrate = 5.5 ms (< 10) -> keep, Pareto.
        # bge-m3-fast-keep: nDCG = 0.6930 (exact 0.99x boundary!), p95 = 240 ms, hydrate = 4.8 ms -> keep, Pareto, recommended!
        # dominated-slow: nDCG = 0.6940, p95 = 350 ms (strictly dominated by qwen-0.6b-pareto-keep: 0.6960 @ 310ms) -> keep, NOT Pareto.
        # hydrate-regression: nDCG = 0.6950, p95 = 260 ms, hydrate = 10.0 ms (not < 10 -> discard), Pareto!
        # quality-drop: nDCG = 0.6600 (< 0.6930 -> discard), p95 = 180 ms, hydrate = 4.0 ms -> Pareto (fastest), discard.
        metrics = {
            'champion-4b': (0.7000, 410.0, 620.0, 6.0),
            'qwen-0.6b-pareto-keep': (0.6960, 190.0, 310.0, 5.5),
            'bge-m3-fast-keep': (0.6930, 150.0, 240.0, 4.8),
            'dominated-slow': (0.6940, 220.0, 350.0, 6.2),
            'hydrate-regression': (0.6950, 160.0, 260.0, 10.0),
            'quality-drop': (0.6600, 110.0, 180.0, 4.0),
        }
        seen_state_paths = {set_name: set() for set_name in ps.DEFAULT_SETS}
        seen_corpus_ids = {set_name: [] for set_name in ps.DEFAULT_SETS}

        def fake_runner(candidate, set_name, reuse, _run_dir):
            seen_state_paths[set_name].add(reuse['corpus_state'])
            seen_corpus_ids[set_name].append(reuse['corpus_id'])
            ndcg, p50, p95, hydrate = metrics[candidate.name]
            return make_run_report(
                set_name, ndcg=ndcg, p50_ms=p50, p95_ms=p95, hydrate_p50_ms=hydrate,
                corpus_id=f'gemma-{set_name}',
            )

        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / 'pareto-out'
            reuse = ps.resolve_corpus_reuse(ps.DEFAULT_SETS, default_state_dir=out_dir / 'corpus-state')
            summary = ps.run_sweep(
                candidates, ps.DEFAULT_SETS, fake_runner,
                corpus_reuse=reuse, champion_name='champion-4b', out_dir=out_dir,
            )

            # Single corpus state path reused across all 6 candidates for each eval set,
            # and discovered corpus_id propagated from candidate 1 to candidates 2..6.
            for set_name in ps.DEFAULT_SETS:
                self.assertEqual(len(seen_state_paths[set_name]), 1)
                self.assertIsNone(seen_corpus_ids[set_name][0])
                self.assertEqual(seen_corpus_ids[set_name][1:], [f'gemma-{set_name}'] * (len(candidates) - 1))

            self.assertEqual(summary['embedder'], 'google/embeddinggemma-2')
            self.assertEqual(
                summary['pareto_frontier'],
                ['quality-drop', 'bge-m3-fast-keep', 'hydrate-regression', 'qwen-0.6b-pareto-keep', 'champion-4b'],
            )
            self.assertEqual(
                summary['kept_candidates'],
                ['bge-m3-fast-keep', 'qwen-0.6b-pareto-keep', 'dominated-slow'],
            )
            self.assertEqual(summary['recommended'], 'bge-m3-fast-keep')

            by_name = {row['name']: row for row in summary['candidates']}
            self.assertFalse(by_name['dominated-slow']['pareto_optimal'])
            self.assertEqual(by_name['champion-4b']['gate']['decision'], 'discard')
            self.assertFalse(by_name['champion-4b']['gate']['latency_ok'])
            self.assertEqual(by_name['hydrate-regression']['gate']['decision'], 'discard')
            self.assertFalse(by_name['hydrate-regression']['gate']['hydrate_ok'])
            self.assertEqual(by_name['quality-drop']['gate']['decision'], 'discard')
            self.assertFalse(by_name['quality-drop']['gate']['quality_ok'])
            self.assertEqual(by_name['bge-m3-fast-keep']['gate']['decision'], 'keep')

            json_out = json.loads((out_dir / 'pareto_summary.json').read_text())
            self.assertEqual(json_out['recommended'], 'bge-m3-fast-keep')
            md_out = (out_dir / 'pareto_summary.md').read_text()
            for token in (
                'google/embeddinggemma-2',
                'Pareto-optimal frontier',
                '`bge-m3-fast-keep`',
                '`miracl-fr`',
                '`mldr-fr`',
                '`xpqa-fr`',
                '`scifact`',
                '**keep**',
                '**discard**',
            ):
                self.assertIn(token, md_out)

    def test_incomplete_or_nan_metrics_fail_closed(self):
        cand = ps.SweepCandidate(name='broken', rerank_model='Qwen/Qwen3-Reranker-0.6B')
        incomplete = ps.aggregate_candidate(
            cand,
            [ps.SetMeasurement('miracl-fr', float('nan'), 100.0, 200.0, 4.0)],
            ('miracl-fr', 'scifact'),
        )
        self.assertFalse(incomplete['complete'])
        gate = ps.evaluate_gate(incomplete, champion_ndcg=0.70)
        self.assertEqual(gate['decision'], 'discard')
        self.assertEqual(gate['reasons'], ['incomplete_metrics'])
        self.assertEqual(ps.compute_pareto_frontier([incomplete]), [])

    def test_cli_dry_run_works_in_ci_and_rejects_non_gemma_embedder(self):
        output = io.StringIO()
        with mock.patch.dict('os.environ', {'CI': 'true'}), contextlib.redirect_stdout(output):
            plan = ps.main(['--dry-run', '--sets', 'miracl-fr,scifact'])
        parsed = json.loads(output.getvalue())
        self.assertEqual(parsed['embedder'], 'google/embeddinggemma-2')
        self.assertEqual(parsed['sets'], ['miracl-fr', 'scifact'])
        self.assertEqual(len(parsed['candidates']), len(plan['candidates']))

        with self.assertRaisesRegex(ValueError, 'google/embeddinggemma-2'):
            ps.main(['--dry-run', '--embedder', 'cohere/embed-v4'])


if __name__ == '__main__':
    unittest.main()
