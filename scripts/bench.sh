#!/bin/sh
# Acceptance check A9: size, start-up time and memory of freehand against the targets.
# Usage: scripts/bench.sh [-bin PATH] [-idle 60s] [-runs 20]
set -e
cd "$(dirname "$0")/.."
exec go run ./scripts/bench "$@"
