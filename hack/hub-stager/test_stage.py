from concurrent.futures import ThreadPoolExecutor
import hashlib
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Barrier
import unittest

from stage import StageError, stage


REPO = "example/model"
REVISION = "a" * 40
FILE = "weights/model.gguf"


def artifact(root, revision=REVISION, file=FILE):
    key = hashlib.sha256(f"{REPO}\n{revision}\n{file}".encode()).hexdigest()
    return root / "artifacts" / key / "model" / file


class StageTest(unittest.TestCase):
    def test_competing_pods_publish_once_and_reuse_offline(self):
        with TemporaryDirectory() as directory:
            root = Path(directory)
            contenders = Barrier(2)

            def fetch(_repo, _revision, file, model):
                weight = model / file
                weight.parent.mkdir()
                weight.write_bytes(b"gguf")

            def pod():
                contenders.wait(timeout=5)
                return stage(root, REPO, REVISION, FILE, fetch)

            with ThreadPoolExecutor(max_workers=2) as executor:
                results = [executor.submit(pod) for _ in range(2)]
                self.assertEqual(sorted(result.result(timeout=5) for result in results), [False, True])

            def offline(*_):
                self.fail("a published artifact must bypass the downloader")

            self.assertFalse(stage(root, REPO, REVISION, FILE, offline))
            self.assertEqual(artifact(root).read_bytes(), b"gguf")

    def test_interrupted_download_and_rollback(self):
        with TemporaryDirectory() as directory:
            root = Path(directory)
            candidate = "b" * 40

            def interrupted(_repo, _revision, file, model):
                weight = model / file
                weight.parent.mkdir()
                weight.write_bytes(b"partial")
                raise InterruptedError

            def fetch(_repo, revision, file, model):
                weight = model / file
                weight.parent.mkdir(exist_ok=True)
                weight.write_bytes(revision.encode())

            stage(root, REPO, REVISION, FILE, fetch)
            with self.assertRaises(InterruptedError):
                stage(root, REPO, candidate, FILE, interrupted)
            self.assertFalse(artifact(root, candidate).exists())
            self.assertTrue(stage(root, REPO, candidate, FILE, fetch))
            self.assertEqual(artifact(root, candidate).read_bytes(), candidate.encode())
            self.assertFalse(stage(root, REPO, REVISION, FILE, interrupted))
            self.assertEqual(artifact(root).read_bytes(), REVISION.encode())

    def test_incomplete_directory_and_unsafe_paths_never_publish(self):
        with TemporaryDirectory() as directory:
            root = Path(directory)

            def metadata_only(_repo, _revision, _file, model):
                (model / ".cache").mkdir()

            with self.assertRaisesRegex(StageError, "missing or empty"):
                stage(root, REPO, REVISION, "", metadata_only)
            self.assertFalse(artifact(root, file="").exists())
            with self.assertRaisesRegex(StageError, "unsupported relative file path"):
                stage(root, REPO, REVISION, "../weights", metadata_only)

    def test_directory_snapshot_has_distinct_identity_from_single_file(self):
        with TemporaryDirectory() as directory:
            root = Path(directory)

            def fetch(_repo, _revision, file, model):
                (model / (file or "config.json")).write_text("{}", encoding="utf-8")

            stage(root, REPO, REVISION, "config.json", fetch)
            stage(root, REPO, REVISION, "", fetch)
            snapshot = artifact(root, file="")
            self.assertEqual((snapshot / "config.json").read_text(encoding="utf-8"), "{}")
            self.assertNotEqual(artifact(root, file="config.json").parent, snapshot)
