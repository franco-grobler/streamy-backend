#!/usr/bin/env bash
# Create the kind cluster (if needed), build and load the images, and install
# the Streamy chart into it. Safe to re-run: every step is idempotent, and a
# re-run rebuilds the images and upgrades the release onto them.
#
#   devbox run -- deploy/kind/up.sh [extra helm upgrade arguments]
#
# Environment:
#   CLUSTER_NAME  kind cluster name (streamy)
#   NAMESPACE     namespace to install into (streamy)
#   RELEASE       Helm release name (streamy)
#   IMAGE_TAG     tag for the built images (dev-<commit>[-<timestamp>]); with
#                 SKIP_BUILD, the already loaded tag to deploy
#   SKIP_BUILD    1 to skip building and loading the images
#   BUILD_ONLY    space separated subset of images to build: monolith key-replacer
#   HELM_TIMEOUT  how long Helm waits for the release (10m)
#   GO_API_GEN_CONTEXT  local go-api-gen checkout for the builds
#                 (../../go-api-gen/date-params from the repository, if present)
set -euo pipefail

# shellcheck source=deploy/kind/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require docker kind kubectl helm

BUILD_ONLY="${BUILD_ONLY:-monolith key-replacer}"
if [ "${SKIP_BUILD:-0}" = 1 ] && [ -z "${IMAGE_TAG:-}" ]; then
	echo "SKIP_BUILD=1 needs IMAGE_TAG, the tag already loaded into kind" >&2
	exit 1
fi
IMAGE_TAG="${IMAGE_TAG:-$(default_tag)}"

if kind get clusters 2>/dev/null | grep -qx "$CLUSTER_NAME"; then
	log "kind cluster '$CLUSTER_NAME' already exists"
else
	log "creating kind cluster '$CLUSTER_NAME'"
	kind create cluster --name "$CLUSTER_NAME" --config "$REPO_ROOT/deploy/kind/cluster.yaml"
fi

build_context=()
if [ -d "$GO_API_GEN_CONTEXT" ]; then
	build_context=(--build-context "go-api-gen=$(cd "$GO_API_GEN_CONTEXT" && pwd)")
fi

helm_images=()
for image in $BUILD_ONLY; do
	case "$image" in
	monolith)
		containerfile="$REPO_ROOT/deploy/monolith/Containerfile"
		build_args=()
		helm_images+=(--set "monolith.image.tag=$IMAGE_TAG")
		;;
	key-replacer)
		containerfile="$REPO_ROOT/deploy/Containerfile"
		build_args=(--build-arg "MODULE=key-replacer")
		helm_images+=(--set "auth.keyReplacer.image.tag=$IMAGE_TAG")
		;;
	*)
		echo "unknown image '$image' in BUILD_ONLY" >&2
		exit 1
		;;
	esac
	if [ "${SKIP_BUILD:-0}" != 1 ]; then
		log "building streamy-$image:$IMAGE_TAG"
		docker build -f "$containerfile" "${build_args[@]}" "${build_context[@]}" \
			-t "streamy-$image:$IMAGE_TAG" "$REPO_ROOT"
		log "loading streamy-$image:$IMAGE_TAG into kind"
		kind load docker-image --name "$CLUSTER_NAME" "streamy-$image:$IMAGE_TAG"
	fi
done

log "installing release '$RELEASE' into namespace '$NAMESPACE'"
helm upgrade --install "$RELEASE" "$REPO_ROOT/deploy/helm/streamy" \
	--kube-context "$KUBE_CONTEXT" \
	--namespace "$NAMESPACE" --create-namespace \
	--values "$REPO_ROOT/deploy/kind/values.yaml" \
	"${helm_images[@]}" \
	--wait --wait-for-jobs --timeout "${HELM_TIMEOUT:-10m}" \
	"$@"

kubectl --context "$KUBE_CONTEXT" --namespace "$NAMESPACE" get pods
log "API on http://localhost:8080, S3 on http://localhost:9000, images on http://localhost:9002, Prometheus on http://localhost:9090"
