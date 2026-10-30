# Shared settings for the kind scripts. Sourced, not run.
# shellcheck shell=bash

# The repository root, whatever directory the script was started from.
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
export REPO_ROOT

CLUSTER_NAME="${CLUSTER_NAME:-streamy}"
NAMESPACE="${NAMESPACE:-streamy}"
RELEASE="${RELEASE:-streamy}"
KUBE_CONTEXT="kind-${CLUSTER_NAME}"

# Images are tagged by commit, plus a timestamp when the tree is dirty, so that
# every build gets a new tag and helm upgrade rolls the pods onto it; reusing a
# tag would leave pods running the image kind already had.
default_tag() {
	local sha
	sha="$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo nogit)"
	if [ -n "$(git -C "$REPO_ROOT" status --porcelain 2>/dev/null)" ]; then
		echo "dev-${sha}-$(date +%s)"
	else
		echo "dev-${sha}"
	fi
}

log() {
	printf '\033[1;34m==>\033[0m %s\n' "$*" >&2
}

require() {
	for tool in "$@"; do
		if ! command -v "$tool" >/dev/null 2>&1; then
			echo "missing $tool; run this through devbox (devbox run -- $0)" >&2
			exit 1
		fi
	done
}

# The local go-api-gen checkout that go.mod may replace the released module
# with (replace ... => ../../go-api-gen/date-params). When it exists it is passed
# to the image builds as the go-api-gen build context; when it does not, the
# Containerfiles fall back to an empty one, which is all they need once the
# replace is gone. Override with GO_API_GEN_CONTEXT.
GO_API_GEN_CONTEXT="${GO_API_GEN_CONTEXT:-$REPO_ROOT/../../go-api-gen/date-params}"

