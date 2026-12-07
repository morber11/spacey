$distDir = Join-Path $PSScriptRoot "dist"
if (-not (Test-Path $distDir)) {
    New-Item -ItemType Directory -Path $distDir | Out-Null
}

$output = Join-Path $distDir "spacey.exe"
# Strip metadata
$previousCgo = $env:CGO_ENABLED
$env:CGO_ENABLED = "0"
try {
    go build -trimpath -buildvcs=false -ldflags "-H windowsgui -s -w -buildid=" -o $output .
} finally {
    $env:CGO_ENABLED = $previousCgo
}

if ($LASTEXITCODE -eq 0) {
    Write-Host "Built: $output"
} else {
    Write-Error "Build failed"
    exit $LASTEXITCODE
}
