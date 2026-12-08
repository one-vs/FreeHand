# Acceptance check A9: size, start-up time and memory of freehand against the targets.
# Usage: scripts/bench.ps1 [-bin PATH] [-idle 60s] [-runs 20]
$ErrorActionPreference = 'Stop'
Push-Location (Join-Path $PSScriptRoot '..')
try {
    go run ./scripts/bench @args
    exit $LASTEXITCODE
} finally {
    Pop-Location
}
