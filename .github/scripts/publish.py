"""Create a release, or promote only an untouched workflow draft."""
import hashlib
import json
import os
import subprocess
from pathlib import Path

from notes import newer_version


def api(path, *, method="GET", payload=None, paginate=False):
    args = ["gh", "api", "--method", method, f"repos/{os.environ['GITHUB_REPOSITORY']}/{path}"]
    if paginate:
        args.extend(["--paginate", "--slurp"])
    if payload is not None:
        args.extend(["--input", "-"])
    return json.loads(subprocess.check_output(
        args, input=json.dumps(payload) if payload is not None else None, text=True
    ))


def marked(body):
    digest = hashlib.sha256(body.encode()).hexdigest()
    return f"{body}\n\n<!-- yaw-fallback:{digest} -->"


def untouched(release, title):
    body = (release["body"] or "").replace("\r\n", "\n")
    original = body.rpartition("\n\n<!-- yaw-fallback:")[0]
    return (release["author"]["login"] == "github-actions[bot]" and
            release["name"] == title and not release["prerelease"] and
            not release["assets"] and original and marked(original) == body)


def publish(tag, body, reason):
    title = f"Yaw {tag}"
    # Listing with write access includes unpublished drafts, unlike get-by-tag.
    pages = api("releases?per_page=100", paginate=True)
    releases = [r for page in pages for r in page]
    matches = [r for r in releases if r["tag_name"] == tag]
    for release in matches:
        if not release["draft"]:
            return release, ""
    if matches and (len(matches) != 1 or not untouched(matches[0], title)):
        return matches[0], "Existing draft preserved. Review manually."
    if matches and reason:
        return matches[0], reason

    head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    target = api(f"git/ref/tags/{tag}")["object"]
    while target["type"] == "tag":
        target = api(f"git/tags/{target['sha']}")["object"]
    if target["type"] != "commit" or target["sha"] != head:
        raise SystemExit("Refusing to publish a moved tag")
    payload = {"name": title, "body": marked(body) if reason else body, "draft": bool(reason)}
    # A delayed retry must not replace a newer GitHub Latest release.
    published = (r["tag_name"] for r in releases if not r["draft"] and not r["prerelease"])
    if not reason and newer_version(tag, published):
        payload["make_latest"] = "false"
    if matches:
        path = f"releases/{matches[0]['id']}"
        current = api(path)
        if not current["draft"] or current["tag_name"] != tag or not untouched(current, title):
            return current, "Release changed during this run. Review manually."
        release = api(path, method="PATCH", payload=payload)
    else:
        release = api("releases", method="POST", payload=dict(payload, tag_name=tag))
    return release, reason


def main():
    body = Path(os.environ["RUNNER_TEMP"], "release-notes.md").read_text()
    release, warning = publish(os.environ["GITHUB_REF_NAME"], body, os.environ["FALLBACK_REASON"])
    url = release["html_url"]
    if warning:
        print(f"::warning::{warning} {url}")
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        print(f"{warning} [{('Draft' if release['draft'] else 'Release')}]({url})", file=summary)


if __name__ == "__main__":
    main()
