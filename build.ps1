$distDir = Join-Path $PSScriptRoot "dist"
if (-not (Test-Path $distDir)) {
    New-Item -ItemType Directory -Path $distDir | Out-Null
}

$output = Join-Path $distDir "spacey.exe"
# Strip metadata
go build -trimpath -buildvcs=false -ldflags "-H windowsgui -s -w -buildid=" -o $output .

if ($LASTEXITCODE -eq 0) {
    Write-Host "Built: $output"
} else {
    Write-Error "Build failed"
    exit $LASTEXITCODE
}
