#!/bin/bash
#
# Report changes to the exported API surface against a baseline commit.
#
# The backward-compatibility constraint is otherwise enforced only by review,
# and nearly every phase of this project added fields to exported structs. This
# makes an incompatible change visible rather than incidental.
#
# Usage:
#   ./apidiff.sh [baseline-ref]        # default: HEAD
#
# Exit status is 0 only when the comparison ran and found nothing
# incompatible. It is 1 when it found an incompatible change, and also when it
# could not run at all - go or apidiff missing, the baseline not exportable,
# either tree failing to load - because a check that did not run has not
# passed. CI can gate on it.
#
# apidiff classifies changes for us:
#   "Incompatible changes" — removals and signature changes; these break callers
#   "Compatible changes"   — additions; these are fine
#
# Note that adding a field to an exported struct is reported as compatible, and
# is: it only affects unkeyed composite literals, which Go's own compatibility
# promise already excludes.
#
# One incompatible change is expected and excused: a new value for
# LibraryVersion. apidiff counts any change to a constant's value as breaking,
# because a caller could use the constant in a constant expression, but every
# release must move this one (report.go). Removing it or changing its type
# still fails.

set -uo pipefail

BASE="${1:-HEAD}"
PKG="github.com/aoiflux/libext"
RELEASE_VERSION_BUMP='^- LibraryVersion: value changed from "[^"]*" to "[^"]*"$'

fail() {
	echo "$*" >&2
	exit 1
}

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd) || fail "could not find the repository root"

command -v go >/dev/null || fail "missing go"

if ! command -v apidiff >/dev/null; then
	echo "installing apidiff..." >&2
	go install golang.org/x/exp/cmd/apidiff@latest || fail "could not install apidiff"
	# go install writes to GOBIN when that is set, and to the first GOPATH
	# entry's bin directory otherwise.
	gobin=$(go env GOBIN) || fail "could not read GOBIN"
	gopath=$(go env GOPATH) || fail "could not read GOPATH"
	PATH="$PATH:${gobin:-${gopath%%:*}/bin}"
	command -v apidiff >/dev/null || fail "apidiff was installed but is not on PATH"
fi

WORK=$(mktemp -d) || fail "could not create a scratch directory"
trap 'rm -rf "$WORK"' EXIT

cd "$REPO_ROOT" || fail "could not enter $REPO_ROOT"

# Export the baseline tree into a scratch worktree so the working copy is left
# untouched — this script must never modify the repository it inspects.
git archive "$BASE" | (mkdir -p "$WORK/base" && tar -x -C "$WORK/base") ||
	fail "could not export $BASE"

echo "baseline: $BASE"
# Read the baseline from inside the exported tree. apidiff resolves a directory
# argument against the module of the current directory, so pointing it at the
# export from here reports it as outside the main module.
(cd "$WORK/base" && apidiff -w "$WORK/old.api" .) || fail "could not read baseline API"

# apidiff exits 0 whatever it finds and non-zero only when it cannot load a
# package, so its status says whether a comparison happened at all. Without
# this check a tree that does not compile reads as one with no changes.
OUT=$(apidiff "$WORK/old.api" . 2>&1) || {
	echo "$OUT" >&2
	fail "could not read the working tree's API"
}
echo "$OUT"

# -incompatible lists the breaking changes alone, one per line. Every line but
# the release's own version bump counts - including one in a shape this script
# does not recognise, which must fail the check rather than slip past it.
BREAKS=$(apidiff -incompatible "$WORK/old.api" . 2>&1) || {
	echo "$BREAKS" >&2
	fail "could not list the incompatible changes"
}
counted=0
version_bump=0
while IFS= read -r line; do
	[ -n "$line" ] || continue
	if [[ $line =~ $RELEASE_VERSION_BUMP ]]; then
		version_bump=1
		continue
	fi
	counted=$((counted + 1))
done <<<"$BREAKS"

if [ "$counted" -gt 0 ]; then
	echo
	fail "FAIL: the exported surface changed incompatibly against $BASE"
fi

if [ "$version_bump" -eq 1 ]; then
	echo
	echo "note: the LibraryVersion value change is the release's version bump and is not counted"
fi

echo
echo "OK: no incompatible changes to $PKG against $BASE"
