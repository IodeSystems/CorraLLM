#!/usr/bin/env bash
# handoff-check: the pre-handoff gate. Refuse a hand-to-review when the task
# branch has no commits of its own relative to base — the work then exists only
# as uncommitted files in the tree, and nothing a reviewer can read would land.
#
# The decision lives in internal/handoffgate (go test ./internal/handoffgate);
# this script is the thin entry point the Makefile's declared check surface
# invokes, so the gate runs on the ready transition.
#
# Usage:
#   scripts/handoff-check.sh            # HEAD against main
#   scripts/handoff-check.sh BRANCH BASE
#
# Exit 0 allows the hand-off; exit 1 refuses it and names the missing work.
set -uo pipefail

branch="${1:-HEAD}"
base="${2:-main}"

# Run the tested decision from the repo root, so the refs resolve.
cd "$(git rev-parse --show-toplevel)" || exit 2

exec go run ./cmd/handoffcheck "$branch" "$base"
