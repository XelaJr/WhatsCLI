"""Resolve a single version for the five native builds in a release run."""

import os
import re
import subprocess


# First automatic release. A newer stable tag starts its own patch series.
FIRST_RELEASE = (0, 2, 0)
STABLE = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")


def tags(*filters):
    names = subprocess.check_output(
        ["git", "tag", "--list", "v*", *filters], text=True
    ).splitlines()
    return {tuple(map(int, match.groups())) for name in names
            if (match := STABLE.fullmatch(name))}


def next_version(sha):
    # Reuse a tag left by an interrupted publish. A rerun of an older
    # workflow must never make an ancestor of a released commit latest.
    exact = tags("--points-at", sha)
    if tags("--contains", sha) - exact:
        return ""
    if exact:
        version = max(exact)
    else:
        major, minor, patch = max(tags(), default=(0, 0, 0))
        version = max(FIRST_RELEASE, (major, minor, patch + 1))
    return ".".join(map(str, version))


def resolve(event, ref, sha, requested=""):
    if event == "workflow_dispatch":
        version = requested.removeprefix("v") if requested else f"0.0.0-dev.{sha[:7]}"
    elif event == "push" and ref == "refs/heads/main":
        return next_version(sha)
    elif event == "push" and ref.startswith("refs/tags/v"):
        version = ref.removeprefix("refs/tags/v")
    else:
        raise ValueError(f"Unexpected release event {event} on {ref}")
    if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._+-]{0,100}", version):
        raise ValueError("Invalid version label")
    return version


if __name__ == "__main__":
    version = resolve(os.environ["GITHUB_EVENT_NAME"], os.environ["GITHUB_REF"],
                      os.environ["GITHUB_SHA"], os.getenv("INPUT_VERSION", ""))
    if not version:
        print("A newer commit is already released. Skipping this outdated run.")
    else:
        print(f"Building WhatsCLI {version}")
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        print(f"version={version}", file=output)
