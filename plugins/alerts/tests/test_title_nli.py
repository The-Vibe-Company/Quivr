"""The FP32 ONNX title NLI scorer around a fake runtime: no model, no download, no onnxruntime needed.

Run: python3 -m unittest discover -s tests
"""
import json
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from quivr_plugin import RetryableError, TerminalError

from alerts.title_nli import ONNXTitleNLIScorer

# numpy only builds the int64 feed; the fake keeps the rows readable.
FAKE_NUMPY = SimpleNamespace(int64="int64", asarray=lambda rows, dtype: (dtype, rows))


class Tokenizer:
    def __init__(self):
        self.batches = []

    def encode_batch(self, pairs):
        self.batches.append(pairs)
        return [SimpleNamespace(ids=[len(p), len(h)], attention_mask=[1, 1], type_ids=[0, 1]) for p, h in pairs]


class Session:
    def __init__(self, logits=None, error=None, inputs=("input_ids", "attention_mask")):
        self.logits, self.error, self.feeds = logits, error, []
        self.inputs = [SimpleNamespace(name=n) for n in inputs]

    def get_inputs(self):
        return self.inputs

    def run(self, outputs, feed):
        self.feeds.append(feed)
        if self.error:
            raise self.error
        return [self.logits]


def rounded(answers):
    return [tuple(round(p, 6) for p in answer) for answer in answers]


class Scorer(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = Path(directory.name)
        self.model = self.dir / "model.onnx"
        self.model.write_bytes(b"\x08\x07 graph of MatMul Softmax Add")
        (self.dir / "tokenizer.json").write_text("{}")
        patcher = patch.dict(sys.modules, {"numpy": FAKE_NUMPY})
        patcher.start()
        self.addCleanup(patcher.stop)

    def scorer(self, session, labels=None):
        return ONNXTitleNLIScorer(str(self.model), labels=labels, session=session, tokenizer=Tokenizer())

    def test_one_run_returns_the_softmax_of_contradiction_and_entailment_in_the_configured_order(self):
        rows = [[2.0, 0.0, -1.0], [-3.0, 0.5, 4.0]]
        # Default order: entailment, neutral, contradiction. softmax([2, 0, -1]) = (0.843795, 0.114195, 0.042010).
        session = Session(rows)
        scorer = self.scorer(session)
        got = scorer.score([("Title A", "Alert A"), ("Title A", "Alert B")])
        self.assertEqual(rounded(got), [(0.04201, 0.843795), (0.969829, 0.000884)])
        self.assertEqual(scorer._tokenizer.batches, [[("Title A", "Alert A"), ("Title A", "Alert B")]])
        # Only the inputs the graph declares are fed, as int64.
        self.assertEqual(session.feeds, [{"input_ids": ("int64", [[7, 7], [7, 7]]), "attention_mask": ("int64", [[1, 1], [1, 1]])}])
        # config.json beside the model wins over the default; explicit labels win over both.
        (self.dir / "config.json").write_text(json.dumps({"id2label": {"0": "CONTRADICTION", "1": "NEUTRAL", "2": "ENTAILMENT"}}))
        self.assertEqual(rounded(self.scorer(Session(rows[:1])).score([("t", "a")])), [(0.843795, 0.04201)])
        self.assertEqual(rounded(self.scorer(Session(rows[:1]), labels=["neutral", "entailment", "contradiction"]).score([("t", "a")])),
                         [(0.04201, 0.114195)])
        self.assertEqual(self.scorer(Session(None)).score([]), [])

    def test_invalid_labels_and_paths_are_configuration_errors(self):
        for labels in (["entailment", "neutral"], ["entailment", "entailment", "contradiction"], ["yes", "no", "maybe"]):
            with self.subTest(labels=labels), self.assertRaises(TerminalError) as caught:
                self.scorer(Session(None), labels=labels)
            self.assertEqual(caught.exception.code, "classifier_misconfigured")
        (self.dir / "config.json").write_text('{"id2label": {"1": "entailment"}}')
        with self.assertRaises(TerminalError):
            self.scorer(Session(None))
        runtime = {"onnxruntime": SimpleNamespace(), "tokenizers": SimpleNamespace()}
        with patch.dict(sys.modules, runtime), self.assertRaises(TerminalError) as caught:
            ONNXTitleNLIScorer(str(self.model), str(self.dir / "missing.json"))
        self.assertIn("TOKENIZER_PATH", caught.exception.message)

    def test_a_quantized_graph_is_refused_before_it_is_loaded(self):
        self.model.write_bytes(b"\x08\x07 graph of MatMulInteger DynamicQuantizeLinear")
        loaded = []
        runtime = {"onnxruntime": SimpleNamespace(InferenceSession=lambda *a, **k: loaded.append(a)),
                   "tokenizers": SimpleNamespace(Tokenizer=SimpleNamespace(from_file=lambda path: loaded.append(path)))}
        with patch.dict(sys.modules, runtime):
            scorer = ONNXTitleNLIScorer(str(self.model))
            with self.assertRaises(TerminalError) as caught:
                scorer.score([("t", "a")])
        self.assertEqual(caught.exception.code, "classifier_misconfigured")
        self.assertIn("FP32", caught.exception.message)
        self.assertEqual(loaded, [])

    def test_a_failed_run_or_a_bad_output_raises_and_is_never_neutral(self):
        cases = [(Session(error=MemoryError()), RetryableError, "classifier_unavailable"),
                 (Session(error=RuntimeError("bad input")), TerminalError, "classifier_refused_request"),
                 (Session([[0.0, 0.0, 0.0]] * 2), TerminalError, "classifier_invalid_answer"),
                 (Session([[0.0, 0.0]]), TerminalError, "classifier_invalid_answer"),
                 (Session([[float("nan"), 0.0, 0.0]]), TerminalError, "classifier_invalid_answer")]
        for session, error, code in cases:
            with self.subTest(code=code, logits=session.logits), self.assertRaises(error) as caught:
                self.scorer(session).score([("t", "a")])
            self.assertEqual(caught.exception.code, code)


if __name__ == "__main__":
    unittest.main()
