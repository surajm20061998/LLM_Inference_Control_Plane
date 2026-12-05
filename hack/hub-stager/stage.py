"""Stage one immutable Hub artifact on a filesystem PVC."""

import argparse
import errno
import fcntl
import hashlib
import logging
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import sys
import warnings


class StageError(Exception):
    """An actionable error whose message is safe for a Pod's status."""


def check_file_path(file: str) -> None:
    path = PurePosixPath(file)
    if (
        not path.parts
        or path.is_absolute()
        or ".." in path.parts
        or path.as_posix() != file
        or path.parts[0] == ".cache"
        or "\\" in file
        or "\0" in file
    ):
        raise StageError("the Hub artifact contains an unsupported relative file path")


def download(repo: str, revision: str, file: str, model: Path) -> None:
    from huggingface_hub import HfApi, hf_hub_download
    from huggingface_hub.errors import HfHubHTTPError

    token = os.environ.get("HF_TOKEN") or False
    try:
        # Listing a pinned revision must succeed before staging a directory.
        # snapshot_download can return an existing, partial local_dir when the
        # Hub is unreachable. Publish only after every listed file succeeds.
        files = [file] if file else HfApi().list_repo_files(repo, revision=revision, token=token)
        if not files:
            raise StageError("the pinned Hub revision contains no files")
        for name in files:
            check_file_path(name)
        for name in files:
            hf_hub_download(repo, filename=name, revision=revision, local_dir=model, token=token)
            if not (model / name).is_file():
                raise StageError("the Hub client did not stage a required file")
    except HfHubHTTPError as error:
        status = error.response.status_code if error.response is not None else None
        if status in (401, 403):
            raise StageError("Hub access denied; check the token and repository permissions") from None
        if status == 404:
            raise StageError("Hub artifact not found; check the repository, commit, and file") from None
        if status is not None:
            raise StageError(f"Hub request failed with HTTP {status}") from None
        raise StageError("Hub request failed; check egress to the Hub and its artifact hosts") from None


def stage(root: Path, repo: str, revision: str, file: str, fetch=download) -> bool:
    if not re.fullmatch(r"[A-Za-z0-9._-]+/[A-Za-z0-9._-]+", repo):
        raise StageError("a namespaced Hub repository is required")
    if not re.fullmatch(r"[0-9a-f]{40}", revision):
        raise StageError("a full lowercase Hub commit SHA is required")
    if file:
        check_file_path(file)
    key = hashlib.sha256(f"{repo}\n{revision}\n{file}".encode()).hexdigest()
    artifacts = root / "artifacts"
    staging = root / "staging"
    locks = root / "locks"
    for directory in (artifacts, staging, locks):
        directory.mkdir(parents=True, exist_ok=True)

    published = artifacts / key
    # Keep the lock inode for the lifetime of the cache. Deleting the file
    # while another init container waits can create two independent locks.
    with (locks / key).open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if published.exists():
            require_artifact(published / "model", file)
            return False

        partial = staging / key
        model = partial / "model"
        model.mkdir(parents=True, exist_ok=True)
        fetch(repo, revision, file, model)
        require_artifact(model, file)
        metadata = model / ".cache"
        if metadata.exists():
            shutil.rmtree(metadata)
        # Atomic on a filesystem that supports rename within this claim.
        # Only staging is writable by the downloader until this commit point.
        partial.rename(published)
        return True


def require_artifact(model: Path, file: str) -> None:
    if file:
        weight = model / file
        if not weight.is_file() or weight.stat().st_size == 0:
            raise StageError("cached model file is missing or empty; inspect the PVC artifact")
    elif not model.is_dir() or not any(entry.name != ".cache" for entry in model.iterdir()):
        raise StageError("cached model directory is missing or empty; inspect the PVC artifact")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", required=True, type=Path)
    parser.add_argument("--repo", required=True)
    parser.add_argument("--revision", required=True)
    parser.add_argument("--file", default="")
    args = parser.parse_args()
    # Third-party HTTP diagnostics can include signed URLs. Emit only the
    # bounded, sanitized messages below for Pod logs and termination status.
    logging.disable(logging.CRITICAL)
    warnings.filterwarnings("ignore")
    try:
        changed = stage(args.root, args.repo, args.revision, args.file)
        print("Published pinned Hub artifact" if changed else "Reused pinned Hub artifact from PVC", flush=True)
        return 0
    except StageError as error:
        message = str(error)
    except OSError as error:
        if error.errno in (errno.ENOSPC, errno.EDQUOT):
            message = "cache PVC is full or over quota; expand it or remove unreferenced artifacts"
        elif error.errno in (errno.EACCES, errno.EPERM, errno.EROFS):
            message = "cache PVC must be writable by the model pod user and support file locking"
        else:
            message = f"artifact staging I/O failed ({type(error).__name__}); check PVC health and Hub egress"
    except Exception as error:
        message = f"Hub download failed ({type(error).__name__}); check Hub egress and the pinned artifact"
    print(f"Hub staging failed: {message}", file=sys.stderr, flush=True)
    return 1


if __name__ == "__main__":
    sys.exit(main())
