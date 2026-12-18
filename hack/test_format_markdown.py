"""Run: pre-commit run mdformat-wrapper-tests --hook-stage manual --all-files."""

from contextlib import redirect_stderr
import importlib.util
import io
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location(
    "wrapper", Path(__file__).with_name("format-markdown.py")
)
wrapper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(wrapper)


class MarkdownFormattingTest(unittest.TestCase):
    def test_formatting(self):
        cases = [
            (
                "keps/123-test/README.md",
                b"# Title\n\n<!-- toc -->\n\n- [Old](#old)\n\n<!-- /toc -->\n\n## New\n",
                b"# Title\n\n<!-- toc -->\n\n- [New](#new)\n\n<!-- /toc -->\n\n## New\n",
            ),
            (
                "keps/NNNN-template/README.md",
                b"# Title\n\n<!-- toc -->\n\n- [Section](#section)\n\n<!-- /toc -->\n\n## Section\n",
                b"# Title\n\n<!-- toc -->\n\n- [Section](#section)\n\n<!-- /toc -->\n\n## Section\n",
            ),
            (
                "keps/123-empty/README.md",
                b"# Title\n\n<!-- toc -->\n\n<!-- /toc -->\n\n## Section\n",
                b"# Title\n\n<!-- toc -->\n\n- [Section](#section)\n\n<!-- /toc -->\n\n## Section\n",
            ),
            (
                "keps/123-formatting/README.md",
                b"# Title\n\nA **bold**   sentence.\n",
                b"# Title\n\nA **bold** sentence.\n",
            ),
            (
                "docs/ordinary file.md",
                b"# Title\n\nA **bold**   sentence.\n",
                b"# Title\n\nA **bold** sentence.\n",
            ),
        ]
        with tempfile.TemporaryDirectory() as directory:
            for filename, original, expected in cases:
                with self.subTest(filename=filename):
                    path = Path(directory, filename)
                    path.parent.mkdir(parents=True, exist_ok=True)
                    path.write_bytes(original)
                    original_mtime = path.stat().st_mtime_ns
                    for _ in range(2):
                        with redirect_stderr(io.StringIO()) as errors:
                            self.assertEqual(wrapper.main([str(path)]), 0)
                        self.assertEqual(path.read_bytes(), expected)
                        self.assertEqual(errors.getvalue(), "")
                    if original == expected:
                        self.assertEqual(path.stat().st_mtime_ns, original_mtime)

    def test_formatter_failure_preserves_original(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory, "keps", "README.md")
            path.parent.mkdir()
            original = b"<!-- toc -->\n\n<!-- /toc -->\n"
            path.write_bytes(original)
            copies = []

            def fail(command, *, check):
                copy = Path(command[-1])
                copies.append(copy)
                self.assertNotEqual(copy, path)
                self.assertEqual(
                    copy.read_bytes(),
                    b"<!-- mdformat-toc start --slug=github --no-anchors --maxlevel=5 --minlevel=2 -->\n\n<!-- mdformat-toc end -->\n",
                )
                copy.write_bytes(b"partial formatter output")
                return subprocess.CompletedProcess(command, 1)

            with patch.object(wrapper.subprocess, "run", side_effect=fail):
                self.assertEqual(wrapper.main([str(path)]), 1)
            self.assertEqual(path.read_bytes(), original)
            self.assertFalse(copies[0].exists())


if __name__ == "__main__":
    unittest.main()
