"""Owner of make check's concurrent runner and of make check-changed's group selection."""
import contextlib
import io
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest import mock

import check

class RecordingPool:
    """Stands in for the thread pool: records its size and units, then runs them in order."""
    made = []

    def __init__(self, max_workers):
        self.max_workers, self.units = max_workers, []
        RecordingPool.made.append(self)

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def map(self, fn, units):
        self.units = list(units)
        return [fn(unit) for unit in self.units]


class Concurrent(unittest.TestCase):
    def test_every_unit_runs_and_reports_with_the_first_declared_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            programs = {
                'first': 'print("first guard")',
                'broken': 'import sys; print("broken guard"); sys.exit(3)',
                'second': 'print("second guard")',
                'fails': 'import sys; print("group failure"); sys.exit(5)',
                'skipped': 'open(r"%s", "w")' % (root / 'skipped-ran'),
            }
            groups = {'guards': ['first', 'broken', 'second'], 'tests': ['fails', 'skipped']}
            output = io.StringIO()
            RecordingPool.made.clear()
            with mock.patch.object(check, 'GROUPS', groups), mock.patch.object(check, 'REPORTS', root / 'reports'), \
                    mock.patch.object(check, 'target_command', lambda group, target: [sys.executable, '-c', programs[target]]), \
                    mock.patch.object(check.concurrent.futures, 'ThreadPoolExecutor', RecordingPool), \
                    mock.patch.dict('os.environ', {'GITHUB_ACTIONS': ''}), contextlib.redirect_stdout(output):
                code = check.run_concurrently(['guards', 'tests'], jobs=4)
            [pool] = RecordingPool.made
            self.assertEqual(pool.max_workers, 4)
            self.assertEqual([targets for _, _, targets in pool.units], [['first'], ['broken'], ['second'], ['fails', 'skipped']],
                             'each guard is its own unit; any other group is one unit')
            self.assertEqual(code, 3, 'the first failure in declared order sets the exit code')
            steps = json.loads((root / 'reports/guards.json').read_text())['steps']
            self.assertEqual([(s['target'], s['exit_code']) for s in steps], [('first', 0), ('broken', 3), ('second', 0)])
            steps = json.loads((root / 'reports/tests.json').read_text())['steps']
            self.assertEqual([(s['target'], s['exit_code']) for s in steps], [('fails', 5)])
            self.assertFalse((root / 'skipped-ran').exists(), 'a group still stops at its first failed target')
            text = output.getvalue()
            for line in ('first guard', 'second guard', 'broken guard', 'group failure', 'check: failed: broken, tests'):
                self.assertIn(line, text)
            self.assertTrue((root / 'reports/check-guards-broken.log').read_text().startswith('broken guard'))


class Changed(unittest.TestCase):
    def test_selected_ci_groups_map_to_local_groups_and_uncommitted_paths_count(self):
        import ci_select
        seen = []

        def select(paths):
            seen.append(paths)
            return {'groups': ['guards', 'go', 'eval-2', 'sdk-go'], 'reason': 'affected paths', 'full': False}

        with mock.patch.object(ci_select, 'changed_paths', return_value=['internal/a.go']), \
                mock.patch.object(ci_select, 'select', select), \
                mock.patch.object(check.subprocess, 'check_output', side_effect=[b'docs/b.md\0', b'new.txt\0']), \
                contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(check.changed_groups('origin/main'), ['guards', 'go', 'eval', 'sdk-go'])
        self.assertEqual(seen, [['docs/b.md', 'internal/a.go', 'new.txt']])
        with mock.patch.object(ci_select, 'changed_paths', return_value=None), \
                mock.patch.object(ci_select, 'select', select), contextlib.redirect_stdout(io.StringIO()):
            check.changed_groups('missing-ref')
        self.assertIsNone(seen[-1], 'an unknown base leaves the full selection to ci_select')


if __name__ == '__main__':
    unittest.main()
