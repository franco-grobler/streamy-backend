#!/usr/bin/env bash
# Tear down what up.sh created.
#
#   devbox run -- deploy/kind/down.sh            uninstall the release only
#   devbox run -- deploy/kind/down.sh --cluster  delete the whole kind cluster
#
# Uninstalling keeps the PostgreSQL and Garage volumes and their credentials, so
# a following up.sh comes back with the same data. Pass --purge to delete those
# too.
set -euo pipefail

# shellcheck source=deploy/kind/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require kind kubectl helm

case "${1:-}" in
--cluster)
	log "deleting kind cluster '$CLUSTER_NAME'"
	kind delete cluster --name "$CLUSTER_NAME"
	;;
--purge | "")
	log "uninstalling release '$RELEASE'"
	helm uninstall "$RELEASE" --kube-context "$KUBE_CONTEXT" --namespace "$NAMESPACE" --wait --ignore-not-found
	if [ "${1:-}" = --purge ]; then
		log "deleting the namespace '$NAMESPACE', with its volumes and credentials"
		kubectl --context "$KUBE_CONTEXT" delete namespace "$NAMESPACE" --ignore-not-found --wait
	fi
	;;
*)
	echo "usage: $0 [--cluster|--purge]" >&2
	exit 2
	;;
esac
