"""Local French-to-English query translation for the working-split experiment."""
import json
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

import ctranslate2
import sentencepiece
from lingua import Language, LanguageDetectorBuilder

model_dir = Path(sys.argv[1])
port = int(sys.argv[2])
detector = LanguageDetectorBuilder.from_languages(
    Language.ENGLISH, Language.FRENCH
).with_minimum_relative_distance(0.1).build()
source = sentencepiece.SentencePieceProcessor(model_file=str(model_dir / "opus/source.spm"))
target = sentencepiece.SentencePieceProcessor(model_file=str(model_dir / "opus/target.spm"))
translator = ctranslate2.Translator(
    str(model_dir / "ct2"), device="cpu", compute_type="int8", intra_threads=2
)


counts = {"translated": 0, "passthrough": 0}

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/counts":
            self.send_error(404)
            return
        self.send_json(counts)

    def send_json(self, answer):
        body = json.dumps(answer).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        length = int(self.headers.get("Content-Length", 0))
        if self.path != "/translate" or not 0 < length <= 16384:
            self.send_error(400)
            return
        payload = json.loads(self.rfile.read(length))
        query = payload["query"]
        if payload["target_language"] != "en" or not isinstance(query, str):
            self.send_error(400)
            return
        language = detector.detect_language_of(query)
        translation = ""
        if language == Language.FRENCH:
            tokens = source.encode(query, out_type=str)
            [result] = translator.translate_batch(
                [tokens], beam_size=2, max_input_length=256, max_decoding_length=128
            )
            translation = target.decode(result.hypotheses[0])
        counts["translated" if translation else "passthrough"] += 1
        self.send_json({"translation": translation})

    def log_message(self, fmt, *args):
        pass


with HTTPServer(("127.0.0.1", port), Handler) as server:
    print("Local CPU translation ready", flush=True)
    server.serve_forever()
