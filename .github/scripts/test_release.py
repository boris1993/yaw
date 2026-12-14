import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import notes
import publish

BILINGUAL = "## English\nImproved updates.\n\n## 简体中文\n改进更新流程。"


class NotesTest(unittest.TestCase):
    def test_history(self):
        original = Path.cwd()
        with tempfile.TemporaryDirectory() as directory:
            self.addCleanup(os.chdir, original)
            os.chdir(directory)
            git = notes.git
            git("init", "-q", "-b", "master")
            git("config", "user.name", "Test")
            git("config", "user.email", "test@example.invalid")
            git("config", "commit.gpgsign", "false")
            git("config", "tag.gpgsign", "false")
            Path("README.md").write_text("feature\npassword=example\n")
            git("add", "README.md")
            git("commit", "-qm", "first")
            self.assertIsNone(notes.previous_tag("HEAD"))
            data = notes.evidence("HEAD", None)
            self.assertIn("feature", data["documentation"])
            self.assertNotIn("example", data["documentation"])
            git("tag", "-a", "1.0.0", "-m", "version")
            git("checkout", "-qb", "side")
            git("commit", "--allow-empty", "-qm", "side")
            git("tag", "9.0.0")
            git("checkout", "-q", "master")
            git("merge", "--no-ff", "-qm", "merge", "side")
            git("tag", "01.2.3")
            git("commit", "--allow-empty", "-qm", "next")
            self.assertEqual(notes.previous_tag("HEAD"), "1.0.0")
            git("tag", "1.1.0")
            git("commit", "--allow-empty", "-qm", "last")
            self.assertEqual(notes.previous_tag("HEAD"), "1.1.0")
            subjects = notes.evidence("HEAD", "1.1.0")["commits"]
            self.assertIn("last", subjects)
            self.assertNotIn("next", subjects)

    @patch.dict(os.environ, GITHUB_TOKEN="test")
    @patch("notes.subprocess.run")
    def test_markdown_formatting(self, run):
        for text in ("\ufeff" + BILINGUAL, "```markdown\n" + BILINGUAL + "\n```",
                     BILINGUAL.replace("English", "English  ").replace("\n", "\r\n")):
            with self.subTest(text=text):
                run.return_value = subprocess.CompletedProcess([], 0, text)
                self.assertEqual(notes.generate({}), (BILINGUAL, ""))

    @patch.dict(os.environ, GITHUB_TOKEN="test")
    @patch("notes.subprocess.run")
    def test_diagnostics(self, run):
        for text, reason in [
            ("", "empty"),
            ("## English\nOnly English.", "headings"),
            (BILINGUAL.replace("Improved updates.", "### Features"), "English body"),
            (BILINGUAL.replace("改进更新流程。", "### 功能"), "Chinese body"),
            (BILINGUAL + " https://example.org/private", "link"),
            (BILINGUAL + "x" * 30000, "length"),
        ]:
            with self.subTest(reason=reason):
                run.return_value = subprocess.CompletedProcess([], 0, text)
                body, warning = notes.generate({})
                self.assertEqual(body, "")
                self.assertIn(reason, warning)
                self.assertNotIn("private", warning)

    @patch.dict(os.environ, GITHUB_TOKEN="test")
    @patch("notes.subprocess.run")
    def test_copilot(self, run):
        run.return_value = subprocess.CompletedProcess([], 0, BILINGUAL)
        self.assertEqual(notes.generate({}), (BILINGUAL, ""))
        for text in ("", "## English\nOnly", "## English\n## 简体中文\n",
                     BILINGUAL + " https://example.org",
                     "## English\nYaw 更新了依赖。\n## 简体中文\nYaw 更新了依赖。"):
            run.return_value = subprocess.CompletedProcess([], 0, text)
            self.assertTrue(notes.generate({})[1])
        run.return_value = subprocess.CompletedProcess([], 1, "", "quota exhausted")
        self.assertTrue(notes.generate({})[1])
        for error in (subprocess.TimeoutExpired("copilot", 180), FileNotFoundError()):
            run.side_effect = error
            self.assertTrue(notes.generate({})[1])


class PublishTest(unittest.TestCase):
    def setUp(self):
        self.releases = []
        self.writes = []
        self.sha = notes.git("rev-parse", "HEAD").strip()
        mock = patch("publish.api", self.api)
        mock.start()
        self.addCleanup(mock.stop)

    def api(self, path, *, method="GET", payload=None, paginate=False):
        if paginate:
            return [[], self.releases]
        if path == "releases/5" and method == "GET":
            return self.releases[0]
        if path.startswith("git/ref/tags/"):
            return {"object": {"type": "tag", "sha": "annotated"}}
        if path == "git/tags/annotated":
            return {"object": {"type": "commit", "sha": self.sha}}
        self.writes.append((method, path))
        if method == "POST":
            self.releases.append(dict(id=5, author={"login": "github-actions[bot]"},
                                      prerelease=False, assets=[]))
        self.releases[0].update(payload)
        return self.releases[0]

    def test_direct_release(self):
        release, warning = publish.publish("1.0.0", BILINGUAL, "")
        self.assertFalse(warning)
        self.assertFalse(release["draft"])
        publish.publish("1.0.0", "retry", "quota")
        self.assertEqual(release["body"], BILINGUAL)
        self.assertEqual(self.writes, [("POST", "releases")])

    def test_retry_draft(self):
        release, warning = publish.publish("1.0.0", "commits", "quota")
        self.assertTrue(warning)
        self.assertTrue(release["draft"])
        publish.publish("1.0.0", "commits", "timeout")
        publish.publish("1.0.0", BILINGUAL, "")
        self.assertFalse(release["draft"])
        self.assertEqual(self.writes, [("POST", "releases"), ("PATCH", "releases/5")])

    def test_late_promotion(self):
        release, _ = publish.publish("1.2.0", "commits", "quota")
        self.releases.append(dict(tag_name="1.10.0", draft=False, prerelease=False))
        publish.publish("1.2.0", BILINGUAL, "")
        self.assertEqual(release["make_latest"], "false")

    def test_manual_edit(self):
        release, _ = publish.publish("1.0.0", "commits", "quota")
        release["body"] = "edited " + release["body"]
        self.assertTrue(publish.publish("1.0.0", BILINGUAL, "")[1])
        self.assertTrue(release["draft"])
        self.assertEqual(len(self.writes), 1)

    def test_moved_tag(self):
        self.sha = "other"
        with self.assertRaises(SystemExit):
            publish.publish("1.0.0", BILINGUAL, "")
        self.assertFalse(self.writes)
