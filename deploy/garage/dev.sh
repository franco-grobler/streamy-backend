#!/bin/sh
# A throwaway single-node Garage for the S3 integration tests and local
# development, set up as the chart sets up the cluster's (bootstrap.sh):
#
#   deploy/garage/dev.sh start   run it in the background and print the test env
#   deploy/garage/dev.sh stop    stop it and delete its data
#
# The garage binary comes from devbox (garage_2) or, in CI, the release
# download. Everything lives under GARAGE_DIR, which stop deletes.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
dir=${GARAGE_DIR:-${TMPDIR:-/tmp}/streamy-garage}
s3_port=${GARAGE_S3_PORT:-29000}
web_port=${GARAGE_WEB_PORT:-29002}
admin_port=${GARAGE_ADMIN_PORT:-29003}
rpc_port=${GARAGE_RPC_PORT:-29001}

# Fixed development credentials, in the shapes Garage requires. Never used
# outside a throwaway node.
export ACCESS_KEY=GK0123456789abcdef01234567
export SECRET_KEY=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
export ADMIN_TOKEN=streamy-dev-admin-token

running() { [ -f "$dir/garage.pid" ] && kill -0 "$(cat "$dir/garage.pid")" 2>/dev/null; }

stop() {
	if running; then
		pid=$(cat "$dir/garage.pid")
		kill "$pid"
		while kill -0 "$pid" 2>/dev/null; do sleep 0.2; done
	fi
	rm -rf "$dir"
}

case "${1:-}" in
start)
	if running; then
		echo "garage is already running from $dir; stop it first" >&2
		exit 1
	fi
	mkdir -p "$dir/meta" "$dir/data"
	cat >"$dir/garage.toml" <<EOF
metadata_dir = "$dir/meta"
data_dir = "$dir/data"
db_engine = "lmdb"
replication_factor = 1
rpc_bind_addr = "127.0.0.1:$rpc_port"
rpc_public_addr = "127.0.0.1:$rpc_port"
rpc_secret = "$(printf '%064d' 0)"

[s3_api]
s3_region = "us-east-1"
api_bind_addr = "127.0.0.1:$s3_port"

[s3_web]
bind_addr = "127.0.0.1:$web_port"
root_domain = ".web.garage.invalid"

[admin]
api_bind_addr = "127.0.0.1:$admin_port"
admin_token = "$ADMIN_TOKEN"
EOF
	# nohup: in CI the step's shell exits while the server must keep running.
	nohup garage -c "$dir/garage.toml" server >"$dir/garage.log" 2>&1 &
	echo $! >"$dir/garage.pid"

	# A node that starts takes seconds; one that cannot start never answers.
	if ! WAIT_SECONDS=60 ADMIN=http://127.0.0.1:$admin_port BUCKET=streamy PUBLIC_BUCKET=streamy-public \
		PUBLIC_ALIASES=localhost CAPACITY=1000000000 ALLOW_CREATE_BUCKET=true \
		"$here/bootstrap.sh" >&2; then
		cat "$dir/garage.log" >&2
		stop
		exit 1
	fi

	cat <<EOF
export STREAMY_TEST_S3_ENDPOINT=127.0.0.1:$s3_port
export STREAMY_TEST_S3_ACCESS_KEY=$ACCESS_KEY
export STREAMY_TEST_S3_SECRET_KEY=$SECRET_KEY
EOF
	;;
stop)
	stop
	;;
*)
	echo "usage: $0 start|stop" >&2
	exit 2
	;;
esac
