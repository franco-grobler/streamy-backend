#!/bin/bash
set -e

root="$(dirname "$0")/.."

generate_api_docs() {
	local module="$1"

	local api_spec_path="$root/cmd/$module/api.yaml"

	local docs_output_dir="$root/docs/api/$module"
	local code_output_dir="$root/internal/$module/api"

	local docs_output_file="$docs_output_dir/openapi.yaml"
	local code_output_file="$code_output_dir/gen.go"

	mkdir -p "$docs_output_dir" "$code_output_dir"
	redocly bundle "$api_spec_path" -o "$docs_output_file"
	oapi-codegen -config "$root/oapi-cfg.yaml" -o "$code_output_file" "$docs_output_file"
}

# The types shared between modules. This spec declares no paths, so there is
# nothing to bundle and it is generated straight from source. It runs before
# the modules because anything referencing it needs it to exist first.
generate_shared_schemas() {
	local schemas_dir="$root/pkg/schemas"

	oapi-codegen \
		-config "$schemas_dir/oapi-cfg.yaml" \
		-o "$schemas_dir/schemas.gen.go" \
		"$schemas_dir/openapi.yaml"
}

echo "Generating shared schemas"
generate_shared_schemas

for i in "$@"; do
	echo "Generating API docs for module: $i"
	generate_api_docs "$i"
done
