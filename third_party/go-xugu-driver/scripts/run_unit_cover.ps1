# Stage 4 §8.6 helper — generate-layer line coverage (cwd: src/xugu-go).
# PowerShell splits on '.' in bare -coverprofile=coverage.out; always quote.
$ErrorActionPreference = "Stop"
$env:CGO_ENABLED = "0"
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

$out = Join-Path $root "coverage.out"
$func = Join-Path $root "coverage-func.txt"
Remove-Item -ErrorAction SilentlyContinue $out, $func

# Self-coverage per package (Gate argv A)
go test -count=1 -covermode=count "./..."
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

# Merged profile with -coverpkg so cross-package hits count (Gate argv B / §8.6 corpus)
go test -count=1 -covermode=count "-coverprofile=$out" "-coverpkg=./..." "./..."
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

go tool cover "-func=$out" | Tee-Object -FilePath $func | Out-Null
$total = Select-String -Path $func -Pattern '^total:' | Select-Object -Last 1
Write-Host $total.Line
Write-Host "report: $out"
Write-Host "funcs:  $func"
Write-Host "exclusions (manual deduct): crypto/turing_tables.go (pure const tables)"
Write-Host "NOTE: Stage 4 requires line_coverage_pct=100 after exclusions; do not STAGE_APPROVED below that."
