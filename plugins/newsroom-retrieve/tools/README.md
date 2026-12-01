# Local CPU French-to-English translation

`translate_fr_en.py` is an experiment sidecar for `photo_bm25_translation_endpoint`.
Download the [OPUS-MT fr-en 2020-02-26 checkpoint](https://object.pouta.csc.fi/OPUS-MT-models/fr-en/opus-2020-02-26.zip)
(CC BY 4.0). Verify the archive SHA-256
`9bfe937fd2bf1467b6a31ab1730870d4057bd171bd2c5d8083af5528cadbe770`
and extract it into `MODEL_DIR/opus`.

Install `ctranslate2==4.9.1`, `sentencepiece==0.2.3` and
`lingua-language-detector==2.1.1` in a Python virtual environment. Convert the
checkpoint and start the sidecar:

```sh
ct2-marian-converter --model_path "$MODEL_DIR"/opus/*.npz \
  --vocab_paths "$MODEL_DIR"/opus/*.vocab.yml \
  --output_dir "$MODEL_DIR/ct2" --quantization int8
python tools/translate_fr_en.py "$MODEL_DIR" 18952
```

Set `photo_bm25_translation_endpoint` to `http://127.0.0.1:18952/translate`
for a plugin in the same network namespace. The endpoint accepts
`{"query":"…","target_language":"en"}` and returns `{"translation":"…"}`.
An empty translation preserves native retrieval. Start the sidecar before
enabling the setting. The rerank inference endpoints require no changes.
