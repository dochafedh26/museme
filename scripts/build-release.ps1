# Build a MuseME release on Windows: Setup.exe (agent+tray
# embedded) and museme-client for Linux/Windows/macOS.
#
#   powershell -ExecutionPolicy Bypass -File scripts\build-release.ps1
#   $env:KEEP_ASSETS=1; scripts\build-release.ps1
#
# Outputs dist\ with SHA256SUMS. Version is read from the single
# source of truth (internal\version\version.go).
$ErrorActionPreference = 'Stop'

$SrcVersion = (Select-String -Path (Join-Path $PSScriptRoot '..\internal\version\version.go') -Pattern 'const Version = "([^"]+)"').Matches[0].Groups[1].Value
$Version = if ($env:VERSION) { $env:VERSION } else { $SrcVersion }
if ($Version -ne $SrcVersion) { throw "VERSION=$Version != internal/version $SrcVersion" }
$Root = Split-Path -Parent $PSScriptRoot
Set-Location $Root

$Go = if ($env:GO) { $env:GO } else { 'go' }
Write-Host "Using $(& $Go version)"

$env:CGO_ENABLED = '0'
$Dist = Join-Path $Root 'dist'
$Assets = Join-Path $Root 'cmd\museme-setup\assets'
New-Item -ItemType Directory -Force -Path $Dist, $Assets | Out-Null

function Build($Goos, $Goarch, $Pkg, $Out, $Extra = '') {
    Write-Host "build $Goos/$Goarch $Pkg -> $Out"
    $env:GOOS = $Goos; $env:GOARCH = $Goarch
    & $Go build -trimpath -ldflags "-s -w $Extra" -o $Out $Pkg
    if ($LASTEXITCODE -ne 0) { throw "go build failed: $Pkg $Goos/$Goarch" }
}

try {
    # 1. Agent + tray (windows/amd64) -> embedded payload.
    Build windows amd64 ./cmd/museme-agent      (Join-Path $Assets 'museme-agent.exe')
    Build windows amd64 ./cmd/museme-tray (Join-Path $Assets 'museme-tray.exe') '-H windowsgui'

    # 2. Setup.exe with payload embedded.
    Build windows amd64 ./cmd/museme-setup (Join-Path $Dist "MuseME-Setup-$Version.exe") '-H windowsgui'

    # 3. Client builds.
    foreach ($t in @('linux/amd64','linux/arm64','windows/amd64','windows/arm64','darwin/amd64','darwin/arm64')) {
        $goos, $goarch = $t -split '/'
        $ext = if ($goos -eq 'windows') { '.exe' } else { '' }
        Build $goos $goarch ./cmd/museme-client (Join-Path $Dist "museme-client-$Version-$goos-$goarch$ext")
    }
}
finally {
    # Payload exes in assets\ are build artifacts, never committed.
    if ($env:KEEP_ASSETS -ne '1') {
        Remove-Item -ErrorAction SilentlyContinue (Join-Path $Assets 'museme-agent.exe')
        Remove-Item -ErrorAction SilentlyContinue (Join-Path $Assets 'museme-tray.exe')
    }
    Remove-Item Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue
}

# 4. Checksums (sha256sum format).
$lines = Get-ChildItem $Dist -File |
    Where-Object { $_.Name -like "MuseME-Setup-$Version.exe" -or $_.Name -like "museme-client-$Version-*" } |
    Sort-Object Name |
    ForEach-Object { "$( (Get-FileHash $_.FullName -Algorithm SHA256).Hash.ToLower() )  $($_.Name)" }
$lines | Set-Content -Encoding ascii (Join-Path $Dist 'SHA256SUMS')

Write-Host "`nRelease $Version in $Dist :"
Get-ChildItem $Dist | Format-Table Name, Length
Get-Content (Join-Path $Dist 'SHA256SUMS')
