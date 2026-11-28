#!/usr/bin/env python3
"""Autoresearch Pareto quality-vs-latency sweep harness over a reused EmbeddingGemma 2 corpus.

Sweeps candidate retrieval/reranker configurations (reranker model, rerank_top_k,
rerank_max_doc_chars, and 3-tier adaptive_cascade thresholds) across evaluation sets
(default: miracl-fr, mldr-fr, xpqa-fr, scifact) while reusing one ingested
google/embeddinggemma-2 corpus per set via --corpus-id / --corpus-state.

Computes the 2D Pareto-optimal frontier (maximize nDCG@10, minimize p95_ms) and applies
the keep/discard gate (ndcg@10 >= 0.99 * champion, worst-set p95_ms < 400, worst-set
hydrate_p50_ms < 10, zero query failures), writing pareto_summary.json and
pareto_summary.md.
"""
import argparse
from dataclasses import asdict, dataclass
import datetime
import json
import math
import os
import pathlib
import re
import shlex
import subprocess
import sys
import urllib.parse

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parents[1]
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import ci_guard  # noqa: E402
import public_sets  # noqa: E402

MANDATORY_EMBEDDER = 'google/embeddinggemma-2'
DEFAULT_SETS = ('miracl-fr', 'mldr-fr', 'xpqa-fr', 'scifact')
DEFAULT_PROFILE = 'newsroom.retrieve/deep'
DEFAULT_CHAMPION_MODEL = 'Qwen/Qwen3-Reranker-4B'
PINNED_RERANKER_MODELS = (
    'Qwen/Qwen3-Reranker-4B',
    'Qwen/Qwen3-Reranker-0.6B',
    'BAAI/bge-reranker-v2-m3',
    'BAAI/bge-reranker-base',
)
SAFE_PATH_COMPONENT_RE = re.compile(r'^[A-Za-z0-9._-]+$')
SECRET_ENV_NAME_RE = re.compile(r'^[A-Z][A-Z0-9_]*$')


def _finite_number(value):
    return type(value) in (int, float) and math.isfinite(value)


def _require_embedder(embedder):
    if embedder != MANDATORY_EMBEDDER:
        raise ValueError(f'mandatory embedder is {MANDATORY_EMBEDDER!r}; got {embedder!r}')


def _validate_safe_component(value, label='name'):
    if (not isinstance(value, str) or not value or value in ('.', '..')
            or '..' in value or not SAFE_PATH_COMPONENT_RE.fullmatch(value)):
        raise ValueError(f'{label} must match [A-Za-z0-9._-]+ without path separators or ".."')


def _validate_http_url(url, label='rerank_endpoint'):
    if not isinstance(url, str) or not url or any(ch.isspace() for ch in url):
        raise ValueError(f'{label} must be a non-empty HTTP(S) URL without whitespace')
    parsed = urllib.parse.urlsplit(url)
    if (parsed.scheme not in ('http', 'https') or not parsed.netloc or not parsed.hostname
            or parsed.username is not None or parsed.password is not None or parsed.fragment):
        raise ValueError(f'{label} must be an HTTP(S) URL without credentials or fragment')
    return url


def _validate_champion_ndcg(value):
    if value is None:
        return None
    if not _finite_number(value) or not 0.0 < value <= 1.0:
        raise ValueError('champion_ndcg must be finite and in (0, 1]')
    return float(value)


def _validate_champion_selection(candidates, champion_name, champion_ndcg):
    _validate_champion_ndcg(champion_ndcg)
    if champion_ndcg is None and champion_name is not None:
        names = [candidate.name for candidate in candidates]
        if champion_name not in names:
            raise ValueError(f'unknown champion candidate {champion_name!r}; choose from: {", ".join(names)}')


@dataclass(frozen=True)
class GateThresholds:
    min_ndcg_ratio: float = 0.99
    max_p95_ms: float = 400.0
    max_hydrate_p50_ms: float = 10.0

    def __post_init__(self):
        if not _finite_number(self.min_ndcg_ratio) or not 0 < self.min_ndcg_ratio <= 1.0:
            raise ValueError('min_ndcg_ratio must be in (0, 1]')
        if not _finite_number(self.max_p95_ms) or self.max_p95_ms <= 0:
            raise ValueError('max_p95_ms must be positive')
        if not _finite_number(self.max_hydrate_p50_ms) or self.max_hydrate_p50_ms <= 0:
            raise ValueError('max_hydrate_p50_ms must be positive')


@dataclass(frozen=True)
class SweepCandidate:
    name: str
    rerank_model: str
    rerank_top_k: int = 50
    rerank_max_doc_chars: int = 2000
    adaptive_cascade: bool = False
    cascade_jaccard_threshold: float = 0.50
    cascade_margin_threshold: float = 0.15
    cascade_dgap_threshold: float = 2.25
    cascade_medium_top_k: int = 20
    cascade_medium_max_doc_chars: int = 1000
    cascade_medium_jaccard_threshold: float = 0.30
    cascade_medium_margin_threshold: float = 0.08
    cascade_medium_dgap_threshold: float = 1.50
    embedder: str = MANDATORY_EMBEDDER
    profile: str = DEFAULT_PROFILE
    rerank_endpoint: str | None = None

    def __post_init__(self):
        _require_embedder(self.embedder)
        _validate_safe_component(self.name, 'candidate name')
        if not isinstance(self.rerank_model, str) or not self.rerank_model.strip():
            raise ValueError('rerank_model must be non-empty')
        if not isinstance(self.profile, str) or not self.profile.strip():
            raise ValueError('profile must be non-empty')
        if self.rerank_endpoint is not None:
            _validate_http_url(self.rerank_endpoint, 'rerank_endpoint')
        if type(self.rerank_top_k) is not int or not 1 <= self.rerank_top_k <= 400:
            raise ValueError('rerank_top_k must be an integer in [1, 400]')
        if type(self.rerank_max_doc_chars) is not int or not 200 <= self.rerank_max_doc_chars <= 32000:
            raise ValueError('rerank_max_doc_chars must be an integer in [200, 32000]')
        if type(self.adaptive_cascade) is not bool:
            raise ValueError('adaptive_cascade must be a boolean')
        if type(self.cascade_medium_top_k) is not int or not 0 <= self.cascade_medium_top_k <= 400:
            raise ValueError('cascade_medium_top_k must be an integer in [0, 400]')
        if type(self.cascade_medium_max_doc_chars) is not int or not 200 <= self.cascade_medium_max_doc_chars <= 32000:
            raise ValueError('cascade_medium_max_doc_chars must be an integer in [200, 32000]')
        for label, value, upper in (
            ('cascade_jaccard_threshold', self.cascade_jaccard_threshold, 1.0),
            ('cascade_margin_threshold', self.cascade_margin_threshold, 1.0),
            ('cascade_dgap_threshold', self.cascade_dgap_threshold, 10.0),
            ('cascade_medium_jaccard_threshold', self.cascade_medium_jaccard_threshold, 1.0),
            ('cascade_medium_margin_threshold', self.cascade_medium_margin_threshold, 1.0),
            ('cascade_medium_dgap_threshold', self.cascade_medium_dgap_threshold, 10.0),
        ):
            if not _finite_number(value) or not 0.0 <= value <= upper:
                raise ValueError(f'{label} must be in [0, {upper}]')
        if self.adaptive_cascade and self.cascade_medium_top_k > 0:
            if (self.cascade_medium_jaccard_threshold > self.cascade_jaccard_threshold
                    or self.cascade_medium_margin_threshold > self.cascade_margin_threshold
                    or self.cascade_medium_dgap_threshold > self.cascade_dgap_threshold):
                raise ValueError('medium cascade thresholds must not exceed high-confidence skip thresholds')

    def to_retrieval_config(self):
        """Return newsroom.retrieve configuration fields for this candidate."""
        config = {
            'rerank_model': self.rerank_model,
            'rerank_top_k': self.rerank_top_k,
            'rerank_max_doc_chars': self.rerank_max_doc_chars,
            'adaptive_cascade': self.adaptive_cascade,
            'cascade_jaccard_threshold': self.cascade_jaccard_threshold,
            'cascade_margin_threshold': self.cascade_margin_threshold,
            'cascade_dgap_threshold': self.cascade_dgap_threshold,
            'cascade_medium_top_k': self.cascade_medium_top_k,
            'cascade_medium_max_doc_chars': self.cascade_medium_max_doc_chars,
            'cascade_medium_jaccard_threshold': self.cascade_medium_jaccard_threshold,
            'cascade_medium_margin_threshold': self.cascade_medium_margin_threshold,
            'cascade_medium_dgap_threshold': self.cascade_medium_dgap_threshold,
        }
        if self.rerank_endpoint is not None:
            config['rerank_endpoint'] = self.rerank_endpoint
        return config


@dataclass(frozen=True)
class SetMeasurement:
    set_name: str
    ndcg_at_10: float | None
    p50_ms: float | None
    p95_ms: float | None
    hydrate_p50_ms: float | None
    recall_at_10: float | None = None
    mrr_at_10: float | None = None
    failures: int = 0
    corpus_id: str | None = None
    system: str | None = None


def default_candidates(*, endpoints=None):
    """Default Pareto sweep matrix across pinned rerankers, surrogate budgets, and 3-tier cascades."""
    endpoints = endpoints or {}
    specs = [
        # Champion reference (Qwen3-Reranker-4B full surrogates, cascade off)
        dict(name='qwen3-4b-k50-c2000', rerank_model='Qwen/Qwen3-Reranker-4B',
             rerank_top_k=50, rerank_max_doc_chars=2000, adaptive_cascade=False),
        dict(name='qwen3-4b-k30-c1200-cascade', rerank_model='Qwen/Qwen3-Reranker-4B',
             rerank_top_k=30, rerank_max_doc_chars=1200, adaptive_cascade=True,
             cascade_jaccard_threshold=0.50, cascade_margin_threshold=0.15, cascade_dgap_threshold=2.25,
             cascade_medium_top_k=20, cascade_medium_max_doc_chars=1000,
             cascade_medium_jaccard_threshold=0.30, cascade_medium_margin_threshold=0.08,
             cascade_medium_dgap_threshold=1.50),
        # Fast multilingual causal LM reranker: Qwen3-Reranker-0.6B
        dict(name='qwen3-0.6b-k50-c2000', rerank_model='Qwen/Qwen3-Reranker-0.6B',
             rerank_top_k=50, rerank_max_doc_chars=2000, adaptive_cascade=False),
        dict(name='qwen3-0.6b-k30-c1200', rerank_model='Qwen/Qwen3-Reranker-0.6B',
             rerank_top_k=30, rerank_max_doc_chars=1200, adaptive_cascade=False),
        dict(name='qwen3-0.6b-k30-c1200-cascade', rerank_model='Qwen/Qwen3-Reranker-0.6B',
             rerank_top_k=30, rerank_max_doc_chars=1200, adaptive_cascade=True,
             cascade_jaccard_threshold=0.45, cascade_margin_threshold=0.12, cascade_dgap_threshold=2.00,
             cascade_medium_top_k=16, cascade_medium_max_doc_chars=800,
             cascade_medium_jaccard_threshold=0.25, cascade_medium_margin_threshold=0.06,
             cascade_medium_dgap_threshold=1.25),
        # Fast multilingual sequence-classifier reranker: BAAI/bge-reranker-v2-m3
        dict(name='bge-v2-m3-k50-c2000', rerank_model='BAAI/bge-reranker-v2-m3',
             rerank_top_k=50, rerank_max_doc_chars=2000, adaptive_cascade=False),
        dict(name='bge-v2-m3-k30-c1200', rerank_model='BAAI/bge-reranker-v2-m3',
             rerank_top_k=30, rerank_max_doc_chars=1200, adaptive_cascade=False),
        dict(name='bge-v2-m3-k30-c1000-cascade', rerank_model='BAAI/bge-reranker-v2-m3',
             rerank_top_k=30, rerank_max_doc_chars=1000, adaptive_cascade=True,
             cascade_jaccard_threshold=0.45, cascade_margin_threshold=0.12, cascade_dgap_threshold=2.00,
             cascade_medium_top_k=16, cascade_medium_max_doc_chars=800,
             cascade_medium_jaccard_threshold=0.25, cascade_medium_margin_threshold=0.06,
             cascade_medium_dgap_threshold=1.25),
    ]
    return [SweepCandidate(**spec, rerank_endpoint=endpoints.get(spec['rerank_model'])) for spec in specs]


def load_candidates(path, *, endpoints=None):
    """Load and validate candidate configs from a JSON file."""
    endpoints = endpoints or {}
    payload = json.loads(pathlib.Path(path).read_text())
    if not isinstance(payload, list) or not payload:
        raise ValueError('candidates file must be a non-empty JSON array')
    candidates = []
    seen = set()
    for entry in payload:
        if not isinstance(entry, dict):
            raise ValueError('each candidate entry must be a JSON object')
        merged = dict(entry)
        if not merged.get('rerank_endpoint') and merged.get('rerank_model') in endpoints:
            merged['rerank_endpoint'] = endpoints[merged['rerank_model']]
        candidate = SweepCandidate(**merged)
        if candidate.name in seen:
            raise ValueError(f'duplicate candidate name {candidate.name!r}')
        seen.add(candidate.name)
        candidates.append(candidate)
    return candidates


def parse_key_value_map(raw_values, *, single_key=None, label='argument'):
    """Parse repeated or comma-separated key=value pairs (or a single bare value for single_key)."""
    mapping = {}
    for raw in raw_values or ():
        for part in str(raw).split(','):
            part = part.strip()
            if not part:
                continue
            if '=' in part:
                key, value = part.split('=', 1)
                key, value = key.strip(), value.strip()
                if not key or not value:
                    raise ValueError(f'invalid {label} entry {part!r}')
                mapping[key] = value
            elif single_key is not None:
                mapping[single_key] = part
            else:
                raise ValueError(f'{label} requires set=value entries when multiple sets are selected')
    return mapping


def resolve_corpus_reuse(sets, *, corpus_ids=None, corpus_states=None, default_state_dir=None):
    """Resolve one reused EmbeddingGemma 2 corpus (--corpus-id / --corpus-state) per eval set."""
    if not sets:
        raise ValueError('at least one evaluation set is required')
    for set_name in sets:
        _validate_safe_component(set_name, 'evaluation set')
    single = sets[0] if len(sets) == 1 else None
    id_map = parse_key_value_map(corpus_ids, single_key=single, label='--corpus-id')
    state_map = {}
    if isinstance(corpus_states, (str, pathlib.Path)):
        corpus_states = [str(corpus_states)]
    raw_states = list(corpus_states or ())
    if len(raw_states) == 1 and '=' not in raw_states[0]:
        target = pathlib.Path(raw_states[0])
        if len(sets) == 1 and target.suffix == '.json':
            state_map[sets[0]] = target
        else:
            for set_name in sets:
                state_map[set_name] = target / f'{set_name}.json'
    else:
        parsed = parse_key_value_map(raw_states, single_key=single, label='--corpus-state')
        state_map = {key: pathlib.Path(value) for key, value in parsed.items()}

    unknown = (set(id_map) | set(state_map)) - set(sets)
    if unknown:
        raise ValueError(f'corpus reuse specifies unknown set(s): {", ".join(sorted(unknown))}')

    resolved = {}
    for set_name in sets:
        state_path = state_map.get(set_name)
        if state_path is None and default_state_dir is not None:
            state_path = pathlib.Path(default_state_dir) / f'{set_name}.json'
        resolved[set_name] = {
            'corpus_id': id_map.get(set_name),
            'corpus_state': state_path,
        }
    return resolved


def select_system_entry(set_report, *, preferred_profile=DEFAULT_PROFILE):
    """Select the measured hybrid system entry from a scripts/eval/run.py set report."""
    systems = set_report.get('systems') or {}
    if not systems:
        raise ValueError('evaluation report contains no measured systems')
    preferred = f'hybrid/{preferred_profile}'
    if preferred in systems:
        return preferred, systems[preferred]
    for name, value in systems.items():
        if name.startswith('hybrid/') and value.get('profile') == preferred_profile:
            return name, value
    for name, value in systems.items():
        if name.startswith('hybrid/'):
            return name, value
    first = next(iter(systems))
    return first, systems[first]


def extract_set_measurement(report, set_name, *, preferred_profile=DEFAULT_PROFILE, timing_limit='10'):
    """Extract nDCG@10, p50/p95 latency, and hydration p50 from a run.py report dict."""
    sets = report.get('sets') if isinstance(report, dict) and 'sets' in report else {set_name: report}
    if set_name not in sets:
        raise ValueError(f'report missing set {set_name!r}')
    set_report = sets[set_name]
    system_name, entry = select_system_entry(set_report, preferred_profile=preferred_profile)
    means = entry.get('mean') or {}
    time_by_limit = entry.get('time_by_limit') or {}
    scored_key = str(entry.get('scored_limit', 10))
    timing = time_by_limit.get(str(timing_limit)) or time_by_limit.get(scored_key) or {}
    latency = timing.get('client_ms') or entry.get('latency_ms') or {}
    hydration = timing.get('hydration_ms') or (time_by_limit.get(scored_key) or {}).get('hydration_ms') or {}
    return SetMeasurement(
        set_name=set_name,
        ndcg_at_10=means.get('ndcg@10'),
        recall_at_10=means.get('recall@10'),
        mrr_at_10=means.get('mrr@10'),
        p50_ms=latency.get('p50'),
        p95_ms=latency.get('p95'),
        hydrate_p50_ms=hydration.get('p50'),
        failures=int(entry.get('failures', 0) or 0),
        corpus_id=set_report.get('corpus_id'),
        system=system_name,
    )


def write_retrieval_pin(path, candidate, *, manifest, endpoint, secret_names=()):
    """Write a scripts/eval/run.py --retrieval-config pin applying candidate settings."""
    manifest_path = pathlib.Path(manifest).resolve()
    if not manifest_path.is_file():
        raise ValueError(f'retrieval plugin manifest does not exist: {manifest}')
    _validate_http_url(endpoint, 'retrieval_endpoint')
    names = list(secret_names or ())
    if any(not isinstance(name, str) or not SECRET_ENV_NAME_RE.fullmatch(name) for name in names):
        raise ValueError('retrieval secret names must be uppercase environment variable names')
    pin = {
        'manifest': str(manifest_path),
        'endpoint': endpoint,
        'configuration': candidate.to_retrieval_config(),
        'secret_names': names,
    }
    target = pathlib.Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(json.dumps(pin, indent=2) + '\n')
    return target


def validate_live_execution(candidates, *, api_url=None, configure_candidate=None,
                            retrieval_pin=None, corpus_reuse=None):
    """Ensure every candidate's settings are actually applied in live runs (never silently dropped)."""
    if api_url and retrieval_pin:
        raise ValueError('--api-url and --retrieval-manifest/--retrieval-endpoint are mutually exclusive '
                         '(scripts/eval/run.py rejects --retrieval-config with --api-url)')
    if api_url:
        _validate_http_url(api_url, 'api_url')
        if configure_candidate is None:
            profiles = [candidate.profile for candidate in candidates]
            if len(set(profiles)) != len(profiles):
                raise ValueError(
                    'live --api-url sweeps with shared profiles require --apply-config-cmd '
                    '(or configure_candidate) to apply each candidate reranker/cascade config; '
                    'scripts/eval/run.py only forwards --profiles against --api-url'
                )
    elif retrieval_pin:
        # scripts/eval/run.py rejects --corpus-id and --corpus-state without --api-url because
        # local --retrieval-config runs start an isolated ephemeral stack per invocation.
        if corpus_reuse and any(
            info.get('corpus_id') or info.get('corpus_state')
            for info in corpus_reuse.values()
        ):
            raise ValueError(
                '--corpus-id and --corpus-state require --api-url; local --retrieval-config runs '
                'start an isolated ephemeral stack per scripts/eval/run.py invocation and cannot reuse a corpus'
            )
        manifest = retrieval_pin.get('manifest')
        endpoint = retrieval_pin.get('endpoint')
        if not manifest or not endpoint:
            raise ValueError('local retrieval pin requires both manifest and endpoint')
        if not pathlib.Path(manifest).resolve().is_file():
            raise ValueError(f'retrieval plugin manifest does not exist: {manifest}')
        _validate_http_url(endpoint, 'retrieval_endpoint')
    else:
        raise ValueError('provide either --api-url (for corpus-reusing sweeps) or '
                         '--retrieval-manifest and --retrieval-endpoint (for local --retrieval-config runs)')


def build_eval_run_command(candidate, set_name, reuse, *, api_url=None, retrieval_config_path=None,
                           out_dir, cache_dir, ingest_timeout=5400, stall=600,
                           python_exe=sys.executable):
    """Build the scripts/eval/run.py command for either reused-corpus --api-url or local --retrieval-config."""
    if bool(api_url) == bool(retrieval_config_path):
        raise ValueError('specify exactly one of api_url or retrieval_config_path')
    cmd = [
        python_exe,
        str(HERE / 'run.py'),
        '--sets', set_name,
        '--profiles', candidate.profile,
        '--out', str(out_dir),
        '--cache', str(cache_dir),
        '--ingest-timeout', str(ingest_timeout),
        '--stall', str(stall),
    ]
    if api_url:
        _validate_http_url(api_url, 'api_url')
        cmd.extend(['--api-url', api_url])
        if reuse and reuse.get('corpus_id'):
            cmd.extend(['--corpus-id', reuse['corpus_id']])
        if reuse and reuse.get('corpus_state'):
            cmd.extend(['--corpus-state', str(reuse['corpus_state'])])
    else:
        # scripts/eval/run.py only supports --corpus-id/--corpus-state with --api-url.
        if reuse and (reuse.get('corpus_id') or reuse.get('corpus_state')):
            raise ValueError(
                '--corpus-id and --corpus-state require --api-url; '
                'local --retrieval-config runs cannot reuse a corpus'
            )
        cmd.extend(['--retrieval-config', str(retrieval_config_path)])
    return cmd


def make_apply_config_hook(apply_cmd):
    """Build a configure_candidate hook that applies candidate_config.json via an operator command."""
    argv = shlex.split(apply_cmd) if isinstance(apply_cmd, str) else list(apply_cmd)
    if not argv:
        raise ValueError('--apply-config-cmd must not be empty')

    def _apply(candidate, set_name, config_path):
        env = dict(os.environ)
        env.update({
            'QUIVR_CANDIDATE_CONFIG': str(config_path),
            'QUIVR_CANDIDATE_NAME': candidate.name,
            'QUIVR_CANDIDATE_PROFILE': candidate.profile,
            'QUIVR_CANDIDATE_SET': set_name,
        })
        subprocess.run([*argv, str(config_path)], cwd=ROOT, env=env, check=True)

    return _apply


def make_run_py_runner(*, api_url=None, retrieval_pin=None, cache_dir, timing_limit='10',
                       ingest_timeout=5400, stall=600, configure_candidate=None):
    """Create a runner that applies candidate settings, invokes scripts/eval/run.py, and extracts metrics."""
    applied_candidate = {'name': None}

    def _runner(candidate, set_name, reuse, run_dir):
        run_dir = pathlib.Path(run_dir)
        run_dir.mkdir(parents=True, exist_ok=True)
        config_path = run_dir / 'candidate_config.json'
        config_path.write_text(
            json.dumps({'embedder': candidate.embedder, 'candidate': asdict(candidate),
                        'retrieval_config': candidate.to_retrieval_config()}, indent=2) + '\n'
        )
        retrieval_config_path = None
        if retrieval_pin is not None:
            retrieval_config_path = write_retrieval_pin(
                run_dir / 'retrieval_pin.json',
                candidate,
                manifest=retrieval_pin['manifest'],
                endpoint=retrieval_pin['endpoint'],
                secret_names=retrieval_pin.get('secret_names', ()),
            )
        if configure_candidate is not None and applied_candidate['name'] != candidate.name:
            configure_candidate(candidate, set_name, config_path)
            applied_candidate['name'] = candidate.name
        if api_url and reuse.get('corpus_state') is not None:
            pathlib.Path(reuse['corpus_state']).parent.mkdir(parents=True, exist_ok=True)
        cmd = build_eval_run_command(
            candidate, set_name, reuse,
            api_url=api_url,
            retrieval_config_path=retrieval_config_path,
            out_dir=run_dir,
            cache_dir=cache_dir,
            ingest_timeout=ingest_timeout,
            stall=stall,
        )
        subprocess.run(cmd, cwd=ROOT, check=True)
        report = json.loads((run_dir / 'report.json').read_text())
        return extract_set_measurement(report, set_name, preferred_profile=candidate.profile,
                                       timing_limit=timing_limit)
    return _runner


def aggregate_candidate(candidate, measurements, sets):
    """Aggregate per-set measurements into candidate-level quality and latency metrics."""
    by_set = {m.set_name: m for m in measurements}
    missing = [name for name in sets if name not in by_set]
    ndcgs, p50s, p95s, hydrations = [], [], [], []
    total_failures = 0
    per_set = {}
    for name in sets:
        m = by_set.get(name)
        if m is None:
            continue
        if type(m.failures) is not int or m.failures < 0:
            raise ValueError(f'invalid failure count for set {name!r}: {m.failures!r}')
        per_set[name] = asdict(m)
        total_failures += m.failures
        if _finite_number(m.ndcg_at_10):
            ndcgs.append(float(m.ndcg_at_10))
        if _finite_number(m.p50_ms):
            p50s.append(float(m.p50_ms))
        if _finite_number(m.p95_ms):
            p95s.append(float(m.p95_ms))
        if _finite_number(m.hydrate_p50_ms):
            hydrations.append(float(m.hydrate_p50_ms))

    n = len(sets)
    complete = (
        not missing
        and total_failures == 0
        and len(ndcgs) == n
        and len(p95s) == n
        and len(hydrations) == n
    )
    return {
        'name': candidate.name,
        'config': asdict(candidate),
        'retrieval_config': candidate.to_retrieval_config(),
        'complete': complete,
        'missing_sets': missing,
        'ndcg_at_10': round(sum(ndcgs) / len(ndcgs), 6) if len(ndcgs) == n and n else None,
        'p50_ms': round(sum(p50s) / len(p50s), 3) if len(p50s) == n and n else None,
        'p95_ms': round(sum(p95s) / len(p95s), 3) if len(p95s) == n and n else None,
        'max_p95_ms': round(max(p95s), 3) if len(p95s) == n and n else None,
        'hydrate_p50_ms': round(sum(hydrations) / len(hydrations), 3) if len(hydrations) == n and n else None,
        'max_hydrate_p50_ms': round(max(hydrations), 3) if len(hydrations) == n and n else None,
        'failures': total_failures,
        'sets': per_set,
    }


def evaluate_gate(record, champion_ndcg, thresholds=GateThresholds()):
    """Evaluate keep/discard gate: ndcg@10 >= 0.99 * champion, worst-set p95_ms < 400 & hydrate_p50_ms < 10."""
    reasons = []
    failures = record.get('failures', 0)
    if failures:
        reasons.append(f'query_failures ({failures})')
    if not record.get('complete') or not _finite_number(champion_ndcg) or champion_ndcg <= 0:
        if not reasons:
            reasons.append('incomplete_metrics')
        return {'decision': 'discard', 'kept': False, 'ndcg_ratio': None,
                'quality_ok': False, 'latency_ok': False, 'hydrate_ok': False, 'reasons': reasons}
    ndcg = record['ndcg_at_10']
    p95 = record['max_p95_ms'] if record.get('max_p95_ms') is not None else record['p95_ms']
    hydrate = (record['max_hydrate_p50_ms']
               if record.get('max_hydrate_p50_ms') is not None else record['hydrate_p50_ms'])
    ratio = ndcg / champion_ndcg
    quality_ok = ndcg >= thresholds.min_ndcg_ratio * champion_ndcg
    latency_ok = p95 < thresholds.max_p95_ms
    hydrate_ok = hydrate < thresholds.max_hydrate_p50_ms
    if not quality_ok:
        reasons.append(f'ndcg@10 {ndcg:.4f} < {thresholds.min_ndcg_ratio:.2f}x champion ({thresholds.min_ndcg_ratio * champion_ndcg:.4f})')
    if not latency_ok:
        reasons.append(f'max_p95_ms {p95:.1f} >= {thresholds.max_p95_ms:.1f}')
    if not hydrate_ok:
        reasons.append(f'max_hydrate_p50_ms {hydrate:.1f} >= {thresholds.max_hydrate_p50_ms:.1f}')
    kept = quality_ok and latency_ok and hydrate_ok
    return {
        'decision': 'keep' if kept else 'discard',
        'kept': kept,
        'ndcg_ratio': round(ratio, 6),
        'quality_ok': quality_ok,
        'latency_ok': latency_ok,
        'hydrate_ok': hydrate_ok,
        'reasons': reasons,
    }


def compute_pareto_frontier(records):
    """Return Pareto-optimal candidate records (maximize ndcg_at_10, minimize p95_ms), fastest first."""
    eligible = [
        record for record in records
        if record.get('complete') and _finite_number(record.get('ndcg_at_10')) and _finite_number(record.get('p95_ms'))
    ]
    frontier = []
    for candidate in eligible:
        dominated = any(
            other is not candidate
            and other['ndcg_at_10'] >= candidate['ndcg_at_10']
            and other['p95_ms'] <= candidate['p95_ms']
            and (other['ndcg_at_10'] > candidate['ndcg_at_10'] or other['p95_ms'] < candidate['p95_ms'])
            for other in eligible
        )
        if not dominated:
            frontier.append(candidate)
    frontier.sort(key=lambda item: (item['p95_ms'], -item['ndcg_at_10'], item['name']))
    return frontier


def run_sweep(candidates, sets, runner, *, corpus_reuse, champion_name=None,
              champion_ndcg=None, thresholds=GateThresholds(), out_dir=None,
              embedder=MANDATORY_EMBEDDER):
    """Execute the full Pareto sweep over candidates and sets, returning the summary dict."""
    _require_embedder(embedder)
    if not candidates:
        raise ValueError('at least one sweep candidate is required')
    if not sets:
        raise ValueError('at least one evaluation set is required')
    for candidate in candidates:
        _require_embedder(candidate.embedder)
        _validate_safe_component(candidate.name, 'candidate name')
    for set_name in sets:
        _validate_safe_component(set_name, 'evaluation set')
    _validate_champion_selection(candidates, champion_name, champion_ndcg)

    out_path = pathlib.Path(out_dir) if out_dir is not None else None
    runs_root = (out_path / 'runs').resolve() if out_path is not None else None
    records = []
    for candidate in candidates:
        measurements = []
        for set_name in sets:
            reuse = corpus_reuse[set_name]
            run_dir = None
            if runs_root is not None:
                run_dir = (runs_root / candidate.name / set_name).resolve()
                if not run_dir.is_relative_to(runs_root):
                    raise ValueError(f'unsafe run directory for candidate {candidate.name!r}')
            raw = runner(candidate, set_name, reuse, run_dir)
            if isinstance(raw, SetMeasurement):
                measurement = raw
            elif isinstance(raw, dict):
                measurement = extract_set_measurement(raw, set_name, preferred_profile=candidate.profile)
            else:
                raise TypeError('runner must return a SetMeasurement or a run.py report dict')
            if measurement.corpus_id and reuse.get('corpus_state') is not None and not reuse.get('corpus_id'):
                reuse['corpus_id'] = measurement.corpus_id
            measurements.append(measurement)
        records.append(aggregate_candidate(candidate, measurements, sets))

    if champion_ndcg is None:
        champ_record = next(r for r in records if r['name'] == champion_name) if champion_name else records[0]
        champion_name = champ_record['name']
        champion_ndcg = champ_record['ndcg_at_10']
    else:
        champion_name = champion_name or 'external-champion'

    frontier = compute_pareto_frontier(records)
    frontier_names = {record['name'] for record in frontier}
    for record in records:
        record['pareto_optimal'] = record['name'] in frontier_names
        record['gate'] = evaluate_gate(record, champion_ndcg, thresholds)

    kept_records = [record for record in records if record['gate']['kept']]
    kept_records.sort(key=lambda item: (item['max_p95_ms'], item['p95_ms'], -item['ndcg_at_10'], item['name']))
    recommended = kept_records[0]['name'] if kept_records else None

    summary = {
        'embedder': MANDATORY_EMBEDDER,
        'sets': list(sets),
        'generated_at': datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='seconds'),
        'corpus_reuse': {
            name: {
                'corpus_id': info.get('corpus_id'),
                'corpus_state': str(info['corpus_state']) if info.get('corpus_state') else None,
            }
            for name, info in corpus_reuse.items()
        },
        'champion': {'name': champion_name, 'ndcg_at_10': champion_ndcg},
        'thresholds': asdict(thresholds),
        'pareto_frontier': [record['name'] for record in frontier],
        'kept_candidates': [record['name'] for record in kept_records],
        'recommended': recommended,
        'candidates': records,
    }
    if out_path is not None:
        write_summary(out_path, summary)
    return summary


def _fmt(value, digits=4):
    return '—' if value is None else f'{value:.{digits}f}'


def render_markdown(summary):
    """Render a concise Markdown Pareto frontier and gate summary."""
    champion = summary['champion']
    thresholds = summary['thresholds']
    lines = [
        '# Retrieval Quality vs Latency Pareto Sweep',
        '',
        f"- **Embedder:** `{summary['embedder']}`",
        f"- **Eval sets:** {', '.join(f'`{name}`' for name in summary['sets'])}",
        f"- **Champion:** `{champion['name']}` (nDCG@10 = `{_fmt(champion['ndcg_at_10'], 4)}`)",
        f"- **Keep gate:** `ndcg@10 >= {thresholds['min_ndcg_ratio']:.2f} * champion`, "
        f"`max_p95_ms < {thresholds['max_p95_ms']:.0f}`, `max_hydrate_p50_ms < {thresholds['max_hydrate_p50_ms']:.0f}`, `failures == 0`",
        f"- **Pareto frontier:** {', '.join(f'`{name}`' for name in summary['pareto_frontier']) or 'none'}",
        f"- **Recommended (`keep`, lowest worst-set p95):** `{summary['recommended']}`" if summary['recommended'] else '- **Recommended (`keep`, lowest worst-set p95):** none',
        '',
        '## All candidates',
        '',
        '| Candidate | Reranker | top_k | max_chars | Cascade | nDCG@10 | vs Champ | p50 ms | p95 ms (max) | Hydrate p50 ms (max) | Pareto | Decision | Reasons |',
        '| --- | --- | ---: | ---: | --- | ---: | ---: | ---: | ---: | ---: | --- | --- | --- |',
    ]
    for record in summary['candidates']:
        cfg = record['config']
        gate = record['gate']
        cascade = (f"3-tier (med={cfg['cascade_medium_top_k']}@{cfg['cascade_medium_max_doc_chars']})"
                   if cfg['adaptive_cascade'] else 'off')
        ratio = '—' if gate['ndcg_ratio'] is None else f"{gate['ndcg_ratio'] * 100:.2f}%"
        pareto = 'yes' if record['pareto_optimal'] else 'no'
        reasons = '; '.join(gate['reasons']) if gate['reasons'] else '—'
        p95_cell = f"{_fmt(record['p95_ms'], 1)} ({_fmt(record['max_p95_ms'], 1)})"
        hyd_cell = f"{_fmt(record['hydrate_p50_ms'], 1)} ({_fmt(record['max_hydrate_p50_ms'], 1)})"
        lines.append(
            f"| `{record['name']}` | `{cfg['rerank_model']}` | {cfg['rerank_top_k']} | "
            f"{cfg['rerank_max_doc_chars']} | {cascade} | {_fmt(record['ndcg_at_10'], 4)} | {ratio} | "
            f"{_fmt(record['p50_ms'], 1)} | {p95_cell} | {hyd_cell} | "
            f"{pareto} | **{gate['decision']}** | {reasons} |"
        )

    frontier_by_name = {record['name']: record for record in summary['candidates']}
    lines += [
        '',
        '## Pareto-optimal frontier (fastest to highest nDCG@10)',
        '',
        '| Candidate | Reranker | nDCG@10 | p95 ms (max) | Hydrate p50 ms (max) | Decision |',
        '| --- | --- | ---: | ---: | ---: | --- |',
    ]
    for name in summary['pareto_frontier']:
        record = frontier_by_name[name]
        lines.append(
            f"| `{name}` | `{record['config']['rerank_model']}` | {_fmt(record['ndcg_at_10'], 4)} | "
            f"{_fmt(record['p95_ms'], 1)} ({_fmt(record['max_p95_ms'], 1)}) | "
            f"{_fmt(record['hydrate_p50_ms'], 1)} ({_fmt(record['max_hydrate_p50_ms'], 1)}) | **{record['gate']['decision']}** |"
        )

    lines += [
        '',
        '## Per-set breakdown',
        '',
        '| Candidate | Set | nDCG@10 | p50 ms | p95 ms | Hydrate p50 ms | Failures |',
        '| --- | --- | ---: | ---: | ---: | ---: | ---: |',
    ]
    for record in summary['candidates']:
        for set_name in summary['sets']:
            entry = record['sets'].get(set_name)
            if entry is None:
                lines.append(f"| `{record['name']}` | `{set_name}` | — | — | — | — | — |")
            else:
                lines.append(
                    f"| `{record['name']}` | `{set_name}` | {_fmt(entry['ndcg_at_10'], 4)} | "
                    f"{_fmt(entry['p50_ms'], 1)} | {_fmt(entry['p95_ms'], 1)} | "
                    f"{_fmt(entry['hydrate_p50_ms'], 1)} | {entry['failures']} |"
                )
    return '\n'.join(lines) + '\n'


def write_summary(out_dir, summary):
    """Write pareto_summary.json and pareto_summary.md into out_dir."""
    out_path = pathlib.Path(out_dir)
    out_path.mkdir(parents=True, exist_ok=True)
    (out_path / 'pareto_summary.json').write_text(
        json.dumps(summary, indent=2, allow_nan=False, ensure_ascii=False) + '\n'
    )
    (out_path / 'pareto_summary.md').write_text(render_markdown(summary))
    return out_path / 'pareto_summary.json', out_path / 'pareto_summary.md'


def parse_args(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument('--sets', default=','.join(DEFAULT_SETS),
                        help='comma-separated public eval sets (default: miracl-fr,mldr-fr,xpqa-fr,scifact)')
    parser.add_argument('--api-url', help='Quivr API base URL (requires QUIVR_EVAL_API_KEY)')
    parser.add_argument('--apply-config-cmd',
                        help='operator command executed with candidate_config.json before each live --api-url candidate')
    parser.add_argument('--retrieval-manifest',
                        help='local retrieval plugin manifest for scripts/eval/run.py --retrieval-config runs')
    parser.add_argument('--retrieval-endpoint',
                        help='local retrieval plugin HTTP(S) endpoint paired with --retrieval-manifest')
    parser.add_argument('--retrieval-secret-name', action='append', default=[],
                        help='environment variable name forwarded in generated --retrieval-config secret_names')
    parser.add_argument('--embedder', default=MANDATORY_EMBEDDER,
                        help='mandatory embedder identifier (only google/embeddinggemma-2 is accepted)')
    parser.add_argument('--corpus-id', action='append',
                        help='reused corpus ID (single value for one set, or set=corpus_id pairs)')
    parser.add_argument('--corpus-state', action='append',
                        help='reused corpus state directory, JSON file (one set), or set=path pairs')
    parser.add_argument('--candidates-file', help='optional JSON file listing SweepCandidate dicts')
    parser.add_argument('--reranker-endpoint', action='append',
                        help='optional model=https://.../rerank overrides')
    parser.add_argument('--champion', help='candidate name serving as champion baseline (default: first candidate)')
    parser.add_argument('--champion-ndcg', type=float, help='explicit champion nDCG@10 override in (0, 1]')
    parser.add_argument('--min-ndcg-ratio', type=float, default=0.99, help='minimum ndcg@10 ratio vs champion')
    parser.add_argument('--max-p95-ms', type=float, default=400.0, help='maximum allowed worst-set p95 latency (ms)')
    parser.add_argument('--max-hydrate-p50-ms', type=float, default=10.0, help='maximum allowed worst-set hydration p50 (ms)')
    parser.add_argument('--timing-limit', default='10', help='limit bucket from run.py time_by_limit (default: 10)')
    parser.add_argument('--ingest-timeout', type=int, default=5400, help='seconds for initial corpus ingestion')
    parser.add_argument('--stall', type=int, default=600, help='seconds without vector progress before failing')
    parser.add_argument('--cache', default=str(ROOT / '.scratch/eval/cache'))
    parser.add_argument('--out', default=str(ROOT / '.scratch/eval/pareto'
                                             / datetime.datetime.now(datetime.timezone.utc).strftime('%Y%m%dT%H%M%SZ')))
    parser.add_argument('--dry-run', action='store_true',
                        help='print resolved sets, corpus reuse map, and candidate matrix without executing eval runs')
    return parser.parse_args(argv)


def main(argv=None):
    options = parse_args(argv)
    _require_embedder(options.embedder)
    sets = tuple(name.strip() for name in options.sets.split(',') if name.strip())
    unknown = [name for name in sets if name not in public_sets.SETS]
    if not sets or unknown:
        raise SystemExit(f'pareto_sweep: unknown or empty sets: {", ".join(unknown) or "(empty)"}')
    endpoints = parse_key_value_map(options.reranker_endpoint, label='--reranker-endpoint')
    for model, url in endpoints.items():
        _validate_http_url(url, f'--reranker-endpoint ({model})')
    candidates = (load_candidates(options.candidates_file, endpoints=endpoints)
                  if options.candidates_file else default_candidates(endpoints=endpoints))
    _validate_champion_selection(candidates, options.champion, options.champion_ndcg)
    out_dir = pathlib.Path(options.out)
    local_mode = bool(options.retrieval_manifest or options.retrieval_endpoint) and not options.api_url
    corpus_reuse = resolve_corpus_reuse(
        sets,
        corpus_ids=options.corpus_id,
        corpus_states=options.corpus_state,
        default_state_dir=None if local_mode else out_dir / 'corpus-state',
    )
    thresholds = GateThresholds(
        min_ndcg_ratio=options.min_ndcg_ratio,
        max_p95_ms=options.max_p95_ms,
        max_hydrate_p50_ms=options.max_hydrate_p50_ms,
    )
    if options.dry_run:
        plan = {
            'embedder': MANDATORY_EMBEDDER,
            'sets': list(sets),
            'corpus_reuse': {
                name: {'corpus_id': info['corpus_id'],
                       'corpus_state': str(info['corpus_state']) if info['corpus_state'] else None}
                for name, info in corpus_reuse.items()
            },
            'champion': {'name': options.champion or candidates[0].name, 'ndcg_at_10': options.champion_ndcg},
            'thresholds': asdict(thresholds),
            'candidates': [asdict(candidate) for candidate in candidates],
        }
        print(json.dumps(plan, indent=2))
        return plan
    if ci_guard.in_ci():
        raise SystemExit('pareto_sweep: live measurements run locally only; use --dry-run in CI')
    retrieval_pin = None
    if options.retrieval_manifest or options.retrieval_endpoint:
        retrieval_pin = {
            'manifest': options.retrieval_manifest,
            'endpoint': options.retrieval_endpoint,
            'secret_names': list(options.retrieval_secret_name or ()),
        }
    configure_candidate = make_apply_config_hook(options.apply_config_cmd) if options.apply_config_cmd else None
    validate_live_execution(
        candidates,
        api_url=options.api_url,
        configure_candidate=configure_candidate,
        retrieval_pin=retrieval_pin,
        corpus_reuse=corpus_reuse,
    )
    if options.api_url and not os.environ.get('QUIVR_EVAL_API_KEY'):
        raise SystemExit('pareto_sweep: QUIVR_EVAL_API_KEY is required with --api-url')
    runner = make_run_py_runner(
        api_url=options.api_url,
        retrieval_pin=retrieval_pin,
        cache_dir=options.cache,
        timing_limit=options.timing_limit,
        ingest_timeout=options.ingest_timeout,
        stall=options.stall,
        configure_candidate=configure_candidate,
    )
    summary = run_sweep(
        candidates, sets, runner,
        corpus_reuse=corpus_reuse,
        champion_name=options.champion,
        champion_ndcg=options.champion_ndcg,
        thresholds=thresholds,
        out_dir=out_dir,
        embedder=options.embedder,
    )
    print(f'Pareto sweep summary: {out_dir / "pareto_summary.md"}', flush=True)
    return summary


if __name__ == '__main__':
    main()
