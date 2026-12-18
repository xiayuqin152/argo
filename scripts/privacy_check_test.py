#!/usr/bin/env python3
"""Unit tests for scripts/privacy_check.py."""
import hashlib
import json
import os
import subprocess
import tempfile
import unittest
from unittest import mock

import scripts.privacy_check as pc


class PrivacyCheckTest(unittest.TestCase):
    def test_private_words_file_detected(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg_dir = os.path.join(tmp, "argo")
            os.makedirs(cfg_dir)
            with open(os.path.join(cfg_dir, "private-words.txt"), "w") as f:
                f.write("# comment line\nsecretcorpcli\ncode.secretcorp.invalid\neblock\n")
            with mock.patch.dict(os.environ, {"XDG_CONFIG_HOME": tmp, "XDG_DATA_HOME": tmp}):
                words = pc.private_words()
            for bad in (
                "use secretcorpcli here",
                "https://code.secretcorp.invalid/org/repo",
                "myEblockClient",
            ):
                self.assertTrue(pc.line_problems(bad, words), f"expected hit for {bad!r}")
            # Accidental camel-case join inside a larger word must not false-positive.
            self.assertEqual(pc.line_problems("codeBlock(v, 0)", words), [])

    def test_banned_word_hashes_detected(self):
        synthetic = ("synthetictoken", "secretgateway", "withfaketool", "eblock")
        extra_hashes = frozenset(hashlib.sha256(w.encode("utf-8")).hexdigest() for w in synthetic)
        with mock.patch.object(pc, "BANNED_WORD_HASHES", pc.BANNED_WORD_HASHES | extra_hashes):
            for bad in (
                "use synthetictoken here",
                "https://code.synthetictoken.invalid/org/repo",
                "useSynthetictokenClient()",
                "SecretGateway metrics",
                "secret-gateway proxy",
                "secret_gateway_url",
                "with-fake-tool curl",
            ):
                self.assertTrue(pc.line_problems(bad, {}), f"expected hit for {bad!r}")
            # Camel-case splitting separates codeBlock -> ["code", "block"], not "eblock".
            self.assertEqual(pc.line_problems("codeBlock(v, 0)", {}), [])

    def test_public_terms_allowed(self):
        for ok in (
            "xiayuqin152",
            "69128662+xiayuqin152@users.noreply.github.com",
            "traex --help",
            "traecli run",
            "https://code.example.com/acme/service/merge_requests/42",
            "192.0.2.1",
            "198.51.100.42",
            "203.0.113.7",
            "127.0.0.1:3430",
            "alice@example.com",
            "alice@secretcorp.invalid",
            "codeBlock(v, 0)",
        ):
            self.assertEqual(pc.line_problems(ok, {}), [], f"unexpected hit for {ok!r}")

    def test_private_ipv4_detected(self):
        for ip in ("10.42.1.9", "172.16.0.5", "192.168.1.10"):
            self.assertIn("private IP", pc.line_problems(f"host = {ip}", {}))

    def test_corporate_email_detected(self):
        self.assertIn("email", pc.line_problems("contact alice@secretcorp.net", {}))

    def test_npm_lock_registry_guard(self):
        good = json.dumps({"packages": {"node_modules/a": {"resolved": "https://registry.npmjs.org/a/-/a-1.0.0.tgz"}}})
        self.assertEqual(pc.npm_lock_problems(good), [])
        bad = json.dumps({"packages": {"node_modules/a": {"resolved": "https://mirror.secretcorp.invalid/pkg.tgz"}}})
        self.assertTrue(pc.npm_lock_problems(bad))

    def test_staged_and_commit_msg_modes(self):
        with tempfile.TemporaryDirectory() as tmp:
            def git(*args):
                subprocess.run(["git", "-C", tmp, *args], check=True, capture_output=True)

            git("init", "-b", "main")
            git("config", "user.name", "Test")
            git("config", "user.email", "test@example.com")
            with open(os.path.join(tmp, "ok.txt"), "w") as f:
                f.write("hello example.com\n")
            git("add", "ok.txt")
            self.assertEqual(pc.main(["--root", tmp, "--staged"]), 0)

            with open(os.path.join(tmp, "bad.txt"), "w") as f:
                f.write("server 10.10.20.30\n")
            git("add", "bad.txt")
            self.assertEqual(pc.main(["--root", tmp, "--staged"]), 1)

            git("rm", "-f", "bad.txt")
            msg_file = os.path.join(tmp, "COMMIT_EDITMSG")
            with open(msg_file, "w") as f:
                f.write("# comment with 10.1.2.3 ignored\nfeat: clean commit\n")
            self.assertEqual(pc.main(["--root", tmp, "--staged", "--commit-msg", msg_file]), 0)

            with open(msg_file, "w") as f:
                f.write("feat: connect to 10.1.2.3\n")
            self.assertEqual(pc.main(["--root", tmp, "--staged", "--commit-msg", msg_file]), 1)

    def test_range_mode(self):
        with tempfile.TemporaryDirectory() as tmp:
            def git(*args):
                subprocess.run(["git", "-C", tmp, *args], check=True, capture_output=True)

            git("init", "-b", "main")
            git("config", "user.name", "Test")
            git("config", "user.email", "test@example.com")
            with open(os.path.join(tmp, "a.txt"), "w") as f:
                f.write("base\n")
            git("add", "a.txt")
            git("commit", "-m", "init")
            base = subprocess.run(["git", "-C", tmp, "rev-parse", "HEAD"], check=True, capture_output=True, text=True).stdout.strip()

            with open(os.path.join(tmp, "b.txt"), "w") as f:
                f.write("clean update 192.0.2.1\n")
            git("add", "b.txt")
            git("commit", "-m", "clean")
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{base}..HEAD"]), 0)

            with open(os.path.join(tmp, "c.txt"), "w") as f:
                f.write("leak 10.20.30.40\n")
            git("add", "c.txt")
            git("commit", "-m", "bad")
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{base}..HEAD"]), 1)
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{base}...HEAD"]), 1)
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{base}..."]), 1)

            # Cleaning c.txt in the staging index must not hide the leak committed in HEAD
            # when using open-ended range syntax (base.. / base...).
            with open(os.path.join(tmp, "c.txt"), "w") as f:
                f.write("clean in index\n")
            git("add", "c.txt")
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{base}.."]), 1)
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{base}..."]), 1)

            # Malformed range refs fail non-zero rather than silently skipping blobs.
            with self.assertRaises(subprocess.CalledProcessError):
                pc.main(["--root", tmp, "--range", f"{base}....HEAD"])

            # Single-ref arguments without '..' or '...' must be rejected rather than
            # silently scanning stale blobs or crashing with missing-blob errors.
            for bad_range in ("HEAD~1", "HEAD", base, ""):
                with self.subTest(bad_range=bad_range, kind="added-file"):
                    with self.assertRaises(ValueError):
                        pc.main(["--root", tmp, "--range", bad_range])

            # Reset index/worktree to clean branch off base for modified-file, gitlink, rename, and --right-only checks.
            git("reset", "--hard", base)

            # Also verify single-ref rejection when HEAD modifies an existing tracked file with a leak.
            git("checkout", "-b", "modify-leak", base)
            with open(os.path.join(tmp, "a.txt"), "w") as f:
                f.write("base\nleak 10.20.30.40\n")
            git("add", "a.txt")
            git("commit", "-m", "modify a.txt with leak")
            self.assertEqual(pc.main(["--root", tmp, "--range", "HEAD~1..HEAD"]), 1)
            for bad_range in ("HEAD~1", "HEAD", base):
                with self.subTest(bad_range=bad_range, kind="modified-file"):
                    with self.assertRaises(ValueError):
                        pc.main(["--root", tmp, "--range", bad_range])

            git("checkout", "-b", "clean-branch", base)
            git("update-index", "--add", "--cacheinfo", f"160000,{base},vendor/submod")
            git("commit", "-m", "add clean gitlink")
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{base}..HEAD"]), 0)
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{base}...HEAD"]), 0)

            # A gitlink with a leaky path is still caught via path scanning.
            git("update-index", "--add", "--cacheinfo", f"160000,{base},vendor/10.20.30.40-submod")
            git("commit", "-m", "add leaky gitlink path")
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{base}...HEAD"]), 1)

            # Rename detection (R status in git diff --raw) scans the destination blob at HEAD.
            git("checkout", "-b", "rename-branch", base)
            with open(os.path.join(tmp, "r.txt"), "w") as f:
                f.write("rename me cleanly\n")
            git("add", "r.txt")
            git("commit", "-m", "add r")
            before_rename = subprocess.run(["git", "-C", tmp, "rev-parse", "HEAD"], check=True, capture_output=True, text=True).stdout.strip()
            git("mv", "r.txt", "r_moved.txt")
            with open(os.path.join(tmp, "r_moved.txt"), "w") as f:
                f.write("rename me cleanly\nleak 10.20.30.40\n")
            git("add", "r_moved.txt")
            git("commit", "-m", "rename with leak")
            self.assertEqual(pc.main(["--root", tmp, "--range", f"{before_rename}...HEAD"]), 1)

            # Triple-dot ranges scan only right-hand-side commits (--right-only), matching git diff A...B.
            git("checkout", "-b", "left-leaky", base)
            with open(os.path.join(tmp, "left.txt"), "w") as f:
                f.write("left leak 10.99.88.77\n")
            git("add", "left.txt")
            git("commit", "-m", "left leak 10.99.88.77")
            git("checkout", "-b", "right-clean", base)
            with open(os.path.join(tmp, "right.txt"), "w") as f:
                f.write("clean right 198.51.100.1\n")
            git("add", "right.txt")
            git("commit", "-m", "clean right commit")
            self.assertEqual(pc.main(["--root", tmp, "--range", "left-leaky...right-clean"]), 0)
            self.assertEqual(pc.main(["--root", tmp, "--range", "left-leaky..."]), 0)
            self.assertEqual(pc.main(["--root", tmp, "--range", "right-clean...left-leaky"]), 1)


if __name__ == "__main__":
    unittest.main()
