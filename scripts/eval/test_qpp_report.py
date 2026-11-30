"""Deterministic unit tests for QPP diagnostic and campaign ledger TSV output."""
import csv
import io
import json
import math
import pathlib
import random
import sys
import tempfile
import unittest

EVAL_DIR = pathlib.Path(__file__).resolve().parent
if str(EVAL_DIR) not in sys.path:
    sys.path.insert(0, str(EVAL_DIR))

import conformal_floor as cf  # noqa: E402
import qpp_report as qr  # noqa: E402

EXAMPLE_DIR = EVAL_DIR / 'examples' / 'conformal'


class QPPFeatureExtractorsTest(unittest.TestCase):
    def test_dist_shape_qpp_matches_newsroom_retrieve_scoring_go(self):
        # n < 6 -> 0.0
        self.assertEqual(qr.dist_shape_qpp([0.9, 0.8, 0.7, 0.6, 0.5]), 0.0)
        # Constant scores -> 0.0
        self.assertEqual(qr.dist_shape_qpp([0.5] * 30), 0.0)
        # Known 30-element distribution: top 5 are 1.0, remaining 25 are 0.2
        scores = [1.0] * 5 + [0.2] * 25
        mean = (5 * 1.0 + 25 * 0.2) / 30.0
        std = math.sqrt((5 * (1.0 - mean) ** 2 + 25 * (0.2 - mean) ** 2) / 30.0)
        expected = (1.0 - 0.2) / (std + 1e-9)
        self.assertAlmostEqual(qr.dist_shape_qpp(scores), expected, places=12)

    def test_dense_lex_jaccard10_and_stage1_top_margin(self):
        dense = [f'd{i}' for i in range(12)]
        lex = ['d0', 'd1', 'd2', 'l3', 'l4', 'l5', 'l6', 'l7', 'l8', 'l9', 'd10']
        # Only top-10 of each are compared: 3 overlap, union = 17
        self.assertAlmostEqual(qr.dense_lex_jaccard10(dense, lex), 3.0 / 17.0, places=12)
        self.assertEqual(qr.dense_lex_jaccard10([], lex), 0.0)

        self.assertAlmostEqual(qr.stage1_top_margin([0.8, 0.7, 0.6, 0.4]), (0.8 - 0.4) / 0.8, places=12)
        self.assertEqual(qr.stage1_top_margin([0.5]), 0.0)
        self.assertEqual(qr.stage1_top_margin([-0.2, -0.5]), 0.0)

    def test_vlm_text_disagreement_present_computed_and_absent(self):
        self.assertAlmostEqual(
            qr.compute_vlm_text_disagreement({'vlm_text_disagreement': 0.42}),
            0.42,
        )
        # Computed from rankings: 2/10 overlap -> union=18 -> 1 - 2/18 = 16/18
        vlm_r = ['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j']
        txt_r = ['a', 'b', 'x1', 'x2', 'x3', 'x4', 'x5', 'x6', 'x7', 'x8']
        self.assertAlmostEqual(
            qr.compute_vlm_text_disagreement({'vlm_ranking': vlm_r, 'text_ranking': txt_r}),
            1.0 - 2.0 / 18.0,
            places=12,
        )
        # Computed from VLM/text margin difference
        self.assertAlmostEqual(
            qr.compute_vlm_text_disagreement({'vlm_top1_margin': 2.5, 'text_top1_margin': -0.5}),
            3.0,
        )
        # Absent when no multimodal signals present
        self.assertIsNone(qr.compute_vlm_text_disagreement({'query_id': 'q1'}))


class QPPStatisticsTest(unittest.TestCase):
    def test_kendall_tau_b_exact_values_and_ties(self):
        # Strictly concordant
        pos = qr.kendall_tau_b([1, 2, 3, 4, 5], [10, 20, 30, 40, 50])
        self.assertAlmostEqual(pos['tau'], 1.0, places=12)
        self.assertLess(pos['p_value'], 0.05)

        # Strictly discordant
        neg = qr.kendall_tau_b([1, 2, 3, 4, 5], [50, 40, 30, 20, 10])
        self.assertAlmostEqual(neg['tau'], -1.0, places=12)

        # Exact tie-adjusted tau-b: xs=[1, 1, 2, 3], ys=[1, 2, 2, 3]
        # Pairs (i<j):
        # (0,1): dx=0, dy=-1 -> T_x
        # (0,2): dx=-1, dy=-1 -> C
        # (0,3): dx=-2, dy=-2 -> C
        # (1,2): dx=-1, dy=0 -> T_y
        # (1,3): dx=-2, dy=-1 -> C
        # (2,3): dx=-1, dy=-1 -> C
        # C=4, D=0, T_x=1, T_y=1 => tau_b = 4 / sqrt(5 * 5) = 0.8
        tied = qr.kendall_tau_b([1, 1, 2, 3], [1, 2, 2, 3])
        self.assertAlmostEqual(tied['tau'], 0.8, places=12)

        # Constant vector -> undefined tau
        const = qr.kendall_tau_b([1, 1, 1, 1], [1, 2, 3, 4])
        self.assertIsNone(const['tau'])
        self.assertIsNone(const['p_value'])

    def test_auroc_exact_separation_ties_and_single_class(self):
        self.assertAlmostEqual(qr.auroc_score([0.1, 0.2, 0.8, 0.9], [False, False, True, True]), 1.0)
        self.assertAlmostEqual(qr.auroc_score([0.9, 0.8, 0.2, 0.1], [False, False, True, True]), 0.0)
        self.assertAlmostEqual(qr.auroc_score([0.5, 0.5, 0.5, 0.5], [False, True, False, True]), 0.5)
        self.assertIsNone(qr.auroc_score([0.1, 0.2], [True, True]))
        self.assertIsNone(qr.auroc_score([0.1, 0.2], [False, False]))

    def test_depth_savings_curve_oracle_dominates_random_and_endpoints_exact(self):
        records = qr.load_paired_jsonl(EXAMPLE_DIR / 'qpp_paired_sample.jsonl')
        report = qr.analyze_qpp(records, seed=123)
        oracle = report['oracle']['curve']
        rand = report['random_baseline']['curve']

        # Endpoint invariants: skip=0% => loss=0, skip=100% => loss=mean_delta
        self.assertAlmostEqual(oracle[0]['ndcg_loss'], 0.0, places=12)
        self.assertAlmostEqual(oracle[0]['depth_savings_pct'], 0.0, places=12)
        self.assertAlmostEqual(
            oracle[-1]['ndcg_loss'],
            report['summary']['mean_delta_ndcg10'],
            places=12,
        )
        self.assertAlmostEqual(oracle[-1]['depth_savings_pct'], 100.0, places=12)

        # Oracle nDCG loss <= random baseline nDCG loss at every skip fraction
        for o_pt, r_pt in zip(oracle, rand):
            self.assertLessEqual(o_pt['ndcg_loss'], r_pt['ndcg_loss'] + 1e-9)

        # Depth savings monotonically non-decreasing
        savings = [pt['depth_savings_pct'] for pt in oracle]
        self.assertEqual(savings, sorted(savings))


class DeterminismAndLedgerSchemaTest(unittest.TestCase):
    def test_qpp_report_is_byte_for_byte_deterministic_including_under_input_shuffle(self):
        fixture = EXAMPLE_DIR / 'qpp_paired_sample.jsonl'
        lines = [line for line in fixture.read_text(encoding='utf-8').splitlines() if line.strip()]
        rng = random.Random(999)
        shuffled_lines = list(lines)
        rng.shuffle(shuffled_lines)

        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            shuffled_path = tmp_path / 'shuffled.jsonl'
            shuffled_path.write_text('\n'.join(shuffled_lines) + '\n', encoding='utf-8')
            out_a = tmp_path / 'run_a'
            out_b = tmp_path / 'run_b'

            self.assertEqual(qr.main(['--input', str(fixture), '--seed', '42', '--out-dir', str(out_a)]), 0)
            self.assertEqual(qr.main(['--input', str(shuffled_path), '--seed', '42', '--out-dir', str(out_b)]), 0)

            for fname in ('qpp_report.json', 'qpp_report.md', 'ledger_rows.tsv'):
                self.assertEqual(
                    (out_a / fname).read_text(encoding='utf-8'),
                    (out_b / fname).read_text(encoding='utf-8'),
                    f'{fname} differed across shuffled input order',
                )

    def test_ledger_column_schema_matches_template_and_standalone_headers(self):
        records = qr.load_paired_jsonl(EXAMPLE_DIR / 'qpp_paired_sample.jsonl')
        report = qr.analyze_qpp(records, seed=42)

        # 1. Standalone default schema
        header, rows = qr.build_ledger_rows(report, suite='standalone-test')
        self.assertEqual(tuple(header), qr.DEFAULT_LEDGER_COLUMNS)
        tsv_text = qr.render_ledger_tsv(header, rows)
        parsed_lines = tsv_text.splitlines()
        self.assertEqual(parsed_lines[0].split('\t'), list(qr.DEFAULT_LEDGER_COLUMNS))
        self.assertGreater(len(parsed_lines), 10)
        for line in parsed_lines[1:]:
            self.assertEqual(len(line.split('\t')), len(qr.DEFAULT_LEDGER_COLUMNS))
            self.assertNotIn('nan', line.lower())

        # 2. Campaign multi-track wide template schema (matching speed_precision_ledger.tsv)
        wide_header = [
            'metric_id',
            'category',
            'suite',
            'metric',
            'unit',
            'direction',
            'v2.11.0_baseline',
            'W1-precision_target',
            'W1-precision_measured',
            'W2-conformal-qpp_target',
            'W2-conformal-qpp_measured',
            'notes',
        ]
        with tempfile.TemporaryDirectory() as tmp:
            tpl_path = pathlib.Path(tmp) / 'speed_precision_ledger.tsv'
            tpl_path.write_text('\t'.join(wide_header) + '\n', encoding='utf-8')

            cal_records = cf.load_jsonl_records(EXAMPLE_DIR / 'calibration_sample.jsonl')
            cal_res = cf.calibrate(cal_records, target_alpha=0.1, delta=0.1)

            tpl_hdr, tpl_rows = qr.build_ledger_rows(
                report,
                template_path=tpl_path,
                track_column='W2-conformal-qpp_measured',
                suite='campaign-v3',
                conformal_result=cal_res,
            )
            self.assertEqual(tpl_hdr, wide_header)
            tsv_out = qr.render_ledger_tsv(tpl_hdr, tpl_rows)
            reader = list(csv.DictReader(io.StringIO(tsv_out), delimiter='\t'))
            self.assertEqual(reader[0].keys(), set(wide_header))
            # Unrelated track columns stay untouched (empty); our track column is populated.
            for row in reader:
                self.assertEqual(row['W1-precision_target'], '')
                self.assertEqual(row['W1-precision_measured'], '')
                self.assertNotEqual(row['W2-conformal-qpp_measured'], '')
            metric_ids = {row['metric_id'] for row in reader}
            self.assertIn('campaign-v3:conformal:no_answer_abstention_rate', metric_ids)
            self.assertIn('campaign-v3:qpp:distShapeQPP:kendall_tau_b', metric_ids)
            self.assertIn('campaign-v3:qpp:distShapeQPP:auroc', metric_ids)

    def test_reads_paired_scripts_eval_report_json_and_handles_absent_vlm(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            s1_report = {
                'sets': {
                    'miracl-fr': {
                        'systems': {
                            'hybrid/stage1': {
                                'per_query': {'ndcg@10': {'q1': 0.85, 'q2': 0.30, 'q3': 0.78, 'q4': 0.25}},
                            }
                        }
                    }
                }
            }
            rr_report = {
                'sets': {
                    'miracl-fr': {
                        'systems': {
                            'hybrid/deep': {
                                'per_query': {'ndcg@10': {'q1': 0.85, 'q2': 0.65, 'q3': 0.79, 'q4': 0.60}},
                            }
                        }
                    }
                }
            }
            signals = [
                {'query_id': 'q1', 'distShapeQPP': 3.2, 'dense_lex_jaccard10': 0.7, 'top_margin': 0.4, 'top1_logit': 3.1},
                {'query_id': 'q2', 'distShapeQPP': 0.6, 'dense_lex_jaccard10': 0.1, 'top_margin': 0.05, 'top1_logit': 0.2},
                {'query_id': 'q3', 'distShapeQPP': 2.8, 'dense_lex_jaccard10': 0.6, 'top_margin': 0.35, 'top1_logit': 2.7},
                {'query_id': 'q4', 'distShapeQPP': 0.4, 'dense_lex_jaccard10': 0.15, 'top_margin': 0.08, 'top1_logit': -0.1},
            ]
            s1_path = tmp_path / 'stage1_report.json'
            rr_path = tmp_path / 'rerank_report.json'
            sig_path = tmp_path / 'signals.jsonl'
            s1_path.write_text(json.dumps(s1_report), encoding='utf-8')
            rr_path.write_text(json.dumps(rr_report), encoding='utf-8')
            sig_path.write_text('\n'.join(json.dumps(s) for s in signals) + '\n', encoding='utf-8')

            out_dir = tmp_path / 'out'
            code = qr.main([
                '--stage1', str(s1_path),
                '--reranked', str(rr_path),
                '--signals', str(sig_path),
                '--set', 'miracl-fr',
                '--stage1-system', 'hybrid/stage1',
                '--reranked-system', 'hybrid/deep',
                '--out-dir', str(out_dir),
            ])
            self.assertEqual(code, 0)
            payload = json.loads((out_dir / 'qpp_report.json').read_text(encoding='utf-8'))
            self.assertEqual(payload['summary']['n_queries'], 4)
            # vlm_text_disagreement absent cleanly without error
            self.assertFalse(payload['features']['vlm_text_disagreement']['present'])
            # Perfect negative rank predictor on this 4-query set => best_auroc == 1.0
            self.assertAlmostEqual(payload['features']['distShapeQPP']['best_auroc'], 1.0)


if __name__ == '__main__':
    unittest.main()
