#!/usr/bin/env bash
# Builds the binaries of a version and publishes them as a GitHub Release.
#
#   scripts/publish-release.sh v0.2.0
#
# Called by the Forgejo CI when a tag arrives (.forgejo/workflows/release.yml),
# but it also works by hand with GH_TOKEN set, which is how it is tested
# without waiting for a real release.
#
# It lives in a script and not inside the workflow so it can be run manually:
# logic that only runs in CI is the logic nobody tests until it breaks.
#
# Requirements: go, git, curl, sha256sum and python3 (all present in the
# official Go image, which is where the job runs; jq is deliberately not
# needed because that image does not ship it).
set -euo pipefail
cd "$(dirname "$0")/.."

err() { echo "error: $*" >&2; exit 1; }
step() { echo; echo ">> $*"; }

TAG="${1:-}"
[ -n "$TAG" ] || err "usage: $0 <vX.Y.Z>"
[[ "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || err "the tag must be vX.Y.Z, not '$TAG'"

[ -n "${GH_TOKEN:-}" ] || err "GH_TOKEN is not set (GitHub token with write access to Contents)"
REPO="${GH_REPO:-jfrmorales/ssh-turbo}"
MODULE="github.com/jfrmorales/ssh-turbo"

# A separate directory so a manual run does not clobber the dist/ of whoever runs it.
OUT="dist/release"
rm -rf "$OUT"
mkdir -p "$OUT"

# --- binaries ----------------------------------------------------------------
#
# The version comes from the tag and not from `git describe`: the CI clone is
# shallow and may have neither tags nor history to describe. It also
# guarantees the binary reports exactly what the tag says.

step "building $TAG"
FILES=()
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
	os="${target%/*}"
	arch="${target#*/}"
	name="ssh-turbo_${os}_${arch}"
	[ "$os" = "windows" ] && name="$name.exe"
	echo "   $name"
	CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
		-ldflags "-s -w -X $MODULE/internal/version.Version=$TAG" \
		-o "$OUT/$name" ./cmd/ssh-turbo
	FILES+=("$name")
done

( cd "$OUT" && sha256sum "${FILES[@]}" > checksums.txt )
ls -lh "$OUT"

# --- notes -------------------------------------------------------------------

NOTES="ssh-turbo $TAG

Install or update:

    curl -fsSL https://raw.githubusercontent.com/$REPO/main/install.sh | bash
    ssh-turbo update

Every binary is listed in \`checksums.txt\` (sha256); \`install.sh\` and \`ssh-turbo update\` verify it before replacing anything."

# --- release -----------------------------------------------------------------

API="${GH_API_URL:-https://api.github.com}/repos/$REPO"
UPLOADS="${GH_UPLOAD_URL:-https://uploads.github.com}/repos/$REPO"
HDR=(-H "Authorization: Bearer $GH_TOKEN" -H "Accept: application/vnd.github+json"
     -H "X-GitHub-Api-Version: 2022-11-28")

# The release id is extracted with python3, not grep: the response has many
# "id" fields (author, assets...) and taking the first one is a trap.
get_id() { python3 -c 'import sys,json; d=json.load(sys.stdin); print(d.get("id","") or "")'; }

# Wait for GitHub to have the tag, and do NOT create it from here.
#
# The tag is pushed to every remote and Forgejo starts this job on receipt; if
# Forgejo is first, this job can run before GitHub has anything and creating
# the release answers 422 "Published releases must have a valid tag". Sending
# `target_commitish` would make GitHub create a lightweight tag itself, and
# the later push of the annotated tag would then be rejected, leaving the two
# remotes with different tags for the same version. A loud failure is better
# than two remotes that disagree, so the tag is always created by the push and
# this script only waits to see it.
step "waiting for GitHub to have tag $TAG"
delay=2
seen=0
for attempt in 1 2 3 4 5 6 7; do   # ~4 min in total
	if curl -sSf -o /dev/null "${HDR[@]}" "$API/git/ref/tags/$TAG" 2>/dev/null; then
		seen=1
		break
	fi
	echo "   not yet; retry $attempt in ${delay}s"
	sleep "$delay"
	[ "$delay" -lt 60 ] && delay=$((delay * 2))
done
[ "$seen" -eq 1 ] || err "GitHub does not have tag $TAG. Push it first:
   git push origin $TAG"

step "creating the release in $REPO"
BODY="$(python3 -c '
import json, sys
tag = sys.argv[1]
print(json.dumps({
    "tag_name": tag,
    "name": tag,
    "body": sys.stdin.read(),
    "draft": False,
    "prerelease": False,
}))' "$TAG" <<< "$NOTES")"

RESP="$(curl -sS -X POST "${HDR[@]}" "$API/releases" -d "$BODY")"
ID="$(printf '%s' "$RESP" | get_id || true)"

if [ -z "$ID" ]; then
	# Normally the release already exists (second attempt of the job, or it was
	# created by hand). Reuse it instead of failing.
	ID="$(curl -sS "${HDR[@]}" "$API/releases/tags/$TAG" | get_id || true)"
	[ -n "$ID" ] || err "could not create or find release $TAG. GitHub answered:
$RESP"
	echo "   the release already existed (id $ID); reusing it"
else
	echo "   created (id $ID)"
fi

# --- files -------------------------------------------------------------------
#
# A file with the same name is deleted before uploading: GitHub rejects an
# asset whose name is already taken, and without this a retried job failed.

step "uploading files"
EXISTING="$(curl -sS "${HDR[@]}" "$API/releases/$ID/assets")"
for f in "$OUT"/*; do
	name="$(basename "$f")"
	old="$(printf '%s' "$EXISTING" | python3 -c '
import sys, json
name = sys.argv[1]
for a in json.load(sys.stdin):
    if a.get("name") == name:
        print(a["id"]); break
' "$name" || true)"
	if [ -n "$old" ]; then
		curl -sS -X DELETE "${HDR[@]}" "$API/releases/assets/$old" >/dev/null
		echo "   replacing $name"
	fi
	curl -sSf -X POST "${HDR[@]}" \
		-H "Content-Type: application/octet-stream" \
		--data-binary @"$f" \
		"$UPLOADS/releases/$ID/assets?name=$name" >/dev/null
	echo "   ok $name"
done

echo
echo "Published: https://github.com/$REPO/releases/tag/$TAG"
