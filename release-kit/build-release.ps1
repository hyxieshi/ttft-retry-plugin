# Build the Windows plugin package exactly as the CLIProxyAPI store installer
# expects: zip root contains ttft-retry.dll, plus checksums.txt (sha256sum).
# Linux/macOS zips are produced by .github/workflows/release.yml in CI.
#
# Usage:  powershell -File release-kit\build-release.ps1 [-Version 0.2.3] [-OutDir dist]
param(
    [string]$Version = "",
    [string]$OutDir  = ""
)
$ErrorActionPreference = "Stop"

$kit = Split-Path -Parent $MyInvocation.MyCommand.Path
$src = Split-Path -Parent $kit
if (-not (Test-Path (Join-Path $src "main.go"))) { throw "main.go not found above $kit" }

if (-not $Version) {
    $line = Select-String -Path (Join-Path $src "main.go") -Pattern 'pluginVersion\s*=\s*"([^"]+)"' | Select-Object -First 1
    $Version = $line.Matches[0].Groups[1].Value
}
if (-not $OutDir) { $OutDir = Join-Path $kit "dist" }

$stage = Join-Path $OutDir "stage"
New-Item -ItemType Directory -Force -Path $stage | Out-Null
New-Item -ItemType Directory -Force -Path (Join-Path $src ".gocache") | Out-Null

Push-Location $src
try {
    $env:GOCACHE = Join-Path $src ".gocache"
    $env:CGO_ENABLED = "1"
    if (-not $env:CC) { $env:CC = "C:\msys64\ucrt64\bin\gcc.exe" }
    # The installer looks for <pluginID>.<ext> at the zip root: ttft-retry.dll
    go build -buildmode=c-shared -trimpath -ldflags "-s -w" -o (Join-Path $stage "ttft-retry.dll") .
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }
} finally { Pop-Location }

$zipName = "ttft-retry_${Version}_windows_amd64.zip"
$zipPath = Join-Path $OutDir $zipName
if (Test-Path $zipPath) { Remove-Item $zipPath -Force }
Compress-Archive -Path (Join-Path $stage "ttft-retry.dll") -DestinationPath $zipPath

$hash = (Get-FileHash -Algorithm SHA256 $zipPath).Hash.ToLower()
$entry = "{0}  {1}" -f $hash, $zipName
if (Test-Path (Join-Path $OutDir "checksums.txt")) {
    $lines = @(Get-Content (Join-Path $OutDir "checksums.txt")) | Where-Object { $_ -notmatch [regex]::Escape($zipName) }
    $entry = (($lines + $entry) -join "`n")
}
[IO.File]::WriteAllText((Join-Path $OutDir "checksums.txt"), $entry + "`n")

Write-Host "built: $zipName"
Write-Host "checksums: $(Join-Path $OutDir 'checksums.txt')"
Write-Host "verify zip root layout:"
Add-Type -AssemblyName System.IO.Compression.FileSystem
$z = [IO.Compression.ZipFile]::OpenRead($zipPath)
$z.Entries | ForEach-Object { Write-Host ("  " + $_.FullName) }
$z.Dispose()
