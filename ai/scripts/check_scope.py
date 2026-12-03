"""Fail if the PR changes anything outside the AI-owned directory."""
import argparse
import subprocess


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", default="origin/dev")
    args = parser.parse_args()
    raw = subprocess.check_output(["git", "diff", "--name-only", "-z", f"{args.base}...HEAD"])
    paths = [name.decode("utf-8") for name in raw.split(b"\0") if name]
    foreign = [name for name in paths if not name.startswith("ai/")]
    if foreign:
        raise SystemExit("Foreign modules in PR:\n" + "\n".join(foreign))
    print(f"Scope OK: {len(paths)} changed paths, all under ai/")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
