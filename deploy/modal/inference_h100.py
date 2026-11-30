"""Unified single-H100 inference server: EmbeddingGemma 2 and Qwen3-Reranker in one CUDA context.

Importing this file never launches compute. Local SDK: modal==1.6.1. Deploy from the repository
root with `modal deploy deploy/modal/inference_h100.py`. The legacy `embeddinggemma.py` and
`reranker.py` apps are untouched and keep working.

Hard ceiling: ONE H100 in total. `@app.cls` pins `gpu="H100"`, `min_containers=1` and
`max_containers=1`; `INFERENCE_MAX_CONTAINERS` above 1 (or any GPU other than one H100) raises at
import so a deploy can never burst past it. The embedder is always BF16 (there is no precision
knob); only the reranker may opt into FP8.

Routes (all need `Authorization: Bearer $INFERENCE_API_KEY`, held only by the CPU gateway):
  POST /v1/embeddings  OpenAI-style, text and images; `encoding_format` "float" (default) or
                       "base64" (little-endian float32); lane by `priority` field or
                       `X-Quivr-Priority` header: "live" (L0), "async" (L1), "bulk" (L2). Without
                       either, a single input is live and any multi-input batch is bulk.
  POST /rerank         TEI-compatible, always lane L0.
  POST /v1/rerank-multimodal  opt-in (MM_RERANKER_MODEL): {query, instruction?, documents: [{text?,
                       image_base64? | image: {data, media_type?}}] (1-32), max_image_edge?, raw_score?}
                       -> the /rerank response shape plus `mode` per document; yes/no logit margins of
                       Qwen3-VL-Reranker in ONE lane-L0 slice. 503 `multimodal_reranker_disabled` when off.
  POST /v1/classify    one `article`, 1-64 `alerts`, optional `instruction`, `role_order`
                       ("canonical" | "article_first") and Platt `calibration_a` (> 0) /
                       `calibration_b`; returns `score` = sigmoid(a * raw_margin + b) and
                       `raw_margin` per alert, in input order, from the already-loaded reranker
                       weights (no extra VRAM). Lane L1. `article_first` shares one instruction +
                       article token prefix across alerts, so all alerts are one slice and its KV
                       cache is computed once. An article too long for the window is cut on the
                       right (never the instruction or an alert) instead of failing.
  GET  /metrics        Prometheus text: lane_queue_wait_ms{lane}, bulk_token_budget,
                       gpu_busy_ratio{lane}, l2_backpressure_429_total (+ queue depth).
  GET  /health         readiness; never wakes the GPU.

One GPU thread runs bounded slices in strict L0 > L1 > L2 order. Bulk embeds from different
requests pool into length buckets (64/128/256/384/512/640) under `bulk_token_budget`, which a
closed loop halves when L0's p95 queue wait passes 10 ms and regrows by 10%. A full bulk queue
returns HTTP 429 with Retry-After. Image and joint text+image slices keep their own throughput
estimate, a 4,096-token floor and at most 16 items. Aging keeps L0 bursts from starving the others: an L1 head
queued for 500 ms (L2: 2 s) runs ahead of L0, one slice at a time, never two in a row. While the
GPU thread runs one embed slice, a single CPU thread tokenizes / patch-preprocesses the next queued
embed slice (1-deep prefetch). That held slice keeps its place as the head of its lane: an L0
arrival still goes first and preprocesses inline, never waiting for the held slice's CPU work. Slice timing targets (15-20 ms) and the VRAM footprint are
design targets that have NOT been measured on a live H100; confirm them at rollout.

Settings (environment at deploy time): INFERENCE_MIN_CONTAINERS (default 1),
INFERENCE_MAX_CONTAINERS (default 1, never above 1), RERANKER_MODEL (Qwen3-Reranker-4B or 0.6B),
RERANKER_QUANT ("bf16" default or "fp8": torchao W8A8, unverified; compare rankings with bf16
before enabling), MM_RERANKER_MODEL ("off" default, or Qwen/Qwen3-VL-Reranker-2B: Apache-2.0, +4.26 GB
BF16 weights co-located in the same container and CUDA context; ~16-19 GB of 80 GB in total). Create secret `quivr-inference` with `INFERENCE_API_KEY`, as for the legacy apps.
"""
import os
import pathlib
import sys

import modal

ROOT = pathlib.Path(__file__).resolve().parent
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

import inference_h100_core as core  # noqa: E402 - needs ROOT on sys.path

GPU = 'H100'
EMBEDDER = ('google/embeddinggemma-2', '914f7f89142e33e77833254d9c9b90c3cef7303b', 'apache-2.0')
RERANKERS = {
    'Qwen/Qwen3-Reranker-4B': ('22e683669bc0f0bd69640a1354a6d0aebcfeede5', 'apache-2.0', 4096),
    'Qwen/Qwen3-Reranker-0.6B': ('e61197ed45024b0ed8a2d74b80b4d909f1255473', 'apache-2.0', 4096),
}
RERANKER_MODEL = os.environ.get('RERANKER_MODEL', 'Qwen/Qwen3-Reranker-4B')
if RERANKER_MODEL not in RERANKERS:
    raise ValueError('RERANKER_MODEL must be Qwen/Qwen3-Reranker-4B or Qwen/Qwen3-Reranker-0.6B')
RERANKER_REVISION, RERANKER_LICENSE, RERANKER_MAX_TOKENS = RERANKERS[RERANKER_MODEL]
RERANKER_QUANT = os.environ.get('RERANKER_QUANT', 'bf16')
if RERANKER_QUANT not in ('bf16', 'fp8'):
    raise ValueError('RERANKER_QUANT must be bf16 or fp8')
# Opt-in multimodal (photo + caption) reranker, co-located on the same single H100. "off" loads nothing
# and keeps every existing route byte-identical; POST /v1/rerank-multimodal then answers 503.
MM_RERANKERS = {
    'Qwen/Qwen3-VL-Reranker-2B': ('4bd860ac4f15ad1897a214615cccc700f8f71818', 'apache-2.0'),
}
MM_RERANKER_MODEL = os.environ.get('MM_RERANKER_MODEL', 'off')
if MM_RERANKER_MODEL != 'off' and MM_RERANKER_MODEL not in MM_RERANKERS:
    raise ValueError('MM_RERANKER_MODEL must be off or Qwen/Qwen3-VL-Reranker-2B')
MM_RERANKER_ENABLED = MM_RERANKER_MODEL != 'off'
MM_RERANKER_REVISION, MM_RERANKER_LICENSE = MM_RERANKERS.get(MM_RERANKER_MODEL, (None, None))
MIN_CONTAINERS, MAX_CONTAINERS = core.validate_container_limits(
    int(os.environ.get('INFERENCE_MIN_CONTAINERS', '1')),
    int(os.environ.get('INFERENCE_MAX_CONTAINERS', '1')))
core.validate_gpu_spec(GPU)
MAX_BATCH_TOKENS = 12288  # reranker padded-token budget per forward pass
MAX_BATCH_SIZE = 32


def cache_model(model, revision, license_id, local_dir, ignore_patterns=None, allow_patterns=None):
    from huggingface_hub import ModelCard, hf_hub_download, snapshot_download
    card = ModelCard.load(hf_hub_download(model, 'README.md', revision=revision))
    if card.data.license != license_id:
        raise ValueError('pinned model card licence does not match the expected licence')
    snapshot_download(model, revision=revision, local_dir=local_dir,
                      ignore_patterns=ignore_patterns, allow_patterns=allow_patterns)


def _local_files(image):
    for name in ('embedding_api.py', 'reranker_api.py', 'inference_h100_core.py'):
        image = image.add_local_file(ROOT / name, f'/root/{name}', copy=True)
    return image


app = modal.App('quivr-inference')
_gpu_image = (modal.Image.debian_slim(python_version='3.12')
              .pip_install('torch==2.8.0', 'torchvision==0.23.0', index_url='https://download.pytorch.org/whl/cu126')
              .pip_install('sentence-transformers==6.1.0', 'transformers==5.19.0',
                           'sentencepiece==0.2.1', 'pillow==13.0.0'))
if RERANKER_QUANT == 'fp8':
    _gpu_image = _gpu_image.pip_install('torchao==0.13.0')
gpu_image = (
    _local_files(_gpu_image)
    .env({'HF_HOME': '/opt/huggingface', 'HF_HUB_DISABLE_TELEMETRY': '1', 'TOKENIZERS_PARALLELISM': 'false'})
    .run_function(cache_model, args=(EMBEDDER[0], EMBEDDER[1], EMBEDDER[2], '/models/embedder',
                                     ['*.bin', '*.h5', '*.msgpack', '*.ot', 'onnx/*']))
    .run_function(cache_model, args=(RERANKER_MODEL, RERANKER_REVISION, RERANKER_LICENSE, '/models/reranker',
                                     None, ['README.md', '*.json', '*.txt', '*.model', '*.safetensors']))
    )
if MM_RERANKER_ENABLED:
    gpu_image = gpu_image.run_function(
        cache_model, args=(MM_RERANKER_MODEL, MM_RERANKER_REVISION, MM_RERANKER_LICENSE, '/models/mm_reranker',
                           None, ['README.md', '*.json', '*.txt', '*.jinja', '*.safetensors', '1_LogitScore/*']))
DEPLOY_ENV = {
    'RERANKER_MODEL': RERANKER_MODEL,
    'RERANKER_QUANT': RERANKER_QUANT,
    'MM_RERANKER_MODEL': MM_RERANKER_MODEL,
}
gpu_image = gpu_image.env({
    'HF_HUB_OFFLINE': '1', 'TRANSFORMERS_OFFLINE': '1', 'TOKENIZERS_PARALLELISM': 'true',
    **DEPLOY_ENV,
})


def _cache_seq_length(cache):
    if hasattr(cache, 'get_seq_length'):
        return cache.get_seq_length()
    if isinstance(cache, tuple) and cache and isinstance(cache[0], tuple) and cache[0]:
        return cache[0][0].shape[-2]
    return None


def _expand_prefix_cache(base_cache, batch_size):
    import copy
    if base_cache is None:
        return None
    if hasattr(base_cache, 'batch_repeat_interleave'):
        cache = copy.deepcopy(base_cache)
        cache.batch_repeat_interleave(batch_size)
        return cache
    if isinstance(base_cache, tuple):
        return tuple(tuple(t.expand(batch_size, *t.shape[1:]).contiguous() for t in layer) for layer in base_cache)
    return None


def _to_cuda_bf16(value):
    """Move tensors (in nested mappings, lists and tuples) to CUDA, preserving input dtypes.

    Floating inputs such as `pixel_values` stay float32 on H2D (matching `SentenceTransformer.encode`)
    so the vision encoder casts internally without quantizing normalized pixels before patch
    projection; verified on H100 to lift joint text+image cosine parity from 0.99982 to 0.999999.
    """
    import collections.abc

    import torch
    if isinstance(value, torch.Tensor):
        return value.to('cuda', non_blocking=True)
    if isinstance(value, collections.abc.Mapping):
        return {key: _to_cuda_bf16(item) for key, item in value.items()}
    if isinstance(value, list):
        return [_to_cuda_bf16(item) for item in value]
    if isinstance(value, tuple):
        return tuple(_to_cuda_bf16(item) for item in value)
    return value


# One container, one CUDA context, many concurrent requests: a single scheduler thread owns the GPU.
@app.cls(image=gpu_image, gpu=GPU, cpu=8, memory=32768, timeout=90,
         min_containers=MIN_CONTAINERS, max_containers=MAX_CONTAINERS, scaledown_window=300)
@modal.concurrent(max_inputs=256)
class Inference:
    @modal.enter()
    def load(self):
        import concurrent.futures

        import torch
        from huggingface_hub import ModelCard
        from sentence_transformers import SentenceTransformer
        from transformers import AutoModelForCausalLM, AutoTokenizer
        from reranker_api import QWEN_PREFIX, QWEN_SUFFIX

        for directory, license_id in (('/models/embedder', EMBEDDER[2]), ('/models/reranker', RERANKER_LICENSE)):
            if ModelCard.load(f'{directory}/README.md').data.license != license_id:
                raise ValueError('baked model card licence does not match the expected licence')
        # The embedder is BF16 only: cosine fidelity against the BF16 reference must stay >= 0.9999.
        # The torchvision image-processor backend cut CPU preprocess by 38% (bs=16 images, H100) with
        # BF16 cosine >= 0.999999 against the PIL default and no cold-start cost.
        self.embedder = SentenceTransformer('/models/embedder', device='cuda', local_files_only=True,
                                            config_kwargs={'audio_config': None},
                                            model_kwargs={'dtype': torch.bfloat16},
                                            processor_kwargs={'backend': 'torchvision'})
        self.embedder.to(dtype=torch.bfloat16)
        torch.set_float32_matmul_precision('high')
        self.tokenizer = AutoTokenizer.from_pretrained('/models/reranker', local_files_only=True,
                                                       trust_remote_code=False)
        self.tokenizer.padding_side = 'left'
        self.prefix = self.tokenizer.encode(QWEN_PREFIX, add_special_tokens=False)
        self.suffix = self.tokenizer.encode(QWEN_SUFFIX, add_special_tokens=False)
        self.label_ids = [self.tokenizer.convert_tokens_to_ids(label) for label in ('no', 'yes')]
        self.reranker = AutoModelForCausalLM.from_pretrained(
            '/models/reranker', local_files_only=True, trust_remote_code=False, use_safetensors=True,
            dtype=torch.bfloat16).to('cuda').eval()
        if RERANKER_QUANT == 'fp8':
            from torchao.quantization import Float8DynamicActivationFloat8WeightConfig, PerRow, quantize_
            quantize_(self.reranker, Float8DynamicActivationFloat8WeightConfig(granularity=PerRow()),
                      filter_fn=lambda module, name: isinstance(module, torch.nn.Linear) and 'lm_head' not in name)
        self.mm_reranker = self.mm_processor = None
        if MM_RERANKER_ENABLED:
            self._load_mm_reranker()
        self.embed_tokenizer = getattr(self.embedder, 'tokenizer', None)
        self.gpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='cuda')
        self._init_preprocess_worker()
        self.frontend = None

    def _load_mm_reranker(self):
        """Load the opt-in VL reranker next to the embedder and text reranker (same CUDA context)."""
        import json

        import torch
        from huggingface_hub import ModelCard
        from transformers import AutoModelForImageTextToText, AutoProcessor
        directory = '/models/mm_reranker'
        if ModelCard.load(f'{directory}/README.md').data.license != MM_RERANKER_LICENSE:
            raise ValueError('baked model card licence does not match the expected licence')
        self.mm_processor = AutoProcessor.from_pretrained(directory, local_files_only=True)
        self.mm_processor.tokenizer.padding_side = 'left'
        vocab = self.mm_processor.tokenizer.get_vocab()
        core.check_mm_label_ids(vocab.get('yes'), vocab.get('no'))
        score_config = pathlib.Path(directory, '1_LogitScore', 'config.json')
        if score_config.exists():
            core.check_mm_logit_score_config(json.loads(score_config.read_text()))
        self.mm_reranker = AutoModelForImageTextToText.from_pretrained(
            directory, local_files_only=True, use_safetensors=True, dtype=torch.bfloat16,
            attn_implementation='sdpa').to('cuda').eval()

    def _init_preprocess_worker(self):
        """One CPU thread that tokenizes / patch-preprocesses slice N+1 while the GPU runs slice N."""
        import concurrent.futures
        import threading
        self.cpu_thread = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix='preprocess')
        self.preprocess_lock = threading.Lock()  # held by the CPU prefetch while it preprocesses

    def _frontend(self):
        import asyncio
        if self.frontend is None:
            loop = asyncio.get_running_loop()

            async def execute(piece):
                return await loop.run_in_executor(self.gpu_thread, self._run_slice, piece.kind, piece.key,
                                                  piece.payloads, piece.prepared)

            async def prefetch(piece):
                return await loop.run_in_executor(self.cpu_thread, self._prefetch_slice, piece.key[0],
                                                  piece.payloads)

            self.frontend = core.InferenceFrontend(execute, estimate_tokens=core.estimate_tokens_by_bytes,
                                                   prefetch=prefetch)
        return self.frontend

    def _estimate_tokens(self, texts):
        return core.estimate_tokens_by_bytes(texts)

    # ---- CPU preprocess thread: tokenization and image patching, never CUDA -----------------

    @staticmethod
    def _embed_payloads(modality, payloads):
        if modality == 'joint':
            # `text` strictly before `image`: the prompt tokens follow <bos> (the legacy contract).
            return [{'text': payload['text'], 'image': payload['image']} for payload in payloads]
        return payloads

    def _preprocess(self, modality, payloads):
        """CPU features (a mapping of tensors) for the embedder, or None to fall back to `encode`.

        Runs on the CPU prefetch thread or inline on the GPU thread; it never touches CUDA.
        """
        import collections.abc
        preprocess = getattr(self.embedder, 'preprocess', None)
        if modality == 'text' and preprocess is None:
            preprocess = self.embedder.tokenize
        if preprocess is None:
            return None
        try:
            features = preprocess(payloads)
        except (TypeError, ValueError, KeyError, AttributeError, NotImplementedError):
            if modality == 'text':
                raise
            return None
        if not isinstance(features, collections.abc.Mapping):
            if modality == 'text':
                raise RuntimeError('unexpected text features')
            return None
        return features

    def _prefetch_slice(self, modality, payloads):
        """CPU thread: preprocess a queued slice while the GPU thread runs the previous one.

        Any failure (including a fast-tokenizer 'Already borrowed' clash with the GPU thread) only
        drops the prefetch: the slice is then preprocessed inline, exactly as without prefetch, so
        errors still reach the request from the same place. `None` features are kept as a miss.
        """
        with self.preprocess_lock:
            features = self._preprocess(modality, self._embed_payloads(modality, payloads))
        if features is None:
            raise LookupError('no prefetched features')  # inline path decides: encode() fallback
        return features

    def _preprocess_inline(self, modality, payloads):
        """GPU thread: preprocess without waiting on the CPU prefetch, unless the tokenizer clashes.

        The first attempt takes no lock, so a live (L0) slice never waits for an in-flight bulk
        prefetch. Only when the shared fast tokenizer reports a concurrent mutation does it retry
        once under the prefetch lock.
        """
        try:
            return self._preprocess(modality, payloads)
        except RuntimeError as error:
            if 'Already borrowed' not in str(error):
                raise
        with self.preprocess_lock:
            return self._preprocess(modality, payloads)

    # ---- GPU thread only: everything below runs inside the single CUDA thread -----------------

    def _run_slice(self, kind, key, payloads, prepared=None):
        import torch
        with torch.inference_mode():
            if kind == 'embed':
                return self._embed_slice(key[0], payloads, prepared)
            return [self._mm_score(request) if isinstance(request, core.MultimodalScoreRequest)
                    else self._score(request) for request in payloads]

    def _mm_score(self, request):
        """Yes-minus-no margins of Qwen3-VL-Reranker, one forward per padded-token-bounded batch.

        `use_cache=False` and `logits_to_keep=1` keep only the last position's logits (no KV cache, no
        full-vocabulary tensor per token). Images are already grid-snapped, so do_resize=False. The
        decoded images are closed here once scored.
        """
        try:
            if self.mm_reranker is None:
                raise RuntimeError('multimodal reranker is not loaded')
            prompts = [self.mm_processor.apply_chat_template(
                core.mm_messages(request.instruction, request.query, text, image is not None),
                tokenize=False, add_generation_prompt=True) for text, image in request.documents]
            items = list(range(len(request.documents)))
            estimates = [core.mm_estimate_tokens(text, image) for text, image in request.documents]

            def score_batch(indices):
                images = [request.documents[i][1] for i in indices if request.documents[i][1] is not None]
                kwargs = {'text': [prompts[i] for i in indices], 'padding': True, 'return_tensors': 'pt'}
                if images:
                    kwargs.update(images=images, do_resize=False)
                features = _to_cuda_bf16(dict(self.mm_processor(**kwargs)))
                logits = self.mm_reranker(**features, use_cache=False, logits_to_keep=1).logits[:, -1, :]
                return core.mm_margins(logits[:, [core.MM_NO_TOKEN_ID, core.MM_YES_TOKEN_ID]].float().tolist(),
                                       len(indices))

            from reranker_api import score_dynamic_batches
            return score_dynamic_batches(items, score_batch, max_batch_tokens=core.MM_MAX_BATCH_TOKENS,
                                         max_batch_size=core.MM_MAX_BATCH_SIZE,
                                         length_fn=estimates.__getitem__)
        finally:
            core.close_mm_images(request)

    def _embed_slice(self, modality, payloads, prepared=None):
        import numpy as np
        payloads = self._embed_payloads(modality, payloads)
        vectors = self._forward_bf16(modality, payloads, prepared)
        if vectors is None:
            vectors = self.embedder.encode(payloads, prompt='', batch_size=len(payloads), show_progress_bar=False,
                                           convert_to_numpy=True, normalize_embeddings=True)
            if vectors.shape != (len(payloads), core.emb.DIMENSIONS):
                raise RuntimeError('unexpected embedding shape')
            # float32 and row-wise L2 re-normalization remove bfloat16 norm jitter.
            vectors = np.ascontiguousarray(vectors, dtype='<f4')
            vectors /= np.maximum(np.linalg.norm(vectors, axis=1, keepdims=True), 1e-12)
        if not np.isfinite(vectors).all():
            raise RuntimeError('non-finite embeddings')
        return [row.tobytes() for row in vectors]

    def _forward_bf16(self, modality, payloads, prepared=None):
        """One direct BF16 forward pass: preprocess, move to CUDA, L2-normalize on the GPU.

        Text, image and joint slices skip SentenceTransformer.encode's per-call overhead.
        `prepared` holds CPU features already computed by the prefetch thread; otherwise the
        payloads are preprocessed here. Floating point inputs such as `pixel_values` keep their
        float32 dtype on H2D (see `_to_cuda_bf16`). Returns float32 rows, or None when this
        sentence-transformers build cannot preprocess the multimodal payloads, in which case the
        caller falls back to `encode`.
        """
        import numpy as np
        import torch
        features = prepared if prepared is not None else self._preprocess_inline(modality, payloads)
        if features is None:
            return None
        features = _to_cuda_bf16(features)
        embeddings = self.embedder(features)['sentence_embedding']
        if embeddings.shape != (len(payloads), core.emb.DIMENSIONS):
            raise RuntimeError('unexpected embedding shape')
        embeddings = torch.nn.functional.normalize(embeddings.float(), p=2, dim=1, eps=1e-12)
        return np.ascontiguousarray(embeddings.cpu().numpy(), dtype='<f4')

    def _prepare(self, request):
        """Token ids per pair, or None when even the instruction and an alert overflow the window."""
        from reranker_api import qwen_pair
        budget = RERANKER_MAX_TOKENS - len(self.prefix) - len(self.suffix)
        pairs = request.pairs
        if request.elastic is not None:
            side = 0 if request.elastic == 'query' else 1
            elastic = pairs[0][side]
            if any(pair[side] != elastic for pair in pairs):
                raise ValueError('elastic side must be shared by every pair')

            def build(text):
                return [qwen_pair(*((text, pair[1]) if side == 0 else (pair[0], text)), request.instruction)
                        for pair in pairs]

            def count(prompts):
                return [len(ids) for ids in self.tokenizer(prompts, add_special_tokens=False,
                                                           verbose=False)['input_ids']]

            fitted = core.fit_elastic_text(
                elastic, build, count,
                lambda text: self.tokenizer.encode(text, add_special_tokens=False),
                lambda ids: self.tokenizer.decode(ids, skip_special_tokens=False,
                                                  clean_up_tokenization_spaces=False),
                budget)
            if fitted is None:
                return None
            prompts, truncate = build(fitted), False
        else:
            self.tokenizer.truncation_side = request.direction
            prompts, truncate = [qwen_pair(query, text, request.instruction) for query, text in pairs], request.truncate
        bodies = self.tokenizer(prompts, add_special_tokens=False, truncation=truncate,
                                max_length=budget, verbose=False)['input_ids']
        return [{'input_ids': self.prefix + body + self.suffix} for body in bodies]

    def _build_prefix_cache(self, inputs):
        import torch
        from reranker_api import shared_token_prefix_len
        prefix_len = shared_token_prefix_len([pair['input_ids'] for pair in inputs], min_suffix_len=1)
        if prefix_len <= 0:
            return 0, None
        try:
            prefix_ids = torch.tensor([inputs[0]['input_ids'][:prefix_len]], dtype=torch.long, device='cuda')
            out = self.reranker(input_ids=prefix_ids, use_cache=True, logits_to_keep=1)
            base_cache = getattr(out, 'past_key_values', None)
            if base_cache is None or _cache_seq_length(base_cache) != prefix_len:
                return 0, None
            return prefix_len, base_cache
        except (RuntimeError, ValueError, TypeError, IndexError):
            return 0, None

    def _score_with_prefix(self, batch_inputs, prefix_len, base_cache):
        import torch
        suffix_inputs = [{'input_ids': pair['input_ids'][prefix_len:]} for pair in batch_inputs]
        suffix = self.tokenizer.pad(suffix_inputs, padding=True, return_tensors='pt').to('cuda')
        batch_size = suffix['input_ids'].shape[0]
        cache = _expand_prefix_cache(base_cache, batch_size)
        if cache is None or _cache_seq_length(cache) != prefix_len:
            return None
        prefix_mask = torch.ones((batch_size, prefix_len), dtype=suffix['attention_mask'].dtype, device='cuda')
        full_mask = torch.cat([prefix_mask, suffix['attention_mask']], dim=1)
        position_ids = full_mask.long().cumsum(-1) - 1
        position_ids.masked_fill_(full_mask == 0, 1)
        logits = self.reranker(input_ids=suffix['input_ids'], attention_mask=full_mask,
                               position_ids=position_ids[:, prefix_len:], past_key_values=cache,
                               use_cache=True, logits_to_keep=1).logits[:, -1, self.label_ids]
        return logits if tuple(logits.shape) == (batch_size, len(self.label_ids)) else None

    def _score_standard(self, batch_inputs):
        batch = self.tokenizer.pad(batch_inputs, padding=True, return_tensors='pt').to('cuda')
        return self.reranker(**batch, use_cache=False, logits_to_keep=1).logits[:, -1, self.label_ids]

    def _score(self, request):
        """Yes-minus-no margins for the pairs, or None when a pair exceeds the model window."""
        from reranker_api import logit_margin, score_dynamic_batches
        inputs = self._prepare(request)
        if inputs is None or any(len(pair['input_ids']) > RERANKER_MAX_TOKENS for pair in inputs):
            return None
        prefix_len, base_cache = self._build_prefix_cache(inputs)

        def score_batch(batch_inputs):
            nonlocal base_cache
            logits = None
            if base_cache is not None:
                try:
                    logits = self._score_with_prefix(batch_inputs, prefix_len, base_cache)
                except (RuntimeError, ValueError, TypeError, IndexError):
                    logits = None
                if logits is None:
                    base_cache = None
            if logits is None:
                logits = self._score_standard(batch_inputs)
            return [logit_margin(row) for row in logits.float().tolist()]

        return score_dynamic_batches(inputs, score_batch, max_batch_tokens=MAX_BATCH_TOKENS,
                                     max_batch_size=MAX_BATCH_SIZE)

    # ---- one remote call per HTTP request -----------------------------------------------------

    @modal.method()
    async def embed(self, items, lane):
        return await core.to_wire(self._frontend().embed(items, lane))

    @modal.method()
    async def rerank(self, request):
        return await core.to_wire(self._frontend().rerank(request))

    @modal.method()
    async def rerank_multimodal(self, request):
        return await core.to_wire(self._frontend().rerank_multimodal(request))

    @modal.method()
    async def classify(self, request):
        return await core.to_wire(self._frontend().classify(request))

    @modal.method()
    async def metrics(self):
        return await self._frontend().metrics()


# Authentication and validation run on CPU before any GPU dispatch; GPU containers never see the key.
web_image = _local_files(modal.Image.debian_slim(python_version='3.12')).env(DEPLOY_ENV)


@app.function(image=web_image,
              secrets=[modal.Secret.from_name('quivr-inference', required_keys=['INFERENCE_API_KEY'])],
              min_containers=1, max_containers=4, scaledown_window=300, timeout=90)
@modal.concurrent(max_inputs=64)
@modal.asgi_app()
def web():
    return core.create_app(os.environ['INFERENCE_API_KEY'], core.ModalBackend(Inference()),
                           embedder_revision=EMBEDDER[1], reranker_model=RERANKER_MODEL,
                           reranker_revision=RERANKER_REVISION,
                           mm_reranker_model=MM_RERANKER_MODEL if MM_RERANKER_ENABLED else None,
                           mm_reranker_revision=MM_RERANKER_REVISION)
