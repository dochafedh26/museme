# MuseME client wrapper (PowerShell).
#
# Locates the museme-client binary and passes all arguments through.
# Pairing state (address, TLS fingerprint, key) lives in
# ~/.config/museme/client.json, written by `pair` - nothing is
# hardcoded here.
#
# Search order:
#   1. $env:MUSEME_CLIENT, if set
#   2. .\museme-client.exe next to this script
#   3. ~\.local\bin\museme-client.exe
#   4. museme-client on PATH
#
# Usage: .\museme.ps1 status
#        .\museme.ps1 exec -timeout 600 'dotnet build'

$ErrorActionPreference = 'Stop'

$candidates = @()
if ($env:MUSEME_CLIENT) { $candidates += $env:MUSEME_CLIENT }
$candidates += (Join-Path $PSScriptRoot 'museme-client.exe')
$candidates += (Join-Path $HOME '.local\bin\museme-client.exe')

$client = $null
foreach ($candidate in $candidates) {
    if ($candidate -and (Test-Path -LiteralPath $candidate)) {
        $client = $candidate
        break
    }
}
if (-not $client) {
    $onPath = Get-Command museme-client -ErrorAction SilentlyContinue
    if ($onPath) { $client = $onPath.Source }
}

if (-not $client) {
    Write-Error @"
museme.ps1: museme-client not found.
Download it from the MuseME releases page, build it with
  go build -o museme-client.exe ./cmd/museme-client
and put it next to this script, in ~\.local\bin, or on PATH
(or set `$env:MUSEME_CLIENT to its path).
"@
    exit 127
}

& $client @args
exit $LASTEXITCODE
