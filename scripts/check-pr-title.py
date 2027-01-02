#!/usr/bin/env python3
"""A pull request title must name a Conventional Commits type.

The title is not decoration: release.yml cuts a release from the types that
produce one (feat, fix), and the release notes are generated from the titles
of the pull requests in it. A title that names no known type therefore makes
the release tooling guess, and a title that names none at all leaves the
release notes empty.

This replaces the third-party action the check used to run with. That action
stopped being able to start on every pull request (its workflow run died
before any job was created, so the check had been silently dead), and a
dependency that decides whether the project's own gate works is a dependency
the project should not have. The rule is the same one the action applied, and
it is a few lines: a type from the list below, an optional scope, an optional
"!" for a breaking change, and a subject.

The title is read from GITHUB_PR_TITLE (GitHub Actions sets it) or from the
command line, so the same check runs locally:

    python3 scripts/check-pr-title.py "feat(pub): add Dart and Flutter"
"""

import os
import re
import sys

# The types CONTRIBUTING.md allows. A feat or a fix produces a release; the
# others do not.
TYPES = (
    "feat",
    "fix",
    "docs",
    "chore",
    "ci",
    "build",
    "test",
    "refactor",
    "perf",
    "style",
    "revert",
)

# type(scope)!: subject — the scope and the "!" are optional, the type and
# the subject are not. The subject may not be empty and may not start or end
# with whitespace.
TITLE = re.compile(
    r"^(?P<type>" + "|".join(TYPES) + r")"
    r"(?:\((?P<scope>[^()]+)\))?"
    r"(?P<breaking>!)?"
    r": (?P<subject>\S.*\S|\S)$"
)


def check(title: str) -> int:
    if not title.strip():
        print("the pull request title is empty")
        return 1
    m = TITLE.match(title)
    if not m:
        print(f"'{title}' is not a Conventional Commits title.")
        print()
        print("Expected: type(scope)!: subject")
        print("  type   one of: " + ", ".join(TYPES))
        print("  scope  optional, in parentheses")
        print("  !      optional, marks a breaking change")
        print("  subject a short description")
        print()
        print("Example: feat(pub): add Dart and Flutter (pub) repositories")
        return 1
    if m.group("type") not in TYPES:
        print(f"'{m.group('type')}' is not an allowed type.")
        print("Allowed types: " + ", ".join(TYPES))
        return 1
    return 0


def main() -> int:
    title = os.environ.get("GITHUB_PR_TITLE", "")
    if not title and len(sys.argv) > 1:
        title = sys.argv[1]
    if not title:
        print("no title given: set GITHUB_PR_TITLE or pass it as an argument")
        return 1
    return check(title)


if __name__ == "__main__":
    sys.exit(main())
