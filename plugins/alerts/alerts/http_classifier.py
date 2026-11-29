"""An open-source classifier over the ``POST /v1/classify`` contract.

The endpoint (for example the reranker deployment in ``deploy/modal``) scores one
article against 1 to 64 alert descriptions and answers
``{"data": [{"index", "score", "raw_margin"}]}``. Errors map like ``Jev``: the
plugin never turns a failure into a ``no_match``.
"""
from __future__ import annotations

import json
import math
import os
import socket
import urllib.error
import urllib.request
from typing import Any

from quivr_plugin import RetryableError, TerminalError

URL_VARIABLE = "ALERTS_CLASSIFY_URL"
DEFAULT_MODEL = "Qwen/Qwen3-Reranker-4B"
DEFAULT_ROLE_ORDER = "article_first"
ROLE_ORDERS = ("canonical", "article_first")
TIMEOUT_SECONDS = 15.0
# The endpoint's limits: 1..64 alerts of at most 2048 bytes, an article of at most 16 KiB.
MAX_ALERTS = 64
MAX_ALERT_BYTES = 2048
MAX_ARTICLE_BYTES = 16 * 1024
MAX_INSTRUCTION_BYTES = 2048
MAX_RESPONSE_BYTES = 256 * 1024
MAX_CALIBRATION = 1e6
MAX_FIELD_CHARACTERS = 256

_RETRYABLE_STATUSES = (408, 429)


def _clean(text: str) -> str:
    """Text the endpoint accepts: no NUL and no lone surrogate."""
    return text.replace("\x00", " ").encode("utf-8", "replace").decode("utf-8")


def _bytes(text: str) -> int:
    return len(text.encode("utf-8"))


def _cut(text: str, limit: int) -> str:
    """The longest prefix of text within limit UTF-8 bytes, ending on a word boundary when it can."""
    if _bytes(text) <= limit:
        return text
    prefix = text.encode("utf-8")[:limit].decode("utf-8", "ignore")
    boundary = prefix.rstrip().rfind(" ")
    return (prefix[:boundary] if boundary > 0 else prefix).rstrip()


def render_article(state: dict[str, Any], limit: int = MAX_ARTICLE_BYTES) -> str:
    """The article state as compact text: the title, one line per metadata field, then the text, within limit bytes."""
    lines = []
    if state.get("title"):
        lines.append(_clean(str(state["title"])))
    for name, value in state.items():
        if name in ("title", "text"):
            continue
        shown = ", ".join(str(v) for v in value) if isinstance(value, list) else str(value)
        lines.append(f"{name}: {_clean(shown)[:MAX_FIELD_CHARACTERS]}")
    head = "\n".join(lines)
    text = _clean(str(state.get("text") or ""))
    article = f"{head}\n\n{text}" if head and text else head or text
    return _cut(article.strip(), limit)


def _number(env: dict[str, str], name: str, default: float) -> float:
    raw = env.get(name, "").strip()
    if not raw:
        return default
    try:
        value = float(raw)
    except ValueError:
        raise TerminalError("classifier_misconfigured", f"{name} must be a number.") from None
    if not math.isfinite(value):
        raise TerminalError("classifier_misconfigured", f"{name} must be finite.")
    return value


class HTTPClassifier:
    """A ``described.Classifier`` that calls an open ``/v1/classify`` endpoint."""

    name = "HTTP classifier"

    def __init__(self, url: str, *, api_key: str = "", model: str = DEFAULT_MODEL, role_order: str = DEFAULT_ROLE_ORDER,
                 instruction: str = "", calibration_a: float = 1.0, calibration_b: float = 0.0,
                 timeout: float = TIMEOUT_SECONDS) -> None:
        if role_order not in ROLE_ORDERS:
            raise TerminalError("classifier_misconfigured", f"ALERTS_CLASSIFY_ROLE_ORDER must be one of {', '.join(ROLE_ORDERS)}.")
        if calibration_a <= 0 or max(abs(calibration_a), abs(calibration_b)) > MAX_CALIBRATION:
            raise TerminalError("classifier_misconfigured", "ALERTS_CLASSIFY_CAL_A must be positive and the calibration at most 1e6.")
        if instruction and _bytes(instruction) > MAX_INSTRUCTION_BYTES:
            raise TerminalError("classifier_misconfigured", f"ALERTS_CLASSIFY_INSTRUCTION must be at most {MAX_INSTRUCTION_BYTES} bytes.")
        self.url = url
        self.model = model
        self._key = api_key
        self._role_order = role_order
        self._instruction = instruction
        self._a = calibration_a
        self._b = calibration_b
        self._timeout = timeout

    @classmethod
    def from_environment(cls, environ: dict[str, str] | None = None) -> "HTTPClassifier | None":
        env = os.environ if environ is None else environ
        url = env.get(URL_VARIABLE, "").strip()
        if not url:
            return None
        return cls(
            url,
            api_key=env.get("ALERTS_CLASSIFY_API_KEY", "").strip(),
            model=env.get("ALERTS_CLASSIFY_MODEL", "").strip() or DEFAULT_MODEL,
            role_order=env.get("ALERTS_CLASSIFY_ROLE_ORDER", "").strip() or DEFAULT_ROLE_ORDER,
            instruction=env.get("ALERTS_CLASSIFY_INSTRUCTION", "").strip(),
            calibration_a=_number(env, "ALERTS_CLASSIFY_CAL_A", 1.0),
            calibration_b=_number(env, "ALERTS_CLASSIFY_CAL_B", 0.0),
            timeout=_number(env, "ALERTS_CLASSIFY_TIMEOUT_SECONDS", TIMEOUT_SECONDS),
        )

    def judge(self, state: dict[str, Any], descriptions: list[str]) -> dict[str, float]:
        return {d: score for d, (score, _) in self.judge_with_margins(state, descriptions).items()}

    def judge_with_margins(self, state: dict[str, Any], descriptions: list[str]) -> dict[str, tuple[float, float]]:
        """``{description: (score, raw_margin)}``; one request per 64 descriptions, the article rendered once."""
        article = render_article(state)
        if not article:
            return {d: (0.0, -math.inf) for d in descriptions}
        alerts = [_clean(" ".join(d.split())) for d in descriptions]
        for alert in alerts:
            if not alert or _bytes(alert) > MAX_ALERT_BYTES:
                raise TerminalError("classifier_refused_request", f"An alert description must be 1 to {MAX_ALERT_BYTES} bytes.")
        results: dict[str, tuple[float, float]] = {}
        for start in range(0, len(alerts), MAX_ALERTS):
            chunk = alerts[start:start + MAX_ALERTS]
            for description, answer in zip(descriptions[start:start + MAX_ALERTS], self._classify(article, chunk)):
                results[description] = answer
        return results

    def _body(self, article: str, alerts: list[str]) -> bytes:
        body: dict[str, Any] = {"article": article, "alerts": alerts, "role_order": self._role_order}
        if self._instruction:
            body["instruction"] = self._instruction
        if (self._a, self._b) != (1.0, 0.0):
            body.update(calibration_a=self._a, calibration_b=self._b)
        return json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode("utf-8")

    def _classify(self, article: str, alerts: list[str]) -> list[tuple[float, float]]:
        headers = {"Content-Type": "application/json", "Accept": "application/json"}
        if self._key:
            headers["Authorization"] = f"Bearer {self._key}"
        request = urllib.request.Request(self.url, data=self._body(article, alerts), headers=headers, method="POST")
        try:
            with urllib.request.urlopen(request, timeout=self._timeout) as response:  # noqa: S310 (operator-configured URL)
                raw = response.read(MAX_RESPONSE_BYTES + 1)
        except urllib.error.HTTPError as error:
            error.close()
            raise self._status_error(error.code) from None
        except (urllib.error.URLError, socket.timeout, TimeoutError, ConnectionError, OSError) as error:
            reason = getattr(error, "reason", error)
            raise RetryableError("classifier_unavailable", f"The classifier is unavailable ({type(reason).__name__}); the core retries.") from None
        return self._parse(raw, len(alerts))

    @staticmethod
    def _status_error(status: int) -> Exception:
        if status in (401, 403):
            return TerminalError("classifier_unauthorized", "The classifier refused the API key: check ALERTS_CLASSIFY_API_KEY on the alerts plugin.")
        if status in _RETRYABLE_STATUSES or status >= 500:
            return RetryableError("classifier_unavailable", f"The classifier is unavailable (HTTP {status}); the core retries.")
        return TerminalError("classifier_refused_request", f"The classifier refused the request (HTTP {status}).")

    @staticmethod
    def _parse(raw: bytes, count: int) -> list[tuple[float, float]]:
        invalid = TerminalError("classifier_invalid_answer", "The classifier answered without valid bounded scores.")
        if len(raw) > MAX_RESPONSE_BYTES:
            raise invalid
        try:
            data = json.loads(raw).get("data")
        except (ValueError, AttributeError):
            raise invalid from None
        if not isinstance(data, list) or len(data) != count:
            raise invalid
        answers: list[tuple[float, float] | None] = [None] * count
        for entry in data:
            if not isinstance(entry, dict):
                raise invalid
            index, score, margin = entry.get("index"), entry.get("score"), entry.get("raw_margin")
            if type(index) is not int or not 0 <= index < count or answers[index] is not None:
                raise invalid
            if any(type(v) not in (int, float) or not math.isfinite(v) for v in (score, margin)) or not 0.0 <= score <= 1.0:
                raise invalid
            answers[index] = (float(score), float(margin))
        return [a for a in answers if a is not None]
