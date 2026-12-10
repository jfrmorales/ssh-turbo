#!/usr/bin/env bash
# Tags a version and pushes the tag to every remote. Called by: make release V=0.2.0
#
# Pushing the tag is what starts the release: the Forgejo CI
# (.forgejo/workflows/release.yml) builds the binaries and publishes them to
# GitHub Releases. Everything before the push is reversible: if a check fails
# the local tag is removed and the repository is left as it was. After the
# push nothing is rewritten; the state of every remote is reported instead.
set -euo pipefail
cd "$(dirname "$0")/.."

err() { echo "error: $*" >&2; exit 1; }
step() { echo; echo ">> $*"; }

VERSION="${1:-}"
[ -n "$VERSION" ] || err "usage: $0 <X.Y.Z>   (or: make release V=0.2.0)"
VERSION="${VERSION#v}"
[[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || err "the version must be X.Y.Z, not '$VERSION'"
TAG="v$VERSION"

BRANCH="$(git rev-parse --abbrev-ref HEAD)"
[ "$BRANCH" = "main" ] || err "you are on '$BRANCH'; releases are cut from main"
[ -z "$(git status --porcelain)" ] || err "there are uncommitted changes; commit or stash them first"
git rev-parse -q --verify "refs/tags/$TAG" >/dev/null && err "tag $TAG already exists"

REMOTES=()
# GitHub first: the release job must find the tag there (see publish-release.sh).
for r in $(git remote); do
	case "$(git remote get-url --push "$r")" in *github.com*) REMOTES=("$r" "${REMOTES[@]}") ;; *) REMOTES+=("$r") ;; esac
done
[ "${#REMOTES[@]}" -gt 0 ] || err "no git remotes configured"

for r in "${REMOTES[@]}"; do
	git fetch -q "$r" main 2>/dev/null || err "cannot reach remote '$r'"
	if [ "$(git rev-parse HEAD)" != "$(git rev-parse "$r/main" 2>/dev/null || echo none)" ] \
		&& ! git merge-base --is-ancestor HEAD "$r/main" 2>/dev/null; then
		echo "   note: HEAD is not on $r/main yet; push main first or the tag will point to unpublished code" >&2
	fi
done

step "checking ($TAG)"
cleanup() { git tag -d "$TAG" >/dev/null 2>&1 || true; }
trap cleanup ERR
test -z "$(gofmt -l .)" || err "gofmt reports unformatted files"
go test -vet=all ./... -timeout 15m

step "tagging $TAG"
git tag -a "$TAG" -m "ssh-turbo $TAG"
trap - ERR

step "pushing $TAG"
failed=0
for r in "${REMOTES[@]}"; do
	if git push "$r" "$TAG"; then
		echo "   ok $r"
	else
		echo "   FAILED $r  (retry with: git push $r $TAG)" >&2
		failed=1
	fi
done
[ "$failed" -eq 0 ] || err "the tag was not pushed everywhere; it is NOT rolled back. Fix the remote and push it again"

echo
echo "Tag $TAG pushed. The Forgejo CI will build and publish the GitHub Release."
