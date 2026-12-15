"""Test version selection with real lightweight and annotated Git tags."""

from pathlib import Path
import os
import subprocess
import tempfile
import unittest

from release_version import resolve


def git(*args):
    return subprocess.check_output(["git", *args], text=True).strip()


class ReleaseVersionTest(unittest.TestCase):
    def setUp(self):
        repo = tempfile.TemporaryDirectory()
        self.addCleanup(repo.cleanup)
        self.addCleanup(os.chdir, Path.cwd())
        os.chdir(repo.name)
        git("init", "--quiet", "-b", "main")
        git("config", "user.name", "Test")
        git("config", "user.email", "test@example.org")
        git("config", "commit.gpgsign", "false")
        git("config", "tag.gpgsign", "false")
        self.commit()
        git("tag", "-a", "v0.1.0", "-m", "Original")
        self.first = self.commit()

    def commit(self):
        git("commit", "--allow-empty", "-m", "Change")
        return git("rev-parse", "HEAD")

    def main(self, sha):
        return resolve("push", "refs/heads/main", sha)

    def test_patch_series_and_reruns(self):
        self.assertEqual(self.main(self.first), "0.2.0")
        git("tag", "v0.2.0")
        self.assertEqual(self.main(self.first), "0.2.0")
        second = self.commit()
        self.assertEqual(self.main(second), "0.2.1")
        git("tag", "v0.2.1")
        self.assertEqual(self.main(self.first), "")
        git("tag", "v0.2.9")
        self.assertEqual(self.main(self.commit()), "0.2.10")
        git("tag", "v0.2.10")
        git("tag", "v1.0.0-rc.1")
        self.assertEqual(self.main(self.commit()), "0.2.11")
        git("tag", "-a", "v1.0.0", "-m", "New series")
        self.assertEqual(self.main(self.commit()), "1.0.1")

    def test_failed_older_push_cannot_roll_back_latest(self):
        self.commit()
        git("tag", "v0.2.0")
        self.assertEqual(self.main(self.first), "")

    def test_dry_runs_and_manual_tags(self):
        self.assertEqual(resolve("workflow_dispatch", "refs/heads/main", self.first),
                         "0.0.0-dev." + self.first[:7])
        self.assertEqual(resolve("workflow_dispatch", "refs/tags/v2.0.0", self.first, "v1.1"),
                         "1.1")
        self.assertEqual(resolve("push", "refs/tags/v1.0.0-rc.1", self.first), "1.0.0-rc.1")
        with self.assertRaises(ValueError):
            resolve("push", "refs/heads/feature", self.first)
        for label in ["../bad", "x\nversion=1", "-test", "v"]:
            with self.assertRaises(ValueError):
                resolve("workflow_dispatch", "refs/heads/main", self.first, label)


if __name__ == "__main__":
    unittest.main()
