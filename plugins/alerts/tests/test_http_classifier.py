"""The open /v1/classify backend against a real local HTTP server, never a model or a vendor.

The fake endpoint follows deploy/modal/inference_h100_core.py: 1..64 alerts per request,
`score = sigmoid(calibration_a * raw_margin + calibration_b)`, `raw_margin` +3 for an alert whose
first word appears in the article and -3 otherwise.

Run: python3 -m unittest discover -s tests
"""
import json
import math
import os
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import patch

from quivr_plugin import RetryableError, TerminalError

from alerts import rule
from alerts.http_classifier import HTTPClassifier
from alerts.jev import Jev
from support import handler_decisions, reply

STRIKE = "Dockers on strike at a harbour"
VISAS = "Diplomatic tensions over visas"
STATE = {"title": "Harbour staff walk out over pay", "source": "wire", "author": "Jane Doe",
         "text": "Dockers at the northern harbour began a walkout on Tuesday."}
SPACE = "text-space-1"
PARTS = [
    {"key": "title", "role": "title", "text": STATE["title"]},
    {"key": "body", "role": "body", "text": STATE["text"], "vectors": [{"segment_id": "body-1", "vector": [1, 0]}]},
]


def sigmoid(value):
    return 1.0 / (1.0 + math.exp(-value))


class Endpoint(unittest.TestCase):
    """Each test talks to a fresh local server that records every request it receives."""

    def setUp(self):
        self.requests = []
        self.status = 200
        self.raw = None          # a literal response body replacing the computed one
        self.margins = None      # a list of margins replacing the computed ones
        self.release = threading.Event()
        test = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                test.requests.append({"path": self.path, "headers": dict(self.headers), "body": body})
                if test.status == "hang":
                    test.release.wait(10)
                    return
                if test.status != 200:
                    payload = b'{"error":{"code":"nope"}}'
                    self.send_response(test.status)
                else:
                    a, b = body.get("calibration_a", 1.0), body.get("calibration_b", 0.0)
                    margins = test.margins or [3.0 if alert.split()[0].lower() in body["article"].lower() else -3.0
                                               for alert in body["alerts"]]
                    payload = test.raw if test.raw is not None else json.dumps({
                        "object": "list", "model": "test-model", "role_order": body.get("role_order", "canonical"),
                        "data": [{"object": "classification", "index": i, "score": sigmoid(a * m + b), "raw_margin": m}
                                 for i, m in enumerate(margins)]}).encode()
                    self.send_response(200)
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.02}, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.addCleanup(self.release.set)
        self.url = f"http://127.0.0.1:{server.server_address[1]}/v1/classify"

    def client(self, **kwargs):
        return HTTPClassifier(self.url, **kwargs)


class Wire(Endpoint):
    def test_the_default_request_puts_the_article_first_and_sends_no_optional_keys(self):
        self.assertEqual(self.client().judge(STATE, [STRIKE, VISAS]), {STRIKE: sigmoid(3), VISAS: sigmoid(-3)})
        (request,) = self.requests
        self.assertEqual(request["path"], "/v1/classify")
        self.assertEqual(request["body"], {
            "article": "Harbour staff walk out over pay\nsource: wire\nauthor: Jane Doe\n\n"
                       "Dockers at the northern harbour began a walkout on Tuesday.",
            "alerts": [STRIKE, VISAS], "role_order": "article_first"})
        self.assertNotIn("Authorization", request["headers"])
        self.assertEqual(request["headers"]["Content-Type"], "application/json")

    def test_the_environment_sets_the_key_model_order_instruction_and_calibration(self):
        client = HTTPClassifier.from_environment({
            "ALERTS_CLASSIFY_URL": self.url, "ALERTS_CLASSIFY_API_KEY": " secret ", "ALERTS_CLASSIFY_MODEL": "org/model",
            "ALERTS_CLASSIFY_ROLE_ORDER": "canonical", "ALERTS_CLASSIFY_INSTRUCTION": "Judge the fit",
            "ALERTS_CLASSIFY_CAL_A": "2", "ALERTS_CLASSIFY_CAL_B": "-1", "ALERTS_CLASSIFY_TIMEOUT_SECONDS": "5"})
        self.assertEqual(client.model, "org/model")
        self.assertEqual(client.judge(STATE, [STRIKE]), {STRIKE: sigmoid(2 * 3 - 1)})
        (request,) = self.requests
        self.assertEqual(request["headers"]["Authorization"], "Bearer secret")
        self.assertEqual({k: v for k, v in request["body"].items() if k != "article"},
                         {"alerts": [STRIKE], "role_order": "canonical", "instruction": "Judge the fit",
                          "calibration_a": 2.0, "calibration_b": -1.0})

    def test_defaults_and_misconfiguration(self):
        self.assertIsNone(HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": "  "}))
        client = HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": self.url})
        self.assertEqual((client.model, client._role_order, client._a, client._b, client._timeout),
                         ("Qwen/Qwen3-Reranker-4B", "article_first", 1.0, 0.0, 15.0))
        for name, value in [("ROLE_ORDER", "reversed"), ("CAL_A", "0"), ("CAL_A", "abc"), ("CAL_B", "nan"), ("TIMEOUT_SECONDS", "inf")]:
            with self.subTest(name=name, value=value):
                with self.assertRaises(TerminalError) as caught:
                    HTTPClassifier.from_environment({"ALERTS_CLASSIFY_URL": self.url, f"ALERTS_CLASSIFY_{name}": value})
                self.assertEqual(caught.exception.code, "classifier_misconfigured")

    def test_more_than_64_alerts_are_split_into_requests_of_at_most_64_over_the_same_article(self):
        descriptions = [f"Topic{i} dockers" if i % 2 else f"Other{i} news" for i in range(130)]
        scores = self.client().judge_with_margins(STATE, descriptions)
        self.assertEqual([len(r["body"]["alerts"]) for r in self.requests], [64, 64, 2])
        self.assertEqual(len({r["body"]["article"] for r in self.requests}), 1)
        self.assertEqual(list(scores), descriptions)
        self.assertEqual(set(scores.values()), {(sigmoid(-3), -3.0)})

    def test_an_article_and_an_alert_stay_within_the_endpoint_limits(self):
        article = HTTPClassifier(self.url)
        long_state = {"title": "T", "text": "été " * 10_000}
        article.judge(long_state, [STRIKE])
        sent = self.requests[0]["body"]["article"]
        self.assertLessEqual(len(sent.encode()), 16 * 1024)
        self.assertTrue(sent.endswith("été"))
        with self.assertRaises(TerminalError) as caught:
            article.judge(STATE, ["é" * 1100])
        self.assertEqual(caught.exception.code, "classifier_refused_request")
        self.assertEqual(len(self.requests), 1)

    def test_an_empty_article_scores_zero_without_a_request(self):
        self.assertEqual(self.client().judge_with_margins({}, [STRIKE]), {STRIKE: (0.0, -math.inf)})
        self.assertEqual(self.requests, [])


class Errors(Endpoint):
    def fail(self, **server):
        for name, value in server.items():
            setattr(self, name, value)
        with self.assertRaises((TerminalError, RetryableError)) as caught:
            self.client(timeout=server.pop("timeout", 5)).judge(STATE, [STRIKE])
        return type(caught.exception).__name__, caught.exception.code

    def test_http_statuses_map_like_jev(self):
        for status, want in [(401, ("TerminalError", "classifier_unauthorized")), (403, ("TerminalError", "classifier_unauthorized")),
                             (429, ("RetryableError", "classifier_unavailable")), (500, ("RetryableError", "classifier_unavailable")),
                             (503, ("RetryableError", "classifier_unavailable")), (400, ("TerminalError", "classifier_refused_request")),
                             (404, ("TerminalError", "classifier_refused_request")), (422, ("TerminalError", "classifier_refused_request"))]:
            with self.subTest(status=status):
                self.assertEqual(self.fail(status=status), want)

    def test_a_timeout_and_an_unreachable_endpoint_are_retryable(self):
        self.status = "hang"
        with self.assertRaises(RetryableError) as caught:
            self.client(timeout=0.2).judge(STATE, [STRIKE])
        self.assertEqual(caught.exception.code, "classifier_unavailable")
        with self.assertRaises(RetryableError) as caught:
            HTTPClassifier("http://127.0.0.1:9/v1/classify", timeout=2).judge(STATE, [STRIKE])
        self.assertEqual(caught.exception.code, "classifier_unavailable")

    def test_a_malformed_answer_is_terminal_and_never_a_no_match(self):
        entry = {"object": "classification", "index": 0, "score": 0.5, "raw_margin": 0.0}
        bad = [b"not json", b"[]", b"{}", b'{"data":{}}', b'{"data":[]}',
               *(json.dumps({"data": [{**entry, **change}]}).encode() for change in [
                   {"score": 1.5}, {"score": -0.1}, {"score": True}, {"score": "0.5"}, {"raw_margin": None}, {"index": 1}, {"index": True}]),
               b'{"data":[{"index":0,"score":NaN,"raw_margin":0}]}', b'{"data":[{"index":0,"score":0.5,"raw_margin":Infinity}]}',
               json.dumps({"data": [entry, entry]}).encode()]
        for raw in bad:
            with self.subTest(raw=raw):
                self.assertEqual(self.fail(raw=raw), ("TerminalError", "classifier_invalid_answer"))


class Environment(Endpoint):
    def configured(self, **env):
        return patch.dict(os.environ, {"TYPESAFE_API_KEY": "", "ALERTS_CLASSIFY_URL": "", **env})

    def test_the_open_endpoint_takes_precedence_and_jev_remains_the_fallback(self):
        with self.configured():
            self.assertIsNone(rule.default_classifier())
        with self.configured(TYPESAFE_API_KEY="k"):
            self.assertIsInstance(rule.default_classifier(), Jev)
        with self.configured(ALERTS_CLASSIFY_URL=self.url):
            self.assertIsInstance(rule.default_classifier(), HTTPClassifier)
        with self.configured(TYPESAFE_API_KEY="k", ALERTS_CLASSIFY_URL=self.url):
            self.assertIsInstance(rule.default_classifier(), HTTPClassifier)
        self.assertIs(rule.classifier, rule.default_classifier)

    def test_meaning_check_classifier_and_jev_are_decided_by_the_same_backend(self):
        evaluations = [({"kind": "described", "description": STRIKE, "meaning_check": check}, {}) for check in ("classifier", "jev")]
        evaluations += [({"kind": "described", "description": VISAS, "meaning_check": "classifier"}, {}),
                        ({"kind": "keywords_and_meaning", "match": {"term": "harbour"}, "description": STRIKE, "meaning_check": "classifier"}, {})]
        with self.configured(ALERTS_CLASSIFY_URL=self.url, ALERTS_CLASSIFY_API_KEY="secret"):
            answer = reply(evaluations, parts=PARTS)
        self.assertEqual(answer.status, 200, answer.body)
        self.assertEqual([d["decision"] for d in answer.body["decisions"]], ["match", "match", "no_match", "match"])
        self.assertEqual(len(self.requests), 1)
        self.assertEqual(self.requests[0]["body"]["alerts"], [VISAS, STRIKE])  # sorted
        details = answer.body["decisions"][3]["evidence"]["details"]
        self.assertEqual((details["meaning_check"], details["classifier"], details["model"]), ("classifier", "HTTP classifier", "Qwen/Qwen3-Reranker-4B"))

    def test_unknown_selectors_stay_refused_and_a_meaning_kind_stays_local(self):
        for expression in [{"kind": "described", "description": STRIKE, "meaning_check": "other"},
                           {"kind": "meaning", "description": STRIKE, "meaning_check": "classifier"}]:
            with self.subTest(expression=expression):
                self.assertEqual(reply([(expression, {})]).status, 400)

    def test_a_classifier_failure_is_reported_never_decided(self):
        self.status = 503
        with self.configured(ALERTS_CLASSIFY_URL=self.url):
            answer = reply([({"kind": "described", "description": STRIKE, "meaning_check": "classifier"}, {})], parts=PARTS)
        self.assertEqual((answer.status, answer.body["code"], answer.body["retryable"]), (503, "classifier_unavailable", True))


class Stage1(Endpoint):
    """The cosine gate prunes before the endpoint is asked; joint calibration needs the raw margin."""

    def ask(self, evaluations, query_vectors, configuration=None):
        classifier = self.client()
        with patch.object(rule, "classifier", lambda: classifier):
            return handler_decisions(
                [({"kind": "described", "description": d, "meaning_check": "classifier"}, c) for d, c in evaluations],
                parts=PARTS, query_vectors=query_vectors, configuration=configuration or {},
                record={"vector_space_id": SPACE, "vectors_ready": True})

    def near(self, vector):
        return {"vector_space_id": SPACE, "vector": vector}

    def test_without_a_gate_threshold_every_alert_is_asked(self):
        decisions = self.ask([(STRIKE, {}), (VISAS, {})], [self.near([0, 1]), self.near([1, 0])])
        self.assertEqual([d["decision"] for d in decisions], ["match", "no_match"])
        self.assertEqual(self.requests[0]["body"]["alerts"], sorted([STRIKE, VISAS]))

    def test_alerts_strictly_below_the_gate_are_pruned_without_a_call(self):
        gate = {"stage1_gate_threshold": 0.5}
        decisions = self.ask([(STRIKE, gate), (VISAS, gate)], [self.near([0, 1]), self.near([-1, 0])])
        self.assertEqual([d["decision"] for d in decisions], ["no_match", "no_match"])
        self.assertIn("below the stage 1 gate", decisions[0]["evidence"]["explanation"])
        self.assertEqual(self.requests, [])

    def test_only_the_survivors_are_asked_and_the_gate_is_inclusive(self):
        gate = {"stage1_gate_threshold": 1.0}
        decisions = self.ask([(VISAS, gate), (STRIKE, gate)], [self.near([0, 1]), self.near([3, 0])])
        self.assertEqual([d["decision"] for d in decisions], ["no_match", "match"])
        self.assertEqual([r["body"]["alerts"] for r in self.requests], [[STRIKE]])
        self.assertEqual(decisions[1]["evidence"]["details"]["stage1_similarity"], 1.0)

    def test_an_installer_gate_applies_and_a_subscription_overrides_it(self):
        installer = {"described": {"stage1_gate_threshold": 0.9}}
        decisions = self.ask([(STRIKE, {}), (STRIKE + " today", {"stage1_gate_threshold": 0.0})], [self.near([0, 1]), self.near([0, 1])], installer)
        self.assertEqual([d["decision"] for d in decisions], ["no_match", "match"])
        self.assertEqual([r["body"]["alerts"] for r in self.requests], [[STRIKE + " today"]])

    def test_a_pair_that_cannot_be_compared_is_not_gated(self):
        gate = {"stage1_gate_threshold": 0.99}
        decisions = self.ask([(STRIKE, gate), (STRIKE + " today", gate)], [None, {"vector_space_id": "other", "vector": [0, 1]}])
        self.assertEqual([d["decision"] for d in decisions], ["match", "match"])
        self.assertEqual(len(self.requests[0]["body"]["alerts"]), 2)

    def test_joint_calibration_replaces_the_score_of_surviving_pairs(self):
        joint = {"stage1_gate_threshold": 0.0, "joint_wz": 0.5, "joint_wc": 2.0, "joint_b": -1.0}
        rescue = {**joint, "joint_wz": 1.0, "joint_b": 3.0}
        decisions = self.ask([(STRIKE, joint), (VISAS, rescue)], [self.near([3, 4]), self.near([1, 0])])
        # Stage-2 margins are +3 and -3 (a no_match on its own); the best cosines are 0.6 and 1.0.
        details = decisions[0]["evidence"]["details"]
        self.assertEqual((details["score"], details["joint"], details["stage1_similarity"]), (round(sigmoid(1.5 + 1.2 - 1.0), 4), True, 0.6))
        self.assertEqual(decisions[1]["decision"], "match")
        self.assertEqual(decisions[1]["evidence"]["details"]["score"], round(sigmoid(-3.0 + 2.0 + 3.0), 4))

    def test_incomplete_joint_parameters_keep_the_stage_2_score(self):
        decisions = self.ask([(STRIKE, {"stage1_gate_threshold": 0.0, "joint_wz": 5.0})], [self.near([1, 0])])
        self.assertEqual(decisions[0]["evidence"]["details"]["score"], round(sigmoid(3), 4))
        self.assertFalse(decisions[0]["evidence"]["details"]["joint"])

    def test_the_parameters_are_part_of_the_configuration_schemas(self):
        expression = {"kind": "described", "description": STRIKE, "meaning_check": "classifier"}
        for configuration, status in [({"stage1_gate_threshold": 0.4, "joint_wz": 1, "joint_wc": 1, "joint_b": 0}, 200),
                                      ({"stage1_gate_threshold": 2}, 400), ({"joint_wz": "1"}, 400)]:
            with self.subTest(configuration=configuration), patch.object(rule, "classifier", lambda: self.client()):
                self.assertEqual(reply([(expression, configuration)], parts=PARTS).status, status)

    def test_a_classifier_without_margins_keeps_its_own_scores(self):
        class Plain:
            name, model = "Plain", "plain"

            def judge(self, state, descriptions):
                return {d: 0.9 for d in descriptions}

        evaluation = ({"kind": "described", "description": VISAS, "meaning_check": "classifier"},
                      {"stage1_gate_threshold": 0.0, "joint_wz": 1, "joint_wc": 1, "joint_b": -9})
        with patch.object(rule, "classifier", Plain):
            (decision,) = handler_decisions([evaluation], parts=PARTS, query_vectors=[self.near([1, 0])],
                                            record={"vector_space_id": SPACE, "vectors_ready": True})
        self.assertEqual((decision["decision"], decision["evidence"]["details"]["score"]), ("match", 0.9))


if __name__ == "__main__":
    unittest.main()
