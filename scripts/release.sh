#!/usr/bin/env bash
# A tag's release: the same notes and files on Forgejo and on GitHub, so
# either can be cited. The release workflow (.forgejo/workflows/release.yml)
# runs it; `just release-assets` builds the files locally to look at.
#
#   scripts/release.sh install-git-cliff
#       installs GIT_CLIFF_VERSION's Linux x86_64 binary to /usr/local/bin,
#       checked against GIT_CLIFF_SHA512, as CI does
#
#   scripts/release.sh assets <tag> <dir>
#       the tag's notes (its section of the changelog, from cliff.toml) as
#       <dir>/notes.md, the tagged tree as streamy-backend-<version>.tar.gz
#       and .zip, and SHA256SUMS over the two archives
#
#   scripts/release.sh publish forgejo|github <tag> <dir>
#       creates the tag's release on that forge, or updates its notes if it
#       exists, and uploads every file in <dir> but notes.md, replacing one
#       of the same name, so a failed run can be run again. Needs API (the
#       forge's API root, e.g. https://api.github.com), REPO (owner/name) and
#       TOKEN in the environment. The release goes on the tag as it is
#       there, and is never what makes it: GitHub's tags are locked to
#       Forgejo's push mirror (homelab-infra's "Forgejo mirror" ruleset), so
#       on GitHub it waits up to MIRROR_WAIT seconds (default 600) for the
#       mirror to bring the tag, and stops if the tag there is another commit.
#
# Needs git, git-cliff, curl and jq (publish only).
set -euo pipefail

usage() {
	echo "usage: $0 install-git-cliff | assets <tag> <dir> | publish forgejo|github <tag> <dir>" >&2
	exit 2
}

install_git_cliff() {
	: "${GIT_CLIFF_VERSION:?set GIT_CLIFF_VERSION}" "${GIT_CLIFF_SHA512:?set GIT_CLIFF_SHA512}"
	local tarball="git-cliff-${GIT_CLIFF_VERSION}-x86_64-unknown-linux-musl.tar.gz" tmp
	tmp=$(mktemp -d)
	curl -fsSLo "$tmp/$tarball" "https://github.com/orhun/git-cliff/releases/download/v${GIT_CLIFF_VERSION}/$tarball"
	(cd "$tmp" && echo "$GIT_CLIFF_SHA512  $tarball" | sha512sum -c -)
	tar -xzf "$tmp/$tarball" --strip-components=1 -C /usr/local/bin "git-cliff-${GIT_CLIFF_VERSION}/git-cliff"
	rm -rf "$tmp"
	git-cliff --version
}

assets() { # <tag> <dir>
	local tag=$1 dir=$2 version=${1#v} name
	name="streamy-backend-$version"
	git rev-parse -q --verify "refs/tags/$tag" >/dev/null || {
		echo "no tag $tag" >&2
		exit 1
	}
	# The committed changelog must already name the release: `just changelog
	# <tag>` before tagging, so the tagged tree carries its own notes.
	grep -q "^## \[$version\]" <(git show "$tag:CHANGELOG.md" 2>/dev/null) || {
		echo "CHANGELOG.md at $tag has no [$version] section; run 'just changelog $tag' and commit it before tagging" >&2
		exit 1
	}
	mkdir -p "$dir"
	git cliff --config cliff.toml --strip all "$(git describe --tags --abbrev=0 "$tag^" 2>/dev/null || git rev-list --max-parents=0 "$tag")..$tag" \
		>"$dir/notes.md"
	[ -s "$dir/notes.md" ] || {
		echo "git cliff wrote no notes for $tag" >&2
		exit 1
	}
	git archive --format=tar.gz --prefix="$name/" -o "$dir/$name.tar.gz" "$tag"
	git archive --format=zip --prefix="$name/" -o "$dir/$name.zip" "$tag"
	(cd "$dir" && sha256sum "$name.tar.gz" "$name.zip" >SHA256SUMS)
	ls -l "$dir"
}

# curl against the forge's API, failing on an HTTP error with its body.
call() { # <method> <url> [curl args...]
	local method=$1 url=$2 out status
	shift 2
	out=$(mktemp)
	status=$(curl -sS -o "$out" -w '%{http_code}' -X "$method" -H "$AUTH" -H "Accept: application/json" "$@" "$url")
	if [ "${status:0:1}" != 2 ]; then
		echo "$method $url: HTTP $status" >&2
		cat "$out" >&2
		rm -f "$out"
		return 1
	fi
	cat "$out"
	rm -f "$out"
}

publish() { # forgejo|github <tag> <dir>
	local forge=$1 tag=$2 dir=$3 commit release id body file name
	: "${API:?set API}" "${REPO:?set REPO}" "${TOKEN:?set TOKEN}"
	commit=$(git rev-parse "$tag^{commit}")
	case $forge in
	forgejo) AUTH="Authorization: token $TOKEN" ;;
	github)
		AUTH="Authorization: Bearer $TOKEN"
		local there waited=0 basic
		basic=$(printf 'x-access-token:%s' "$TOKEN" | base64 | tr -d '\n')
		# The tag's commit: an annotated tag's peeled line sorts after its own.
		until there=$(git -c "http.extraHeader=Authorization: Basic $basic" \
			ls-remote "https://github.com/$REPO.git" "refs/tags/$tag" "refs/tags/$tag^{}" |
			sort -k2 | tail -1 | cut -f1) && [ -n "$there" ]; do
			if [ "$waited" -ge "${MIRROR_WAIT:-600}" ]; then
				echo "$tag did not reach GitHub in ${MIRROR_WAIT:-600} s; is Forgejo's push mirror running?" >&2
				exit 1
			fi
			echo "waiting for the push mirror to bring $tag to GitHub"
			sleep 10
			waited=$((waited + 10))
		done
		if [ "$there" != "$commit" ]; then
			echo "GitHub's $tag is $there, not $commit" >&2
			exit 1
		fi
		;;
	*) usage ;;
	esac

	body=$(jq -n --arg tag "$tag" --rawfile notes "$dir/notes.md" \
		'{tag_name: $tag, name: $tag, body: $notes, draft: false, prerelease: false}')
	if release=$(call GET "$API/repos/$REPO/releases/tags/$tag" 2>/dev/null); then
		id=$(jq -r .id <<<"$release")
		echo "updating $forge release $id"
		release=$(call PATCH "$API/repos/$REPO/releases/$id" -H "Content-Type: application/json" -d "$body")
	else
		echo "creating $forge release $tag"
		release=$(call POST "$API/repos/$REPO/releases" -H "Content-Type: application/json" -d "$body")
		id=$(jq -r .id <<<"$release")
	fi

	for file in "$dir"/*; do
		name=$(basename "$file")
		[ "$name" = notes.md ] && continue
		# The forge's asset of this name, from an earlier run, goes first.
		jq -r --arg name "$name" '.assets[] | select(.name == $name) | .id' <<<"$release" |
			while read -r old; do
				if [ "$forge" = github ]; then
					call DELETE "$API/repos/$REPO/releases/assets/$old" >/dev/null
				else
					call DELETE "$API/repos/$REPO/releases/$id/assets/$old" >/dev/null
				fi
			done
		echo "uploading $name"
		if [ "$forge" = github ]; then
			call POST "https://uploads.github.com/repos/$REPO/releases/$id/assets?name=$name" \
				-H "Content-Type: application/octet-stream" --data-binary "@$file" >/dev/null
		else
			call POST "$API/repos/$REPO/releases/$id/assets?name=$name" -F "attachment=@$file" >/dev/null
		fi
	done
	jq -r '.html_url' <<<"$release"
}

[ $# -ge 1 ] || usage
case $1 in
install-git-cliff)
	[ $# -eq 1 ] || usage
	install_git_cliff
	;;
assets)
	[ $# -eq 3 ] || usage
	assets "$2" "$3"
	;;
publish)
	[ $# -eq 4 ] || usage
	publish "$2" "$3" "$4"
	;;
*) usage ;;
esac
