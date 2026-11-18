#!/usr/bin/env bash
# Says which of CI's checks a change can affect, as key=value lines for
# $GITHUB_OUTPUT:
#
#   go    the Go jobs (build, vet and test, lint, generated code, tidy) and
#         the image builds
#   helm  the chart checks
#   k6    the load test scripts
#
#   scripts/ci-changes.sh <base>..<head>   what a pull request changes
#   scripts/ci-changes.sh --all            everything, as a push to main gets
#
# Go is the default: any file not known to be outside the Go build counts, so
# a new kind of file runs the checks rather than skipping them. A change to
# the workflow itself runs everything.
set -euo pipefail

all() { printf '%s\n' go=true helm=true k6=true; }

if [ "${1:-}" = --all ]; then
	all
	exit 0
fi
if [ $# -ne 1 ]; then
	echo "usage: $0 <base>..<head> | --all" >&2
	exit 2
fi

# The merge base's diff: only what the pull request itself changes.
files=$(git diff --name-only "${1/../...}")
printf '%s\n' "$files" | sed 's/^/changed: /' >&2

if [ -z "$files" ] || printf '%s\n' "$files" | grep -qP '^(\.forgejo/|scripts/ci-changes\.sh$)'; then
	all
	exit 0
fi

# Whether any file matches, or any file falls outside, a pattern.
any() { printf '%s\n' "$files" | grep -qP "$1" && echo true || echo false; }
outside() { printf '%s\n' "$files" | grep -vqP "$1" && echo true || echo false; }

# Outside the Go build: prose (docs/api is generated from the specs, so it
# stays in), the charts, and the load test's own scripts (its fixtures are
# read by the transcode tests, so they stay in).
not_go='^(docs/(?!api/)|deploy/helm/|deploy/kind/|loadtest/(analysis|lib|scenarios)/|loadtest/[^/]+\.(js|py|sh)$|(.*/)?[^/]+\.md$|LICENSE$|_typos\.toml$)'

echo "go=$(outside "$not_go")"
# The charts read deploy/garage and deploy/postgres's scripts and
# config/otel through symlinks in deploy/helm/streamy/files.
echo "helm=$(any '^(deploy/|config/otel/)')"
echo "k6=$(any '^loadtest/')"
