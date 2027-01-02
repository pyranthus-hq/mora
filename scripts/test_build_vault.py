#!/usr/bin/env python3
"""Tests for scripts/bench/agent-ab/build_vault.py with a stand-in `mora`."""
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).resolve().parent / "bench" / "agent-ab" / "build_vault.py"


class BuildVaultTest(unittest.TestCase):
    def build(self, config="exit 0", write="echo 'id: mem_1'"):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            mora = root / "bin" / "mora"
            mora.parent.mkdir()
            mora.write_text(f'#!/bin/sh\ncase "$1" in\nconfig) {config} ;;\nwrite) {write} ;;\nesac\n')
            mora.chmod(0o755)
            world = root / "world.json"
            world.write_text(json.dumps({"memories": [{"title": "a"}, {"title": "b"}]}))
            env = {**os.environ, "PATH": f"{mora.parent}{os.pathsep}{os.environ['PATH']}"}
            return subprocess.run([sys.executable, str(SCRIPT), str(world), str(root / "sandbox")],
                                  env=env, capture_output=True, text=True)

    def test_counts_saved_notes(self):
        r = self.build()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("built 2/2", r.stdout)

    def test_refused_policy_stops_the_build(self):
        r = self.build(config="echo 'refused here' >&2; exit 1")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("refused here", r.stderr)
        self.assertNotIn("built", r.stdout)

    def test_release_without_the_setting_still_builds(self):
        r = self.build(config="echo 'unknown config key \"mcp-write-policy\"' >&2; exit 1")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("built 2/2", r.stdout)

    def test_held_notes_do_not_count(self):
        r = self.build(write="""echo '{"schema": "mora.write", "proposal": {"id": "p_1"}}'""")
        self.assertIn("built 0/2", r.stdout)
        self.assertIn("held, not saved", r.stderr)


if __name__ == "__main__":
    unittest.main()
