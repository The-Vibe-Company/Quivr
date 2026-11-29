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

# Each target is a tiny Python program: the two guards meet before either exits, so a runner that
# ran them one after another would fail them both on the meeting's deadline instead of hanging.
MEET = '''import pathlib, sys, time
mine, other = pathlib.Path(sys.argv[1]), pathlib.Path(sys.argv[2])
mine.touch()
deadline = time.monotonic() + 20
while not other.exists():
    if time.monotonic() > deadline:
        sys.exit('ran alone')
    time.sleep(0.01)
print('met', mine.name)
'''


class Concurrent(unittest.TestCase):
    def test_every_unit_runs_and_reports_with_the_first_declared_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            meet = root / 'meet.py'
            meet.write_text(MEET)
            programs = {
                'first': [str(meet), str(root / 'first'), str(root / 'second')],
                'second': [str(meet), str(root / 'second'), str(root / 'first')],
                'broken': ['-c', 'import sys; print("broken guard"); sys.exit(3)'],
                'fails': ['-c', 'import sys; print("group failure"); sys.exit(5)'],
                'skipped': ['-c', 'open(r"%s", "w")' % (root / 'skipped-ran')],
            }
            groups = {'guards': ['first', 'broken', 'second'], 'tests': ['fails', 'skipped']}
            output = io.StringIO()
            with mock.patch.object(check, 'GROUPS', groups), mock.patch.object(check, 'REPORTS', root / 'reports'), \
                    mock.patch.object(check, 'target_command', lambda group, target: [sys.executable, *programs[target]]), \
                    mock.patch.dict('os.environ', {'GITHUB_ACTIONS': ''}), contextlib.redirect_stdout(output):
                code = check.run_concurrently(['guards', 'tests'], jobs=4)
            self.assertEqual(code, 3, 'the first failure in declared order sets the exit code')
            steps = json.loads((root / 'reports/guards.json').read_text())['steps']
            self.assertEqual([(s['target'], s['exit_code']) for s in steps], [('first', 0), ('broken', 3), ('second', 0)])
            steps = json.loads((root / 'reports/tests.json').read_text())['steps']
            self.assertEqual([(s['target'], s['exit_code']) for s in steps], [('fails', 5)])
            self.assertFalse((root / 'skipped-ran').exists(), 'a group still stops at its first failed target')
            text = output.getvalue()
            for line in ('met first', 'met second', 'broken guard', 'group failure', 'check: failed: broken, tests'):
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
