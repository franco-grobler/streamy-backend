#!/bin/sh
# Sets up a Garage node for Streamy through its admin API: gives a lone node
# its layout, imports the access key, creates the private and public buckets,
# grants the key both, and opens the public one to the website endpoint under
# each host clients read it by. Every step is idempotent, so it runs on every
# install and upgrade. Shared by the chart's bootstrap Job, deploy/garage/dev.sh
# and CI.
#
# Environment:
#   ADMIN               the admin API, e.g. http://garage:3903
#   ADMIN_TOKEN         its bearer token
#   ACCESS_KEY          GK and 24 hex digits
#   SECRET_KEY          64 hex digits
#   BUCKET              the private bucket
#   PUBLIC_BUCKET       the public bucket
#   PUBLIC_ALIASES      hosts the public bucket answers to, space separated
#   CAPACITY            the node's capacity, in bytes
#   ALLOW_CREATE_BUCKET true lets the key create buckets (tests make one each)
#   WAIT_SECONDS        how long to wait for the admin API (default 300)
set -eu

case "$ACCESS_KEY" in
  GK????????????????????????) ;;
  *) echo "storage access key must be GK and 24 hex digits for Garage" >&2; exit 1 ;;
esac
if [ "${#SECRET_KEY}" -ne 64 ]; then
  echo "storage secret key must be 64 hex digits for Garage" >&2
  exit 1
fi

api() { # METHOD PATH [JSON]
  if [ $# -ge 3 ]; then
    curl -fsS -X "$1" -H "Authorization: Bearer $ADMIN_TOKEN" \
      -H 'Content-Type: application/json' -d "$3" "$ADMIN/v2/$2"
  else
    curl -fsS -X "$1" -H "Authorization: Bearer $ADMIN_TOKEN" "$ADMIN/v2/$2"
  fi
}
# The first value of a JSON field, which is all this needs from a reply.
field() {
  tr -d '\n' | grep -o "\"$1\": *\"\{0,1\}[^\",}]*" | head -n 1 | sed 's/^[^:]*: *"\{0,1\}//'
}

waited=0
until api GET GetClusterStatus >/dev/null 2>&1; do
  if [ "$waited" -ge "${WAIT_SECONDS:-300}" ]; then
    echo "garage's admin API at $ADMIN did not answer within ${WAIT_SECONDS:-300}s" >&2
    exit 1
  fi
  echo "waiting for garage"
  sleep 2
  waited=$((waited + 2))
done

if api GET GetClusterLayout | tr -d '\n ' | grep -q '"roles":\[\]'; then
  node=$(api GET GetClusterStatus | field id)
  version=$(api GET GetClusterLayout | field version)
  api POST UpdateClusterLayout \
    "{\"roles\":[{\"id\":\"$node\",\"zone\":\"dc1\",\"capacity\":$CAPACITY,\"tags\":[]}]}" >/dev/null
  api POST ApplyClusterLayout "{\"version\":$((version + 1))}" >/dev/null
  echo "layout: assigned node $node"
fi

if ! api GET "GetKeyInfo?id=$ACCESS_KEY" >/dev/null 2>&1; then
  api POST ImportKey \
    "{\"accessKeyId\":\"$ACCESS_KEY\",\"secretAccessKey\":\"$SECRET_KEY\",\"name\":\"streamy\"}" >/dev/null
  echo "key: imported $ACCESS_KEY"
fi
if [ "${ALLOW_CREATE_BUCKET:-false}" = true ]; then
  api POST "UpdateKey?id=$ACCESS_KEY" '{"allow":{"createBucket":true}}' >/dev/null
fi

# bucket ALIAS: creates the bucket if needed, grants the key, prints its id.
bucket() {
  id=$(api GET "GetBucketInfo?globalAlias=$1" 2>/dev/null | field id || true)
  if [ -z "$id" ]; then
    id=$(api POST CreateBucket "{\"globalAlias\":\"$1\"}" | field id)
    echo "bucket: created $1" >&2
  fi
  api POST AllowBucketKey \
    "{\"bucketId\":\"$id\",\"accessKeyId\":\"$ACCESS_KEY\",\"permissions\":{\"read\":true,\"write\":true,\"owner\":true}}" >/dev/null
  echo "$id"
}

bucket "$BUCKET" >/dev/null
public=$(bucket "$PUBLIC_BUCKET")
api POST "UpdateBucket?id=$public" \
  '{"websiteAccess":{"enabled":true,"indexDocument":"index.html"}}' >/dev/null
for alias in $PUBLIC_ALIASES; do
  owner=$(api GET "GetBucketInfo?globalAlias=$alias" 2>/dev/null | field id || true)
  if [ -z "$owner" ]; then
    api POST AddBucketAlias "{\"bucketId\":\"$public\",\"globalAlias\":\"$alias\"}" >/dev/null
    echo "bucket: $PUBLIC_BUCKET answers to $alias"
  elif [ "$owner" != "$public" ]; then
    echo "alias $alias already names another bucket" >&2
    exit 1
  fi
done

echo "ready: $BUCKET private, $PUBLIC_BUCKET public as: $PUBLIC_ALIASES"
