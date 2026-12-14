"""Prepare a bounded, text-only prompt and a deterministic release footer."""
import json
import os
import re
import subprocess
import tempfile
from pathlib import Path

VERSION = re.compile(r"(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*)){2}", re.ASCII)
SENSITIVE = re.compile(
    r"password|passwd|secret|token|credential|authorization|api[_-]?key|private.key|"
    r"github_pat_|gh[pousr]_|[a-z]+://[^/\s]+@|[A-Za-z0-9+/=_-]{48,}", re.I
)


def git(*args):
    return subprocess.check_output(["git", *args], encoding="utf-8", errors="replace")


def newer_version(tag, names):
    version = tuple(map(int, tag.split(".")))
    return any(tuple(map(int, name.split("."))) > version
               for name in names if len(name) <= 128 and VERSION.fullmatch(name))


def previous_tag(commit):
    tags = {}
    for row in git("tag", "--format=%(objectname) %(*objectname) %(refname:strip=2)").splitlines():
        obj, peeled, name = row.split(" ", 2)
        if len(name) <= 128 and VERSION.fullmatch(name):
            tags.setdefault(peeled or obj, []).append(name)
    for parent in git("rev-list", "--first-parent", "--skip=1", commit).splitlines():
        if parent in tags:
            return max(tags[parent], key=lambda t: tuple(map(int, t.split("."))))
    return None


def excerpt(text, limit):
    clean = "\n".join(line for line in text.splitlines() if not SENSITIVE.search(line))
    return clean[:limit] + ("\n[truncated]" if len(clean) > limit else "")


def evidence(commit, previous):
    revision = f"refs/tags/{previous}..{commit}" if previous else commit
    # git log -p --root would include every intermediate version on first release.
    base = f"refs/tags/{previous}" if previous else git("hash-object", "-t", "tree", "/dev/null").strip()
    docs = ["SPEC.md", "README.md", "README_zh.md"]
    code = ["cmd/yaw/*.go", "Dockerfile", "go.mod", ":!*_test.go", ":!*.gen.go", ":!*generated*.go"]

    def diff(option, paths, limit):
        return excerpt(git("diff", "--no-ext-diff", option, base, commit, "--", *paths), limit)

    subjects = git("log", "--format=%h %s", revision).splitlines()
    commits = [line.split()[0] + " [redacted]" if SENSITIVE.search(line) else line
               for line in subjects]
    return {
        "commits": excerpt("\n".join(commits), 4000),
        "files": diff("--stat", docs + code, 1800),
        "documentation": diff("-U2", docs, 7000),
        "implementation": diff("-U2", code, 12000),
    }


def parse_notes(output):
    """Normalize presentation only. Never copy model output into workflow diagnostics."""
    text = output.strip().lstrip("\ufeff").strip().replace("\r\n", "\n")
    wrapper = re.fullmatch(r"(```|~~~)(?:markdown|md)?[ \t]*\n(.*)\n\1", text, re.I | re.S)
    if wrapper:
        text = wrapper[2].strip()
    if not text:
        return "", "Copilot returned empty output."
    if len(text) > 30000:
        return "", "Copilot notes exceeded the length limit (30000 characters)."
    if re.search(r"https?://|<!--|<[^>]+>|\]\(|!\[|\x00", text, re.I):
        return "", "Copilot notes contain a link, HTML, image or invalid character."

    text = re.sub(r"^##[ \t]+(English|简体中文)[ \t]*$", r"## \1", text, flags=re.M)
    if not text.startswith("## English\n") or re.findall(r"^## (.*)$", text, re.M) != [
        "English", "简体中文"
    ]:
        return "", "Copilot notes require exactly two headings, English then 简体中文."
    english, _, chinese = text.partition("\n## 简体中文\n")
    if re.search(r"[\u4e00-\u9fff]", english) or not re.search(
        r"^[^#\n]*[A-Za-z]{2,} +[A-Za-z]{2,}", english, re.M
    ):
        return "", "Copilot notes have a missing or invalid English body."
    if not re.search(r"^[^#\n]*[\u4e00-\u9fff]{2}", chinese, re.M):
        return "", "Copilot notes have a missing or invalid Chinese body."
    return text, ""


def generate(data):
    instructions = Path(".github/prompts/release-notes.md").read_text()
    prompt = instructions + "\n" + json.dumps(data, ensure_ascii=False)
    # Linux limits a single argv entry to 128 KiB on the hosted runner.
    prompt = prompt.encode()[:120000].decode(errors="ignore")
    try:
        with tempfile.TemporaryDirectory() as work:
            result = subprocess.run(
                ["copilot", "-p", prompt, "-s", "--no-ask-user", "--no-custom-instructions",
                 "--model=auto", "--no-auto-update", "--disable-builtin-mcps",
                 "--available-tools=", "--deny-tool=shell", "--deny-tool=read",
                 "--deny-tool=write", "--no-color", "--stream=off"],
                cwd=work, env={"PATH": os.environ["PATH"], "HOME": work,
                               "CI": "true", "GITHUB_ACTIONS": "true",
                               "GITHUB_TOKEN": os.environ["GITHUB_TOKEN"]},
                stdin=subprocess.DEVNULL, capture_output=True, timeout=180,
                encoding="utf-8", errors="replace",
            )
        if result.returncode:
            return "", "Copilot request failed. Check authentication and AI credits."
        return parse_notes(result.stdout)
    except subprocess.TimeoutExpired:
        return "", "Copilot timed out."
    except OSError:
        return "", "Copilot CLI could not start."


def main():
    tag = os.environ["GITHUB_REF_NAME"]
    commit = git("rev-parse", "HEAD").strip()
    if git("rev-parse", f"refs/tags/{tag}^{{commit}}").strip() != commit:
        raise SystemExit("Tag changed after the build")
    previous = previous_tag(commit)
    data = evidence(commit, previous)
    data.update(version=tag, previous_version=previous)
    text, reason = generate(data)
    if reason:
        summary = data["commits"] or "No commit subjects available."
        text = "## Commit summary\n\n" + "\n".join("    " + line for line in summary.splitlines())
    repo = os.environ["GITHUB_REPOSITORY"]
    link = f"compare/{previous}...{tag}" if previous else f"commits/{tag}"
    text += f"""

## Docker Images

~~~bash
docker pull boris1993/yaw:{tag}
docker pull ghcr.io/boris1993/yaw:{tag}
~~~

## Full Changelog

https://github.com/{repo}/{link}"""
    Path(os.environ["RUNNER_TEMP"], "release-notes.md").write_text(text)
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        print(f"reason={reason}", file=output)


if __name__ == "__main__":
    main()
