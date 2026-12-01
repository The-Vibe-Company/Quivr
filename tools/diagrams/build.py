"""Regenerate or check the public docs diagrams."""

import argparse
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile


ROOT = Path(__file__).resolve().parents[2]
SOURCES = ROOT / "docs/diagrams"
IMAGES = ROOT / "docs-site/images/diagrams"
MANIFEST = SOURCES / ".render-hashes.json"
SKILL = ROOT / ".agents/skills/design-excalidraw-tools/scripts"
SOURCE_SUFFIXES = (".excalidraw", ".alt.txt")
RENDERS = ((".png", ()), ("-dark.png", ("--dark",)))


def run(*args):
    subprocess.run(args, cwd=ROOT, check=True)


def check_names(folder, pattern, expected):
    actual = {path.name for path in folder.glob(pattern) if path.is_file()}
    for name in sorted(actual - expected):
        print(f"Unexpected diagram file: {(folder / name).relative_to(ROOT)}", file=sys.stderr)
    for name in sorted(expected - actual):
        print(f"Missing diagram file: {(folder / name).relative_to(ROOT)}", file=sys.stderr)
    return actual == expected


def canonicalize(scene):
    # Text metrics and curves can differ at the last float digits across Python versions.
    data = json.loads(scene.read_text(encoding="utf-8"),
                      parse_float=lambda value: round(float(value), 8) or 0.0)
    scene.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n", encoding="utf-8", newline="\n")


def render_hashes(generators, scenes, images):
    def digest(path):
        with path.open("rb") as file:
            return hashlib.file_digest(file, "sha256").hexdigest()

    results = {}
    for generator in generators:
        stem = generator.stem
        filenames = [stem + suffix for suffix, _ in RENDERS]
        results[stem] = {"scene": digest(scenes / (stem + ".excalidraw")),
                         **{name: digest(images / name) for name in filenames}}
    return json.dumps(results, indent=2, sort_keys=True) + "\n"


def build(check):
    generators = sorted(SOURCES.glob("*.py"))
    source_names = {gen.stem + suffix for gen in generators for suffix in SOURCE_SUFFIXES}
    image_names = {gen.stem + suffix for gen in generators for suffix, _ in RENDERS}
    if len(image_names) != len(generators) * len(RENDERS):
        raise ValueError("Diagram filenames collide. Choose a different generator name.")

    with tempfile.TemporaryDirectory(prefix="quivr-diagrams-") as temp:
        staging = Path(temp)
        current = True
        for generator in generators:
            scene = staging / (generator.stem + ".excalidraw")
            run(sys.executable, "-B", generator, "--out", scene)
            canonicalize(scene)
            run(sys.executable, "-B", SKILL / "lint_scene.py", scene, "--taste")
            for suffix in SOURCE_SUFFIXES:
                name = generator.stem + suffix
                generated = staging / name
                if not generated.is_file():
                    raise ValueError(f"{generator.name} did not generate {name}")
                if check:
                    committed = SOURCES / name
                    if committed.is_file() and committed.read_bytes() != generated.read_bytes():
                        print(f"Stale diagram file: {committed.relative_to(ROOT)}", file=sys.stderr)
                        current = False
            if not check:
                for suffix, flags in RENDERS:
                    run("node", SKILL / "render_scene.mjs", "--in", scene,
                        "--out", staging / (generator.stem + suffix), "--padding", "0", *flags)

        if check:
            for suffix in SOURCE_SUFFIXES:
                current = check_names(SOURCES, "*" + suffix,
                                      {name for name in source_names if name.endswith(suffix)}) and current
            current = check_names(IMAGES, "*.png", image_names) and current
            if current and (generators or MANIFEST.exists()):
                expected = render_hashes(generators, staging, IMAGES)
                if not MANIFEST.is_file() or MANIFEST.read_text(encoding="utf-8") != expected:
                    print("Diagram render hashes differ. Regenerate the PNGs together with their scenes.",
                          file=sys.stderr)
                    current = False
            if not current:
                print("Run make diagrams and remove any orphans.", file=sys.stderr)
            return 0 if current else 1

        hashes = render_hashes(generators, staging, staging)
        IMAGES.mkdir(parents=True, exist_ok=True)
        for name in sorted(source_names):
            shutil.copyfile(staging / name, SOURCES / name)
        for name in sorted(image_names):
            shutil.copyfile(staging / name, IMAGES / name)
        if generators or MANIFEST.exists():
            MANIFEST.write_text(hashes, encoding="utf-8", newline="\n")
    return 0


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="check sources and filenames without rendering")
    args = parser.parse_args()
    try:
        raise SystemExit(build(args.check))
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(str(error))
