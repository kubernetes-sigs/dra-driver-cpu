#!/usr/bin/env python3

"""
Format Markdown while keeping the KEP-specific TOC markers.

To test the wrapper using pre-commit's isolated Python environment (which includes
mdformat and its plugins), run from the repository root:

```bash
pre-commit run mdformat-wrapper-tests --hook-stage manual --all-files
```

System Python need not have mdformat installed; pre-commit supplies the same
pinned dependencies as the formatting hook. Use --all-files so pre-commit tests
your working copy instead of temporarily stashing unstaged edits.
"""

from pathlib import Path
import subprocess
import sys
import tempfile


TOC_START = b"<!-- toc -->"
TOC_END = b"<!-- /toc -->"
FORMAT_START = (
    b"<!-- mdformat-toc start --slug=github --no-anchors --maxlevel=5 --minlevel=2 -->"
)
FORMAT_END = b"<!-- mdformat-toc end -->"


def main(paths):
    for filename in paths:
        path = Path(filename)
        command = [sys.executable, "-m", "mdformat"]
        if "keps" not in path.parts:
            result = subprocess.run(command + [filename], check=False)
            if result.returncode:
                return result.returncode
            continue

        original = path.read_bytes()
        source = original.replace(TOC_START, FORMAT_START).replace(TOC_END, FORMAT_END)
        # The formatter plugin needs its own markers, which must not reach the KEP.
        with tempfile.TemporaryDirectory() as directory:
            copy = Path(directory, path.name)
            copy.write_bytes(source)
            result = subprocess.run(command + [str(copy)], check=False)
            if result.returncode:
                return result.returncode
            formatted = copy.read_bytes()
        formatted = formatted.replace(FORMAT_START, TOC_START).replace(
            FORMAT_END, TOC_END
        )
        if formatted != original:
            path.write_bytes(formatted)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
