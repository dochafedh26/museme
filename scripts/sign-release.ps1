# Sign MuseME release binaries with signtool, then verify.
# See docs/SIGNING.md. Refuses to run without signing configuration so
# unsigned artifacts are never mistaken for signed ones.
#
# Configuration (environment variables):
#   MUSEME_SIGN_THUMBPRINT  cert thumbprint in local store (OV/EV), or
#   MUSEME_SIGN_DLIB        Azure Trusted Signing dlib path, plus
#   MUSEME_SIGN_METADATA    Trusted Signing metadata JSON path
#   MUSEME_TIMESTAMP_URL    optional RFC 3161 server
# Usage: .\scripts\sign-release.ps1 [-DistDir dist]
param([string]$DistDir = 'dist')

$ErrorActionPreference = 'Stop'
$timestamp = if ($env:MUSEME_TIMESTAMP_URL) { $env:MUSEME_TIMESTAMP_URL }
             else { 'http://timestamp.digicert.com' }

$signArgs = @('sign', '/fd', 'SHA256', '/tr', $timestamp, '/td', 'SHA256')
if ($env:MUSEME_SIGN_THUMBPRINT) {
    $signArgs += @('/sha1', $env:MUSEME_SIGN_THUMBPRINT)
} elseif ($env:MUSEME_SIGN_DLIB -and $env:MUSEME_SIGN_METADATA) {
    $signArgs += @('/dlib', $env:MUSEME_SIGN_DLIB,
                   '/dmdf', $env:MUSEME_SIGN_METADATA)
} else {
    Write-Error 'No signing configuration: set MUSEME_SIGN_THUMBPRINT or MUSEME_SIGN_DLIB+MUSEME_SIGN_METADATA (see docs/SIGNING.md).'
    exit 2
}

$signtool = Get-Command signtool.exe -ErrorAction SilentlyContinue
if (-not $signtool) { Write-Error 'signtool.exe not found (install Windows SDK).'; exit 2 }

$exes = Get-ChildItem -Path $DistDir -Filter *.exe -Recurse
if (-not $exes) { Write-Error "No .exe files under $DistDir"; exit 2 }

foreach ($exe in $exes) {
    Write-Host "Signing $($exe.FullName)"
    & $signtool.Source @signArgs $exe.FullName
    if ($LASTEXITCODE -ne 0) { Write-Error "signtool sign failed for $($exe.Name)"; exit 1 }
    & $signtool.Source verify /pa /v $exe.FullName
    if ($LASTEXITCODE -ne 0) { Write-Error "signtool verify failed for $($exe.Name)"; exit 1 }
}
Write-Host "Signed and verified $($exes.Count) binaries. Regenerate SHA256SUMS now (sums must cover signed bytes)."
