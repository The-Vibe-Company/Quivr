"""Deterministic unit tests for split-conformal & LTT zero-relevance calibration."""
import contextlib
import io
import json
import pathlib
import random
import tempfile
import unittest
import sys

EVAL_DIR = pathlib.Path(__file__).resolve().parent
if str(EVAL_DIR) not in sys.path:
    sys.path.insert(0, str(EVAL_DIR))

import conformal_floor as cf  # noqa: E402

EXAMPLE_DIR = EVAL_DIR / 'examples' / 'conformal'

BASE_PIPELINE = cf.PipelineSpec(
    reranker='Qwen/Qwen3-Reranker-4B',
    instruction_sha='a1b2c3d4e5f60718293a4b5c6d7e8f9012345678',
    top_k=50,
    embedder='google/embeddinggemma-2',
)


def make_record(
    qid: str,
    *,
    split: str = 'cal',
    answerable: bool = False,
    top1_margin: float | None = -1.5,
    top1_carz: float | None = None,
    n_returned: int = 50,
    pipeline: cf.PipelineSpec = BASE_PIPELINE,
) -> cf.QueryRecord:
    return cf.QueryRecord(
        query_id=qid,
        split=split,
        answerable=answerable,
        top1_margin=top1_margin,
        top1_carz=top1_carz,
        n_returned=n_returned,
        pipeline=pipeline,
    )


class SplitConformalGuaranteeTest(unittest.TestCase):
    def test_exchangeable_simulation_2000_trials_controls_fpr_for_each_alpha(self):
        """2,000 exchangeable trials per alpha: empirical no-answer FPR <= alpha + 0.01."""
        trials = 2000
        n_cal = 40
        for seed_offset, alpha in enumerate(cf.DEFAULT_ALPHAS):
            with self.subTest(distribution='continuous', alpha=alpha):
                rng = random.Random(1000 + seed_offset)
                fp_count = 0
                for _ in range(trials):
                    # Draw n_cal + 1 exchangeable scores from the same distribution.
                    draws = [rng.gauss(-1.0, 1.2) for _ in range(n_cal + 1)]
                    cal_recs = [make_record(f'c{i}', top1_margin=draws[i]) for i in range(n_cal)]
                    test_rec = make_record('test', split='eval', top1_margin=draws[-1])
                    fit = cf.fit_split_conformal(cal_recs, alpha)
                    self.assertTrue(fit['feasible'])
                    if cf.query_returns_items(test_rec, fit['abstention_logit_floor'], fit['abstention_carz_floor']):
                        fp_count += 1
                emp_fpr = fp_count / trials
                self.assertLessEqual(
                    emp_fpr,
                    alpha + 0.01,
                    f'continuous exchangeable FPR {emp_fpr:.4f} exceeded alpha+0.01={alpha + 0.01:.4f}',
                )

            with self.subTest(distribution='discrete_ties', alpha=alpha):
                rng = random.Random(2000 + seed_offset)
                fp_count = 0
                for _ in range(trials):
                    # Heavy ties on a small 5-value discrete support.
                    draws = [float(rng.choice((-2, -1, 0, 1, 2))) for _ in range(n_cal + 1)]
                    cal_recs = [make_record(f'd{i}', top1_margin=draws[i]) for i in range(n_cal)]
                    test_rec = make_record('test', split='eval', top1_margin=draws[-1])
                    fit = cf.fit_split_conformal(cal_recs, alpha)
                    self.assertTrue(fit['feasible'])
                    if cf.query_returns_items(test_rec, fit['abstention_logit_floor'], fit['abstention_carz_floor']):
                        fp_count += 1
                emp_fpr = fp_count / trials
                self.assertLessEqual(
                    emp_fpr,
                    alpha + 0.01,
                    f'tied exchangeable FPR {emp_fpr:.4f} exceeded alpha+0.01={alpha + 0.01:.4f}',
                )


class LTTJointGridTest(unittest.TestCase):
    def test_binomial_cdf_and_clopper_pearson_identities(self):
        # k=0 closed form: P(Bin(n, p) == 0) = (1 - p)^n, UCB = 1 - delta^(1/n)
        self.assertAlmostEqual(cf.binomial_cdf(0, 50, 0.1), 0.9 ** 50, places=12)
        self.assertAlmostEqual(cf.clopper_pearson_upper(0, 50, 0.05), 1.0 - (0.05 ** (1.0 / 50)), places=12)
        self.assertEqual(cf.binomial_cdf(10, 10, 0.3), 1.0)
        self.assertEqual(cf.binomial_cdf(-1, 10, 0.3), 0.0)
        self.assertEqual(cf.clopper_pearson_upper(10, 10, 0.05), 1.0)
        # Equivalence: UCB(k, n, delta) <= alpha  <=>  binomial_cdf(k, n, alpha) <= delta
        for k, n, delta in ((1, 80, 0.01), (3, 120, 0.05), (5, 200, 0.025)):
            ucb = cf.clopper_pearson_upper(k, n, delta)
            self.assertAlmostEqual(cf.binomial_cdf(k, n, ucb), delta, places=9)

    def test_ltt_returns_feasible_joint_thresholds_and_minimizes_false_abstention(self):
        rng = random.Random(77)
        cal = []
        # 80 no-answer queries: low logit, low CARZ (< 3.5) except a couple near 4.0
        for i in range(80):
            cal.append(make_record(
                f'no-{i}',
                answerable=False,
                top1_margin=rng.uniform(-3.0, -0.4),
                top1_carz=3.9 if i < 6 else rng.uniform(1.5, 3.3),
            ))
        # 80 answerable queries: 70 high-logit, 10 captionless photos rescued only by CARZ >= 5.0
        for i in range(70):
            cal.append(make_record(
                f'ans-txt-{i}',
                answerable=True,
                top1_margin=rng.uniform(0.6, 3.5),
                top1_carz=None,
            ))
        for i in range(10):
            cal.append(make_record(
                f'ans-vis-{i}',
                answerable=True,
                top1_margin=-1.5,
                top1_carz=rng.uniform(5.1, 6.2),
            ))

        res = cf.fit_ltt_grid(
            cal,
            alpha=0.1,
            delta=0.1,
            logit_grid=(-1.0, 0.0, 0.5, 1.0, 2.0),
            carz_grid=(3.5, 4.2, 5.0, 6.5),
            fwer_method='holm',
        )
        self.assertTrue(res['feasible'])
        sel = res['selected']
        self.assertTrue(sel['certified'])
        self.assertLessEqual(sel['clopper_pearson_ucb_fwer'], 0.1 + 1e-9)
        # Must reject carz_floor=3.5 (6/80 FPs -> fails Clopper-Pearson at alpha=0.1)
        # and avoid carz_floor=6.5 (which would falsely abstain the 10 captionless photos).
        self.assertIn(sel['abstention_carz_floor'], (4.2, 5.0))
        self.assertEqual(sel['cal_answerable_fa'], 0)
        self.assertEqual(sel['cal_no_answer_fp'], 0)

    def test_ltt_returns_clear_refusal_when_grid_infeasible(self):
        # All no-answer queries score high, so no grid point can certify FPR <= 0.1.
        cal = [
            make_record(f'no-{i}', answerable=False, top1_margin=2.5, top1_carz=5.5)
            for i in range(30)
        ] + [
            make_record(f'ans-{i}', answerable=True, top1_margin=3.0, top1_carz=6.0)
            for i in range(20)
        ]
        res = cf.fit_ltt_grid(
            cal,
            alpha=0.1,
            delta=0.05,
            logit_grid=(-1.0, 0.0, 1.0, 2.0),
            carz_grid=(4.2, 5.0),
        )
        self.assertFalse(res['feasible'])
        self.assertEqual(res['refusal_code'], 'infeasible_ltt_grid')
        self.assertIn('FWER', res['refusal_reason'])
        self.assertGreater(res['min_p_value'], res['fwer_threshold_min'])


class EdgeCasesAndRefusalsTest(unittest.TestCase):
    def test_small_n_exact_boundary_for_each_alpha(self):
        # Minimum n is ceil(1/alpha) - 1: 19 for 0.05, 9 for 0.1, 4 for 0.2.
        for alpha, expected_min_n in ((0.05, 19), (0.1, 9), (0.2, 4), (0.3, 3)):
            self.assertEqual(cf.min_conformal_samples(alpha), expected_min_n)

            too_few = [make_record(f'q{i}', top1_margin=-float(i)) for i in range(expected_min_n - 1)]
            refused = cf.fit_split_conformal(too_few, alpha)
            self.assertFalse(refused['feasible'])
            self.assertEqual(refused['refusal_code'], 'insufficient_samples')

            exact = [make_record(f'q{i}', top1_margin=-float(i)) for i in range(expected_min_n)]
            ok = cf.fit_split_conformal(exact, alpha)
            self.assertTrue(ok['feasible'])
            self.assertEqual(ok['order_index'], expected_min_n)

    def test_all_tied_scores_preserve_zero_fpr_under_gte_gate(self):
        cal = [make_record(f't{i}', top1_margin=0.25) for i in range(25)]
        fit = cf.fit_split_conformal(cal, 0.1)
        self.assertTrue(fit['feasible'])
        self.assertTrue(fit['has_ties_at_tau'])
        self.assertEqual(fit['order_statistic'], 0.25)
        self.assertGreater(fit['abstention_logit_floor'], 0.25)
        # Tied future no-answer query with exact score 0.25 must abstain!
        tied_test = make_record('test-tied', split='eval', top1_margin=0.25)
        self.assertFalse(
            cf.query_returns_items(tied_test, fit['abstention_logit_floor'], fit['abstention_carz_floor'])
        )
        # Strictly higher score still passes.
        higher_test = make_record('test-hi', split='eval', top1_margin=0.26)
        self.assertTrue(
            cf.query_returns_items(higher_test, fit['abstention_logit_floor'], fit['abstention_carz_floor'])
        )

    def test_mixed_pipeline_hashes_refused_for_every_pipeline_field(self):
        variants = (
            cf.PipelineSpec(
                reranker='Qwen/Qwen3-Reranker-0.6B',
                instruction_sha=BASE_PIPELINE.instruction_sha,
                top_k=BASE_PIPELINE.top_k,
                embedder=BASE_PIPELINE.embedder,
            ),
            cf.PipelineSpec(
                reranker=BASE_PIPELINE.reranker,
                instruction_sha='ffffffffffffffffffffffffffffffffffffffff',
                top_k=BASE_PIPELINE.top_k,
                embedder=BASE_PIPELINE.embedder,
            ),
            cf.PipelineSpec(
                reranker=BASE_PIPELINE.reranker,
                instruction_sha=BASE_PIPELINE.instruction_sha,
                top_k=30,
                embedder=BASE_PIPELINE.embedder,
            ),
            cf.PipelineSpec(
                reranker=BASE_PIPELINE.reranker,
                instruction_sha=BASE_PIPELINE.instruction_sha,
                top_k=BASE_PIPELINE.top_k,
                embedder='other/embedder-v1',
            ),
        )
        for idx, alt_pipe in enumerate(variants):
            with self.subTest(variant=idx):
                records = [
                    make_record('q1', pipeline=BASE_PIPELINE),
                    make_record('q2', pipeline=alt_pipe),
                ]
                with self.assertRaises(cf.CalibrationRefusal) as ctx:
                    cf.calibrate(records)
                self.assertEqual(ctx.exception.code, 'mixed_pipeline_hash')
                self.assertEqual(len(ctx.exception.details['distinct_hashes']), 2)

    def test_unscored_and_empty_records_and_plugin_bounds_refusal(self):
        # n_returned=0 always abstains; top1_margin=None with n_returned>0 cannot abstain via logit floor.
        empty_rec = make_record('empty', top1_margin=None, n_returned=0)
        self.assertFalse(cf.query_returns_items(empty_rec, -10.0, 4.2))
        unscored_rec = make_record('unscored', top1_margin=None, n_returned=10)
        self.assertTrue(cf.query_returns_items(unscored_rec, 29.0, 19.0))

        # Too many unscored no-answer queries causes out_of_plugin_bounds refusal.
        bad_cal = [make_record(f'u{i}', top1_margin=None, n_returned=10) for i in range(15)]
        res = cf.fit_split_conformal(bad_cal, 0.1)
        self.assertFalse(res['feasible'])
        self.assertEqual(res['refusal_code'], 'out_of_plugin_bounds')

        # Non-finite values rejected at parse boundary.
        with self.assertRaises(ValueError):
            make_record('nan', top1_margin=float('nan'))


class EvalRunReaderAndCLITest(unittest.TestCase):
    def test_reads_scripts_eval_run_output_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            run_dir = pathlib.Path(tmp)
            report = {
                'run': {'instruction_sha': 'abc123def456', 'embedder': 'google/embeddinggemma-2'},
                'sets': {
                    'scifact': {
                        'systems': {
                            'hybrid/newsroom.retrieve/deep': {
                                'profile': 'newsroom.retrieve/deep',
                                'scored_limit': 50,
                                'reranker': {'model': 'Qwen/Qwen3-Reranker-4B', 'k': 50},
                                'mean': {'ndcg@10': 0.72},
                                'per_query': {'ndcg@10': {'q1': 0.8, 'q2': 0.0}},
                            }
                        }
                    }
                },
            }
            (run_dir / 'report.json').write_text(json.dumps(report), encoding='utf-8')
            (run_dir / 'qrels.tsv').write_text(
                'query-id\tcorpus-id\tscore\nq1\td1\t2\nq2\td2\t0\n',
                encoding='utf-8',
            )
            responses = [
                {'query_id': 'q1', 'items': [{'record_id': 'd1', 'rerank_score': 2.4}]},
                {'query_id': 'q2', 'items': [{'record_id': 'd2', 'rerank_score': -1.9, 'visual_carz': 2.1}]},
            ]
            (run_dir / 'responses.jsonl').write_text(
                '\n'.join(json.dumps(r) for r in responses) + '\n',
                encoding='utf-8',
            )

            records = cf.load_eval_run_records(run_dir)
            self.assertEqual(len(records), 2)
            by_id = {r.query_id: r for r in records}
            self.assertTrue(by_id['q1'].answerable)
            self.assertAlmostEqual(by_id['q1'].top1_margin, 2.4)
            self.assertFalse(by_id['q2'].answerable)
            self.assertAlmostEqual(by_id['q2'].top1_margin, -1.9)
            self.assertAlmostEqual(by_id['q2'].top1_carz, 2.1)
            self.assertEqual(by_id['q1'].pipeline.embedder, 'google/embeddinggemma-2')
            self.assertEqual(by_id['q1'].pipeline_hash, by_id['q2'].pipeline_hash)

    def test_cli_smoke_on_example_fixture_and_refusal_exit_code(self):
        sample_path = EXAMPLE_DIR / 'calibration_sample.jsonl'
        self.assertTrue(sample_path.is_file())
        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / 'out'
            code = cf.main([
                '--input', str(sample_path),
                '--alphas', '0.05,0.1,0.2',
                '--target-alpha', '0.1',
                '--delta', '0.1',
                '--out-dir', str(out_dir),
            ])
            self.assertEqual(code, 0)

            cfg = json.loads((out_dir / 'newsroom_config.json').read_text(encoding='utf-8'))
            self.assertEqual(
                set(cfg),
                {'abstention_logit_floor', 'abstention_carz_floor', 'relevance_cutoff_min_keep'},
            )
            self.assertGreaterEqual(cfg['abstention_logit_floor'], cf.LOGIT_FLOOR_MIN)
            self.assertLessEqual(cfg['abstention_logit_floor'], cf.LOGIT_FLOOR_MAX)
            self.assertGreaterEqual(cfg['abstention_carz_floor'], cf.CARZ_FLOOR_MIN)
            self.assertLessEqual(cfg['abstention_carz_floor'], cf.CARZ_FLOOR_MAX)
            self.assertEqual(cfg['relevance_cutoff_min_keep'], 0)

            cal_json = json.loads((out_dir / 'calibration.json').read_text(encoding='utf-8'))
            self.assertTrue(cal_json['feasible'])
            self.assertEqual(len(cal_json['pipeline_hash']), 64)
            he = cal_json['heldout_evaluation']
            self.assertGreaterEqual(he['no_answer_abstention_rate'], 0.8)
            self.assertLessEqual(he['answerable_false_abstention_rate'], 0.03)

            report_md = (out_dir / 'report.md').read_text(encoding='utf-8')
            self.assertIn(cal_json['pipeline_hash'], report_md)
            self.assertIn('Held-out empirical No-Answer FPR', report_md)

            # Mixed hash JSONL exits with code 2 (refusal).
            mixed_path = pathlib.Path(tmp) / 'mixed.jsonl'
            lines = sample_path.read_text(encoding='utf-8').splitlines()[:4]
            row0 = json.loads(lines[0])
            row1 = json.loads(lines[1])
            row1['pipeline']['top_k'] = 25
            mixed_path.write_text(json.dumps(row0) + '\n' + json.dumps(row1) + '\n', encoding='utf-8')
            err_buf = io.StringIO()
            with contextlib.redirect_stderr(err_buf):
                refusal_code = cf.main(['--input', str(mixed_path)])
            self.assertEqual(refusal_code, 2)
            self.assertIn('mixed_pipeline_hash', err_buf.getvalue())


if __name__ == '__main__':
    unittest.main()
