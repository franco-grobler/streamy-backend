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
#   MODE          the build to install: monolith (default) or microservices
#   BUILD_ONLY    space separated subset of images to build: monolith,
#                 key-replacer, gateway and the modules (auth, users, ...);
#                 by default, every image MODE needs
#   HELM_TIMEOUT  how long Helm waits for the release (10m)
set -euo pipefail

# shellcheck source=deploy/kind/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require docker kind kubectl helm

MODE="${MODE:-monolith}"
MODULES="auth users video transcode playback engagement comments playlists search feed notifications analytics recommendations"
case "$MODE" in
monolith) default_images="monolith key-replacer" ;;
microservices) default_images="key-replacer gateway $MODULES" ;;
*)
	echo "MODE must be monolith or microservices, not '$MODE'" >&2
	exit 1
	;;
esac
BUILD_ONLY="${BUILD_ONLY:-$default_images}"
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

# Every image the mode runs is deployed at IMAGE_TAG; BUILD_ONLY narrows only
# what is built and loaded, so the rest must already be loaded at that tag.
helm_images=()
for image in $default_images; do
	case "$image" in
	monolith) helm_images+=(--set "monolith.image.tag=$IMAGE_TAG") ;;
	key-replacer) helm_images+=(--set "auth.keyReplacer.image.tag=$IMAGE_TAG") ;;
	gateway) helm_images+=(--set "microservices.gateway.image.tag=$IMAGE_TAG") ;;
	*) helm_images+=(--set "microservices.modules.$image.image.tag=$IMAGE_TAG") ;;
	esac
done

for image in $BUILD_ONLY; do
	case "$image" in
	monolith)
		containerfile="$REPO_ROOT/deploy/monolith/Containerfile"
		build_args=()
		;;
	key-replacer)
		containerfile="$REPO_ROOT/deploy/Containerfile"
		build_args=(--build-arg "MODULE=key-replacer")
		;;
	gateway | auth | users | video | transcode | playback | engagement | comments | playlists | search | feed | notifications | analytics | recommendations)
		containerfile="$REPO_ROOT/deploy/service/Containerfile"
		build_args=(--build-arg "MODULE=$image")
		if [ "$image" = transcode ]; then
			build_args+=(--build-arg "FFMPEG=yes")
		fi
		;;
	*)
		echo "unknown image '$image' in BUILD_ONLY" >&2
		exit 1
		;;
	esac
	if [ "${SKIP_BUILD:-0}" != 1 ]; then
		log "building streamy-$image:$IMAGE_TAG"
		docker build -f "$containerfile" "${build_args[@]}" \
			-t "streamy-$image:$IMAGE_TAG" "$REPO_ROOT"
		log "loading streamy-$image:$IMAGE_TAG into kind"
		kind load docker-image --name "$CLUSTER_NAME" "streamy-$image:$IMAGE_TAG"
	fi
done

# Switching an installed release between builds moves the API's NodePort from
# one Service to another (the monolith's to the gateway's, or back). Helm
# creates the new Service before it deletes the old one, and Kubernetes
# refuses a port that is still allocated, so the old Service gives it up
# first. It is deleted by the upgrade either way.
case "$RELEASE" in
*streamy*) fullname="$RELEASE" ;;
*) fullname="$RELEASE-streamy" ;;
esac
case "$MODE" in
monolith) old_api="$fullname-gateway" ;;
*) old_api="$fullname-monolith" ;;
esac
if kubectl --context "$KUBE_CONTEXT" --namespace "$NAMESPACE" get service "$old_api" \
	-o jsonpath='{.spec.type}' 2>/dev/null | grep -qx NodePort; then
	log "switching to $MODE: releasing $old_api's NodePort"
	kubectl --context "$KUBE_CONTEXT" --namespace "$NAMESPACE" patch service "$old_api" \
		--type merge --patch '{"spec":{"type":"ClusterIP"}}' >/dev/null
fi

log "installing release '$RELEASE' into namespace '$NAMESPACE'"
helm upgrade --install "$RELEASE" "$REPO_ROOT/deploy/helm/streamy" \
	--kube-context "$KUBE_CONTEXT" \
	--namespace "$NAMESPACE" --create-namespace \
	--values "$REPO_ROOT/deploy/kind/values.yaml" \
	--set "mode=$MODE" \
	"${helm_images[@]}" \
	--wait --wait-for-jobs --timeout "${HELM_TIMEOUT:-10m}" \
	"$@"

kubectl --context "$KUBE_CONTEXT" --namespace "$NAMESPACE" get pods
log "API on http://localhost:8080, S3 on http://localhost:9000, images on http://localhost:9002, Prometheus on http://localhost:9090"
