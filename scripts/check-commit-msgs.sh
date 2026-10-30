#!/usr/bin/env bash
# Holds commit messages to the commit-msg hook in .pre-commit-config.yaml
# (conventional-pre-commit, with its types and --scopes list), the same check
# a local commit gets. CI runs it on a pull request's commits and title.
#
#   scripts/check-commit-msgs.sh <revision range>     every commit in the range
#   scripts/check-commit-msgs.sh --message <text>     one message, e.g. a title
#
# Merge commits are skipped: their messages are written by git or by Forgejo
# ("Merge branch ...", "Merge pull request ..."), not by an author. So is
# history from before CI ran the check (before the commit that added
# .forgejo/workflows/ci.yml): it was written against older scope lists, or
# none, and rewriting it is not on the table. A pull request whose range
# reaches back that far, such as the first one into main, is held to the
# check from that commit on.
#
# Needs pre-commit on PATH.
set -euo pipefail

usage() {
	echo "usage: $0 <revision range> | --message <text>" >&2
	exit 2
}

[ $# -ge 1 ] || usage

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

check() { # <label> <message file>
	echo "--- $1"
	pre-commit run conventional-pre-commit \
		--hook-stage commit-msg --commit-msg-filename "$2"
}

if [ "$1" = --message ]; then
	[ $# -eq 2 ] || usage
	printf '%s\n' "$2" >"$tmp/msg"
	check "$2" "$tmp/msg"
	exit 0
fi

[ $# -eq 1 ] || usage

# The oldest commit in the range that added the workflow; its parents are
# where the check's history begins. Empty when the range starts after it.
since=$(git log --diff-filter=A --format=%H "$1" -- .forgejo/workflows/ci.yml | tail -1)
exclude=()
if [ -n "$since" ]; then
	read -ra parents <<<"$(git rev-list --parents -n 1 "$since" | cut -d' ' -f2-)"
	exclude=(--not "${parents[@]}")
fi

failed=0
count=0
for sha in $(git rev-list --no-merges --reverse "$1" "${exclude[@]}"); do
	count=$((count + 1))
	git log -1 --format=%B "$sha" >"$tmp/msg"
	check "$(git log -1 --format='%h %s' "$sha")" "$tmp/msg" || failed=1
done
echo "Checked $count commit(s) in $1."
exit "$failed"
