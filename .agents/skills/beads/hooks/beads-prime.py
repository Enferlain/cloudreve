import json
import shutil
import subprocess
import sys
from pathlib import Path


def main() -> None:
    try:
        event = json.load(sys.stdin)
    except Exception:
        event = {}

    workspaces = event.get("workspacePaths") or []
    repo_root = workspaces[0] if workspaces else event.get("cwd")
    bd_bin = shutil.which("bd") or "/home/imi/.local/bin/bd"

    if not repo_root or not (Path(repo_root) / ".beads").exists() or not Path(bd_bin).exists():
        print(json.dumps({"injectSteps": []}))
        return

    try:
        result = subprocess.run(
            [bd_bin, "prime"],
            cwd=repo_root,
            capture_output=True,
            text=True,
            timeout=25,
        )
    except Exception as exc:
        print(json.dumps({"injectSteps": []}))
        print(f"beads-prime hook error: {exc}", file=sys.stderr)
        return

    if result.returncode == 0 and result.stdout.strip():
        print(
            json.dumps(
                {
                    "injectSteps": [
                        {
                            "systemMessage": {
                                "systemMessage": result.stdout,
                            }
                        }
                    ]
                }
            )
        )
    else:
        print(json.dumps({"injectSteps": []}))
        if result.stderr:
            print(result.stderr, file=sys.stderr)


if __name__ == "__main__":
    main()
