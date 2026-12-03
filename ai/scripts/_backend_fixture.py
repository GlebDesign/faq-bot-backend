"""Read-only Go consumer fixture; never copy files into the working backend module."""
import os
import shutil
import subprocess
import tarfile
import tempfile
from contextlib import contextmanager
from pathlib import Path

from faq_ai.contracts import PROTO, FIXTURE, sha256_lf, verify_contracts


ROOT = Path(__file__).resolve().parents[2]


def go_environment():
    env = os.environ.copy()
    env.update(PYTHONUTF8="1", CGO_ENABLED="0", GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="-mod=readonly")
    return env


def check_checkout(repo):
    if not (repo / "backend/cmd/ai-check/main.go").is_file():
        raise ValueError("Backend checkout has no author-provided cmd/ai-check")
    upstream = repo / "contracts/proto/faq/ai/v1/ai.proto"
    if not upstream.is_file() or sha256_lf(upstream) != sha256_lf(PROTO):
        raise ValueError("Backend checkout uses a different proto; reconcile versions in the backend PR")
    fixture = repo / "contracts/ai/fixtures.json"
    if not fixture.is_file() or sha256_lf(fixture) != sha256_lf(FIXTURE):
        raise ValueError("Backend checkout uses different fixtures; reconcile versions in the backend PR")


@contextmanager
def backend_source(checkout=None):
    manifest = verify_contracts()
    paths = ("backend/go.mod", "backend/go.sum", "backend/cmd/ai-check",
             "backend/internal/aiclient", "backend/internal/aipb",
             "contracts/proto/faq/ai/v1/ai.proto", "contracts/ai/fixtures.json")
    with tempfile.TemporaryDirectory(prefix="faq-backend-fixture-") as temporary:
        temporary = Path(temporary)
        repo = temporary / "checkout"
        repo.mkdir()
        original = Path(checkout).resolve() if checkout else ROOT
        if checkout or original.joinpath("backend/cmd/ai-check/main.go").is_file():
            check_checkout(original)
            for relative in paths:
                source, target = original / relative, repo / relative
                target.parent.mkdir(parents=True, exist_ok=True)
                if source.is_dir():
                    shutil.copytree(source, target, ignore=shutil.ignore_patterns("__pycache__", "*.exe"))
                else:
                    shutil.copyfile(source, target)
        else:
            # Fetching test inputs does not merge them, update branch refs or
            # write into the working backend module.
            commit = manifest["commit"]
            if subprocess.run(["git", "cat-file", "-e", f"{commit}^{{commit}}"], cwd=ROOT,
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode:
                subprocess.run(["git", "fetch", "--no-tags", "--no-write-fetch-head",
                                manifest["repository"], commit], cwd=ROOT, check=True, timeout=60)
            archive = temporary / "fixture.tar"
            subprocess.run(["git", "archive", "--format=tar", f"--output={archive}", commit, *paths],
                           cwd=ROOT, check=True, timeout=30)
            with tarfile.open(archive) as source:
                for entry in source.getmembers():
                    if not (entry.isfile() or entry.isdir()) or not (repo / entry.name).resolve().is_relative_to(repo):
                        raise ValueError("Unsafe backend test archive")
                source.extractall(repo, filter="data")
        check_checkout(repo)
        print("Using backend author code in an isolated temporary fixture, not the working backend module", flush=True)
        yield repo / "backend"
