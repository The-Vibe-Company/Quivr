"""Time the complete local check and its isolated CI groups, using only the stdlib."""
import argparse
import concurrent.futures
import hashlib
import json
import importlib
import importlib.util
import os
from pathlib import Path
import subprocess
import sys
import threading
import time
import unittest

import gotest

ROOT = Path(__file__).resolve().parent.parent
REPORTS = Path(os.environ.get('QUIVR_CHECK_REPORTS', ROOT / '.scratch' / 'check'))
GROUPS = {
    'guards': ['docs', 'denylist', 'infrastructure-check', 'migrations', 'image-context', 'plugin-boundary', 'conformance-validate'],
    'contracts': ['contracts'],
    'go': ['test-go'],
    'python': ['test-python'],
    'eval': ['test-eval'],
    'sdk-python': ['test-sdk-python'],
    'sdk-go': ['test-sdk-go'],
}
LOCAL_GROUPS = tuple(GROUPS)
# Guards only read the checkout (builds and installs go to temporary directories), so their
# targets run side by side; every other group is one unit that runs its targets in order.
CONCURRENT_GROUPS = {'guards'}
EVAL_SHARDS = 3
CI_GROUPS = []
for group in LOCAL_GROUPS:
    if group == 'eval':
        for index in range(1, EVAL_SHARDS + 1):
            name = f'eval-{index}'
            GROUPS[name] = GROUPS[group]
            CI_GROUPS.append(name)
    else:
        CI_GROUPS.append(group)


def save(name, report):
    REPORTS.mkdir(parents=True, exist_ok=True)
    (REPORTS / f'{name}.json').write_text(json.dumps(report, indent=2) + '\n')


def target_command(group, target):
    command = ['make', '--no-print-directory', target]
    if group.startswith('eval-'):
        command.append(f'eval-shard={group.removeprefix("eval-")}/{EVAL_SHARDS}')
    return command


def run_targets(group):
    """Keep the command's output on the run page and record each target, even on failure."""
    steps = []
    code = 0
    for target in GROUPS[group]:
        started = time.monotonic()
        print(f'::group::{target}' if os.environ.get('GITHUB_ACTIONS') else f'check: {target}', flush=True)
        code = subprocess.call(target_command(group, target), cwd=ROOT)
        steps.append({'target': target, 'seconds': round(time.monotonic() - started, 3), 'exit_code': code})
        save(group, {'steps': steps})
        if os.environ.get('GITHUB_ACTIONS'):
            print('::endgroup::', flush=True)
        if code:
            break
    return code


def run_concurrently(groups, jobs):
    """Run groups side by side, and the read-only guards target by target, each into its own log.

    A unit is one guard target or one whole group, whose targets keep their order and stop at its
    first failure. Every unit runs to the end, so one pass reports every failing unit. Each log is
    printed whole when its unit finishes; the exit code is the first failure in declared order."""
    units = []
    for group in groups:
        if group in CONCURRENT_GROUPS:
            units += [(target, group, [target]) for target in GROUPS[group]]
        else:
            units.append((group, group, GROUPS[group]))
    steps = {group: {} for group in groups}
    lock = threading.Lock()
    ci = os.environ.get('GITHUB_ACTIONS')
    REPORTS.mkdir(parents=True, exist_ok=True)

    def run(unit):
        _, group, targets = unit
        code = 0
        for target in targets:
            log = REPORTS / f'check-{group}-{target}.log'
            started = time.monotonic()
            with log.open('w') as output:
                code = subprocess.call(target_command(group, target), cwd=ROOT, stdin=subprocess.DEVNULL,
                                       stdout=output, stderr=subprocess.STDOUT)
            seconds = round(time.monotonic() - started, 3)
            with lock:
                steps[group][target] = {'target': target, 'seconds': seconds, 'exit_code': code}
                save(group, {'steps': [steps[group][t] for t in GROUPS[group] if t in steps[group]]})
                header = f'{target} ({seconds:.1f}s, exit code {code})'
                print(f'::group::{header}' if ci else f'check: {header}, log {log}', flush=True)
                sys.stdout.write(log.read_text(errors='replace'))
                if ci:
                    print('::endgroup::')
                sys.stdout.flush()
            if code:
                break
        return code

    print(f'check: {len(units)} units, up to {jobs} at a time: {", ".join(u[0] for u in units)} '
          '(jobs=1 streams them in order)', flush=True)
    with concurrent.futures.ThreadPoolExecutor(max_workers=jobs) as pool:
        codes = list(pool.map(run, units))
    failed = [unit[0] for unit, code in zip(units, codes) if code]
    if failed:
        print(f'check: failed: {", ".join(failed)}', flush=True)
    return next((code for code in codes if code), 0)


def changed_groups(base):
    """The check groups CI would select for this branch: its commits since base and uncommitted files."""
    import ci_select
    committed = ci_select.changed_paths(base)
    if committed is None:
        paths = None
    else:
        def git(*args):
            out = subprocess.check_output(['git', *args, '-z'], cwd=ROOT)
            return [name for name in out.decode('utf-8', errors='surrogateescape').split('\0') if name]
        # Both names of a staged rename, like changed_paths, plus untracked files.
        paths = sorted(set(committed + git('diff', '--name-only', '--no-renames', 'HEAD')
                           + git('ls-files', '--others', '--exclude-standard')))
    selection = ci_select.select(paths)
    groups = [group for group in LOCAL_GROUPS
              if any(g == group or (group == 'eval' and g.startswith('eval-')) for g in selection['groups'])]
    print(f'check: {len(paths) if paths is not None else "unknown"} changed paths since {base} '
          f'({selection["reason"]}{", full" if selection["full"] else ""}): {", ".join(groups)}', flush=True)
    return groups


class TimedResult(unittest.TextTestResult):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.timings = []

    def startTest(self, test):
        self.started = time.monotonic()
        super().startTest(test)

    def stopTest(self, test):
        self.timings.append({'test': test.id(), 'seconds': round(time.monotonic() - self.started, 3)})
        super().stopTest(test)


def test_cases(suite):
    for test in suite:
        if isinstance(test, unittest.TestSuite):
            yield from test_cases(test)
        else:
            yield test


def shard_argument(value):
    try:
        index, total = map(int, value.split('/'))
        if 1 <= index <= total:
            return index, total
    except ValueError:
        pass
    raise argparse.ArgumentTypeError('use INDEX/TOTAL with 1 <= INDEX <= TOTAL')


def jobs_argument(value):
    try:
        if int(value) >= 1:
            return int(value)
    except ValueError:
        pass
    raise argparse.ArgumentTypeError('use a positive number of jobs')


def run_unittest(directory, module=None, preload=(), shard=None):
    # Match unittest's discover/module import paths; keep one process for the suite's fixtures.
    sys.path.insert(0, str(ROOT))
    sys.path.insert(0, str(Path.cwd()))
    # Environment-admission tests may clear os.environ; initialize optional runtimes first.
    for name in preload:
        if importlib.util.find_spec(name) is not None:
            importlib.import_module(name)
    suite = (unittest.defaultTestLoader.loadTestsFromName(module) if module else
             unittest.defaultTestLoader.discover(directory, pattern='test_*.py'))
    if shard:
        index, total = shard
        # Stable IDs partition every test exactly once; keep discovery order for class fixtures.
        suite = unittest.TestSuite(test for test in test_cases(suite)
                                   if int(hashlib.sha256(test.id().encode()).hexdigest(), 16)
                                   % total == index - 1)
    selected = [test.id() for test in test_cases(suite)]
    result = unittest.TextTestRunner(verbosity=2, resultclass=TimedResult).run(suite)
    failures = [{'test': test.id(), 'excerpt': text[-4000:]} for test, text in result.failures + result.errors]
    failures += [{'test': test.id(), 'excerpt': 'Unexpected success for an expected failure'}
                 for test in result.unexpectedSuccesses]
    suffix = f'-shard{shard[0]}of{shard[1]}' if shard else ''
    resolved = Path(directory).resolve()
    try:
        label = resolved.relative_to(ROOT.resolve()).as_posix()
    except ValueError:
        label = str(resolved)
    save('unittest-' + (module or label).replace('/', '-') + suffix,
         {'tests': result.timings, 'failures': failures, 'count': result.testsRun,
          'selected_tests': selected, 'skipped': len(result.skipped), 'successful': result.wasSuccessful()})
    return 0 if result.wasSuccessful() else 1


def run_go(directory):
    REPORTS.mkdir(parents=True, exist_ok=True)
    name = 'go-' + directory.replace('/', '-').replace('.', 'root')
    log, events = REPORTS / f'{name}.log', REPORTS / f'{name}.jsonl'
    log.write_text('')
    events.write_text('')
    failures = []
    code = 0
    try:
        result = gotest.run(os.environ.get('GO', 'go'), ['./...'], ROOT / directory,
                            os.environ.copy(), log, events)
    except gotest.Failed as error:
        result, failures, code = error.results, error.failures, 1
    print(log.read_text(), end='', flush=True)
    save(name, {'tests': result.tests() if result else [], 'failures': failures})
    return code


def summary():
    lines = ['## Quick check', '', '| Target | Seconds | Exit code |', '| --- | ---: | ---: |']
    tests, failures = [], []
    for path in sorted(REPORTS.glob('*.json')):
        report = json.loads(path.read_text())
        for step in report.get('steps', []):
            lines.append(f"| {step['target']} | {step['seconds']:.1f} | {step['exit_code']} |")
        tests.extend(report.get('tests', []))
        failures.extend(report.get('failures', []))
    if failures:
        lines += ['', '### Failed tests']
        for failure in failures:
            lines += ['', f"**{failure['test']}**", '```text', failure['excerpt'], '```']
    lines += ['', '### Slowest tests', '', '| Test | Seconds |', '| --- | ---: |']
    for test in sorted(tests, key=lambda t: t['seconds'] or 0, reverse=True)[:20]:
        lines.append(f"| {test['test'].replace('|', '/')} | {test['seconds'] or 0:.3f} |")
    text = '\n'.join(lines) + '\n'
    print(text)
    if os.environ.get('GITHUB_STEP_SUMMARY'):
        with open(os.environ['GITHUB_STEP_SUMMARY'], 'a') as output:
            output.write(text)
    return 0


def main():
    global REPORTS
    parser = argparse.ArgumentParser(description=__doc__)
    action = parser.add_mutually_exclusive_group()
    action.add_argument('--group', choices=GROUPS)
    action.add_argument('--unittest', metavar='DIRECTORY')
    action.add_argument('--go', metavar='DIRECTORY')
    action.add_argument('--summary', action='store_true')
    action.add_argument('--changed', metavar='BASE', help='Run only the groups CI selects for changes since BASE')
    parser.add_argument('--module')
    parser.add_argument('--shard', type=shard_argument, help='Run one stable INDEX/TOTAL partition of unittest IDs')
    parser.add_argument('--preload', action='append', default=[],
                        help='Initialize an installed optional module before test discovery')
    parser.add_argument('--output', type=Path, default=REPORTS, help='Directory for timing reports and logs')
    parser.add_argument('--jobs', type=jobs_argument, default=os.cpu_count() or 1,
                        help='Units run at once (default: CPU count); 1 streams every target in order and stops at the first failure')
    args = parser.parse_args()
    REPORTS = args.output
    os.environ['QUIVR_CHECK_REPORTS'] = str(REPORTS.resolve())
    if args.unittest:
        return run_unittest(args.unittest, args.module, args.preload, args.shard)
    if args.go:
        return run_go(args.go)
    if args.summary:
        return summary()
    # A new gate never displays test reports left over from an earlier run.
    if REPORTS.exists():
        for path in REPORTS.glob('*'):
            if path.is_file() and path.suffix in ('.json', '.jsonl', '.log'):
                path.unlink()
    groups = [args.group] if args.group else changed_groups(args.changed) if args.changed else LOCAL_GROUPS
    if args.jobs > 1 and (len(groups) > 1 or any(g in CONCURRENT_GROUPS for g in groups)):
        return run_concurrently(groups, args.jobs)
    for group in groups:
        code = run_targets(group)
        if code:
            return code
    return 0


if __name__ == '__main__':
    sys.exit(main())
