"""Build a disposable worker overlay for the archive latency measurement.

Delays wrap real calls at their acquisition boundaries. No changes are made
to the checkout or to the regular engine build.
"""
import argparse
import json
import re
from pathlib import Path


def build_overlay(source, output):
    original = source.resolve() / "internal/connectors"
    output = output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    replacements = {}
    stages = ("Grant", "Upload", "Verify", "Accept")
    wrapped = {stage: 0 for stage in stages}
    for name in ("acquire.go", "acquire_batch.go", "timing.go"):
        path = original / name
        code = path.read_text()
        changed = code
        for stage in stages:
            changed, count = re.subn(
                rf"a\.measure\(((?:rc\.)?timing), stage{stage}\)",
                rf"archiveLatencyMeasure(ctx, a, \1, stage{stage})",
                changed,
            )
            wrapped[stage] += count
        if path.name == "acquire.go":
            def delay_fetch(match):
                return f"""page, err := {match[1]}
            if err == nil && len(page.Items) > 0 {{
                archiveLatencyWait(ctx, 1800*time.Millisecond)
            }}
            return page, err"""

            changed, count = re.subn(r"(?:return )(connector\.Fetch\(ctx, FetchRequest\{[^\n]+\}\))",
                                     delay_fetch, changed)
            if count != 1:
                raise ValueError("expected one acquisition fetch boundary")
        if path.name == "timing.go":
            if '"context"' not in changed:
                changed = changed.replace('import (', 'import (\n "context"', 1)
            changed += """

// A 100-item bulk page has four groups of 25, each with four waves at
// concurrency eight. The acceptance delay is once per group.
func archiveLatencyMeasure(ctx context.Context, a Acquirer, timing *pageTimings, stage timingStage) func() {
    done := a.measure(timing, stage)
    switch stage {
    case stageGrant:
        archiveLatencyWait(ctx, 62500*time.Microsecond)
    case stageUpload:
        archiveLatencyWait(ctx, 106250*time.Microsecond)
    case stageVerify:
        archiveLatencyWait(ctx, 212500*time.Microsecond)
    case stageAccept:
        archiveLatencyWait(ctx, 187500*time.Microsecond)
    }
    return done
}

func archiveLatencyWait(ctx context.Context, delay time.Duration) {
    timer := time.NewTimer(delay)
    defer timer.Stop()
    select {
    case <-timer.C:
    case <-ctx.Done():
    }
}
"""
        if changed != code:
            copy = output / path.name
            copy.write_text(changed)
            replacements[str(path)] = str(copy)
    missing = [stage for stage, count in wrapped.items() if count == 0]
    if missing:
        raise ValueError(f"missing acquisition call boundaries: {', '.join(missing)}")
    overlay = output / "overlay.json"
    overlay.write_text(json.dumps({"Replace": replacements}, indent=2) + "\n")
    return overlay


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    print(build_overlay(args.source, args.output))
