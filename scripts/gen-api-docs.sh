#!/bin/bash

module="$1"

generate_api_docs() {
	local module="$1"
	local api_spec_path="cmd/$module/api.yaml"
	local output_dir="docs/api/$module"

	mkdir -p "$output_dir"
	redocly bundle "$api_spec_path" -o "$output_dir/openapi.yaml"
}

if [ -z "$module" ]; then
	echo "Usage: $0 <module-name>..."
	exit 1
fi

for i in "$@"; do
	generate_api_docs "$i"
done
