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
    def test_mandatory_embeddinggemma_invariant_cascade_name_and_endpoint_validation(self):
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

        for bad_name in ('', '../escape', 'a/b', 'a\\b', '..', '.', 'has space'):
            with self.subTest(bad_name=bad_name), self.assertRaisesRegex(ValueError, 'candidate name'):
                ps.SweepCandidate(name=bad_name, rerank_model='Qwen/Qwen3-Reranker-0.6B')

        for bad_url in (
            'ftp://reranker.example.org/rerank',
            'file:///etc/passwd',
            'https://user:secret@reranker.example.org/rerank',
            'https://reranker.example.org/rerank#frag',
            'https://reranker.example.org/rerank with space',
        ):
            with self.subTest(bad_url=bad_url), self.assertRaisesRegex(ValueError, 'rerank_endpoint'):
                ps.SweepCandidate(name='valid-name', rerank_model='Qwen/Qwen3-Reranker-0.6B',
                                  rerank_endpoint=bad_url)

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
            self.assertEqual(cmd[cmd.index('--sets') + 1], 'miracl-fr')
            self.assertEqual(cmd[cmd.index('--corpus-id') + 1], 'c-miracl')
            self.assertEqual(cmd[cmd.index('--corpus-state') + 1], str(state_dir / 'miracl-fr.json'))
            self.assertEqual(cmd[cmd.index('--profiles') + 1], ps.DEFAULT_PROFILE)

        with self.assertRaisesRegex(ValueError, 'unknown set'):
            ps.resolve_corpus_reuse(('miracl-fr',), corpus_ids=['other=c-1'])

    def test_live_execution_applies_candidate_settings_and_rejects_unapplied_shared_profiles(self):
        candidates = [
            ps.SweepCandidate(name='cand-a', rerank_model='Qwen/Qwen3-Reranker-0.6B',
                              rerank_top_k=30, rerank_max_doc_chars=1200, adaptive_cascade=True,
                              rerank_endpoint='https://reranker.example.org/rerank'),
            ps.SweepCandidate(name='cand-b', rerank_model='BAAI/bge-reranker-v2-m3',
                              rerank_top_k=20, rerank_max_doc_chars=800, adaptive_cascade=False),
        ]
        # Shared profile on --api-url with no apply hook must fail closed up front.
        with self.assertRaisesRegex(ValueError, 'apply-config-cmd'):
            ps.validate_live_execution(candidates, api_url='http://127.0.0.1:8080')

        # Distinct pre-registered profiles on --api-url are accepted without an apply hook.
        distinct = [
            ps.SweepCandidate(name='cand-a', rerank_model='Qwen/Qwen3-Reranker-0.6B', profile='newsroom.retrieve/a'),
            ps.SweepCandidate(name='cand-b', rerank_model='BAAI/bge-reranker-v2-m3', profile='newsroom.retrieve/b'),
        ]
        ps.validate_live_execution(distinct, api_url='http://127.0.0.1:8080')

        # With --apply-config-cmd / configure_candidate, live --api-url invokes the apply hook
        # with candidate_config.json before running scripts/eval/run.py once per candidate.
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            applied = []
            invoked_cmds = []

            def fake_subproc(cmd, **kwargs):
                invoked_cmds.append(cmd)
                out_dir = pathlib.Path(cmd[cmd.index('--out') + 1])
                set_name = cmd[cmd.index('--sets') + 1]
                (out_dir / 'report.json').write_text(json.dumps(make_run_report(
                    set_name, ndcg=0.70, p50_ms=120.0, p95_ms=220.0, hydrate_p50_ms=4.0,
                )))

            def apply_hook(candidate, set_name, config_path):
                payload = json.loads(pathlib.Path(config_path).read_text())
                applied.append((candidate.name, set_name, payload['retrieval_config']))

            ps.validate_live_execution(candidates, api_url='http://127.0.0.1:8080',
                                       configure_candidate=apply_hook)
            runner = ps.make_run_py_runner(
                api_url='http://127.0.0.1:8080',
                cache_dir=root / 'cache',
                configure_candidate=apply_hook,
            )
            reuse = ps.resolve_corpus_reuse(('miracl-fr', 'scifact'), default_state_dir=root / 'states')
            with mock.patch.object(ps.subprocess, 'run', side_effect=fake_subproc):
                summary = ps.run_sweep(candidates, ('miracl-fr', 'scifact'), runner,
                                       corpus_reuse=reuse, out_dir=root / 'out')

            self.assertEqual(len(applied), 2)
            self.assertEqual(applied[0][0], 'cand-a')
            self.assertEqual(applied[0][2]['rerank_top_k'], 30)
            self.assertTrue(applied[0][2]['adaptive_cascade'])
            self.assertEqual(applied[0][2]['rerank_endpoint'], 'https://reranker.example.org/rerank')
            self.assertEqual(applied[1][0], 'cand-b')
            self.assertEqual(applied[1][2]['rerank_model'], 'BAAI/bge-reranker-v2-m3')
            self.assertEqual(len(invoked_cmds), 4)
            self.assertEqual(summary['recommended'], 'cand-a')

        # Local --retrieval-config mode writes a run.py retrieval pin carrying candidate settings,
        # and rejects --corpus-id / --corpus-state up front because run.py only supports corpus reuse with --api-url.
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            manifest = root / 'quivr-plugin.yaml'
            manifest.write_text('id: newsroom.retrieve\n')
            pin_spec = {'manifest': str(manifest), 'endpoint': 'http://127.0.0.1:9001',
                        'secret_names': ['RERANKER_API_KEY']}

            for bad_reuse in (
                ps.resolve_corpus_reuse(('scifact',), corpus_ids=['c-1']),
                ps.resolve_corpus_reuse(('scifact',), default_state_dir=root / 'states'),
            ):
                with self.assertRaisesRegex(ValueError, 'require --api-url'):
                    ps.validate_live_execution(candidates, retrieval_pin=pin_spec, corpus_reuse=bad_reuse)
                with self.assertRaisesRegex(ValueError, 'require --api-url'):
                    ps.build_eval_run_command(
                        candidates[0], 'scifact', bad_reuse['scifact'],
                        retrieval_config_path=root / 'pin.json',
                        out_dir=root / 'out', cache_dir=root / 'cache',
                    )

            local_reuse = ps.resolve_corpus_reuse(('scifact',))
            ps.validate_live_execution(candidates, retrieval_pin=pin_spec, corpus_reuse=local_reuse)
            captured_pins = []

            def fake_local_subproc(cmd, **kwargs):
                self.assertNotIn('--corpus-id', cmd)
                self.assertNotIn('--corpus-state', cmd)
                pin_path = pathlib.Path(cmd[cmd.index('--retrieval-config') + 1])
                captured_pins.append(json.loads(pin_path.read_text()))
                out_dir = pathlib.Path(cmd[cmd.index('--out') + 1])
                set_name = cmd[cmd.index('--sets') + 1]
                (out_dir / 'report.json').write_text(json.dumps(make_run_report(
                    set_name, ndcg=0.70, p50_ms=120.0, p95_ms=220.0, hydrate_p50_ms=4.0,
                )))

            runner = ps.make_run_py_runner(retrieval_pin=pin_spec, cache_dir=root / 'cache')
            with mock.patch.object(ps.subprocess, 'run', side_effect=fake_local_subproc):
                ps.run_sweep(candidates, ('scifact',), runner, corpus_reuse=local_reuse, out_dir=root / 'out')

            self.assertEqual(len(captured_pins), 2)
            self.assertEqual(captured_pins[0]['configuration']['rerank_top_k'], 30)
            self.assertEqual(captured_pins[0]['secret_names'], ['RERANKER_API_KEY'])
            self.assertEqual(captured_pins[1]['configuration']['rerank_model'], 'BAAI/bge-reranker-v2-m3')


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

    def test_gate_enforces_worst_set_latency_and_zero_query_failures(self):
        cand = ps.SweepCandidate(name='one-slow-set', rerank_model='Qwen/Qwen3-Reranker-0.6B')
        # Mean p95 = 280 < 400 and mean hydrate = 6.25 < 10, but mldr-fr exceeds both limits!
        slow_set_record = ps.aggregate_candidate(
            cand,
            [
                ps.SetMeasurement('miracl-fr', 0.70, 120.0, 210.0, 4.0, failures=0),
                ps.SetMeasurement('mldr-fr', 0.70, 250.0, 430.0, 11.0, failures=0),
                ps.SetMeasurement('xpqa-fr', 0.70, 130.0, 240.0, 5.0, failures=0),
                ps.SetMeasurement('scifact', 0.70, 110.0, 240.0, 5.0, failures=0),
            ],
            ps.DEFAULT_SETS,
        )
        self.assertTrue(slow_set_record['complete'])
        self.assertLess(slow_set_record['p95_ms'], 400.0)
        self.assertLess(slow_set_record['hydrate_p50_ms'], 10.0)
        gate = ps.evaluate_gate(slow_set_record, champion_ndcg=0.70)
        self.assertEqual(gate['decision'], 'discard')
        self.assertFalse(gate['latency_ok'])
        self.assertFalse(gate['hydrate_ok'])

        # Any nonzero query failure marks candidate incomplete and discards it.
        failed_record = ps.aggregate_candidate(
            cand,
            [
                ps.SetMeasurement('miracl-fr', 0.72, 100.0, 180.0, 4.0, failures=1),
                ps.SetMeasurement('scifact', 0.72, 100.0, 180.0, 4.0, failures=0),
            ],
            ('miracl-fr', 'scifact'),
        )
        self.assertFalse(failed_record['complete'])
        self.assertEqual(ps.compute_pareto_frontier([failed_record]), [])
        failed_gate = ps.evaluate_gate(failed_record, champion_ndcg=0.70)
        self.assertEqual(failed_gate['decision'], 'discard')
        self.assertIn('query_failures (1)', failed_gate['reasons'])

    def test_incomplete_or_nan_metrics_and_invalid_champion_fail_fast(self):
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

        # Unknown champion name or invalid champion_ndcg must raise BEFORE any runner call.
        runner = mock.Mock()
        reuse = ps.resolve_corpus_reuse(('miracl-fr',))
        with self.assertRaisesRegex(ValueError, 'unknown champion'):
            ps.run_sweep([cand], ('miracl-fr',), runner, corpus_reuse=reuse, champion_name='does-not-exist')
        for bad_ndcg in (0.0, -0.5, 1.01, float('nan'), float('inf')):
            with self.subTest(bad_ndcg=bad_ndcg), self.assertRaisesRegex(ValueError, 'champion_ndcg'):
                ps.run_sweep([cand], ('miracl-fr',), runner, corpus_reuse=reuse, champion_ndcg=bad_ndcg)
        runner.assert_not_called()

    def test_cli_dry_run_works_in_ci_and_validates_embedder_and_champion_up_front(self):
        output = io.StringIO()
        with mock.patch.dict('os.environ', {'CI': 'true'}), contextlib.redirect_stdout(output):
            plan = ps.main(['--dry-run', '--sets', 'miracl-fr,scifact'])
        parsed = json.loads(output.getvalue())
        self.assertEqual(parsed['embedder'], 'google/embeddinggemma-2')
        self.assertEqual(parsed['sets'], ['miracl-fr', 'scifact'])
        self.assertEqual(len(parsed['candidates']), len(plan['candidates']))

        with self.assertRaisesRegex(ValueError, 'google/embeddinggemma-2'):
            ps.main(['--dry-run', '--embedder', 'cohere/embed-v4'])
        with self.assertRaisesRegex(ValueError, 'champion_ndcg'):
            ps.main(['--dry-run', '--champion-ndcg', 'nan'])
        with self.assertRaisesRegex(ValueError, 'unknown champion'):
            ps.main(['--dry-run', '--champion', 'nonexistent'])


if __name__ == '__main__':
    unittest.main()
