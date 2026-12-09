# Builds a static linux/amd64 binary at bin/ciabot. Pure Go (no cgo), so it cross-compiles from Windows.
#   ./build.ps1          build
#   ./build.ps1 -Test    run go vet and go test first
#   ./build.ps1 -Dist    also write the release assets (same as `make dist`):
#                        dist/ciabot-linux-amd64 and its sha256sum-format checksum
param([switch]$Test, [switch]$Dist)

$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot

if ($Test) {
    go vet ./...
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    go test ./...
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
}

$version = (git describe --tags --always --dirty 2>$null)
if (-not $version) { $version = 'dev' }

$saved = @{ CGO_ENABLED = $env:CGO_ENABLED; GOOS = $env:GOOS; GOARCH = $env:GOARCH }
try {
    $env:CGO_ENABLED = '0'
    $env:GOOS = 'linux'
    $env:GOARCH = 'amd64'
    New-Item -ItemType Directory -Force bin | Out-Null
    go build -trimpath -ldflags "-s -w -X main.version=$version" -o bin/ciabot ./cmd/ciabot
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
} finally {
    foreach ($k in $saved.Keys) {
        if ($null -eq $saved[$k]) { Remove-Item "env:$k" -ErrorAction SilentlyContinue }
        else { Set-Item "env:$k" -Value $saved[$k] }
    }
}

Write-Host "built bin/ciabot ($version, linux/amd64, static)"

if ($Dist) {
    $asset = 'ciabot-linux-amd64'
    New-Item -ItemType Directory -Force dist | Out-Null
    Copy-Item bin/ciabot "dist/$asset" -Force
    $hash = (Get-FileHash -Algorithm SHA256 "dist/$asset").Hash.ToLowerInvariant()
    # sha256sum format: "<hash>  <name>", LF line ending, so `sha256sum -c` accepts it.
    [IO.File]::WriteAllText((Join-Path $PSScriptRoot "dist/$asset.sha256"), "$hash  $asset`n")
    Write-Host "wrote dist/$asset and dist/$asset.sha256"
}
