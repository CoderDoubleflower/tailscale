# SPDX-License-Identifier: BSD-3-Clause
#Requires -Version 7.4
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string] $Version,
    [Parameter(Mandatory)][string] $Msi,
    [Parameter(Mandatory)][string] $OutputDirectory
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true
Set-StrictMode -Version Latest
if ($Version -cnotmatch '\A(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\z') {
    throw 'Expected a three-part release version.'
}
$Msi = (Resolve-Path -LiteralPath $Msi).Path
$expectedMsi = '6c4bdf774171abc374874fb3ac8e466751e4dd76533b295a40ef0842f75e8ac6'
if ((Get-FileHash -LiteralPath $Msi -Algorithm SHA256).Hash.ToLowerInvariant() -cne $expectedMsi) {
    throw 'The original MSI does not have the expected SHA-256.'
}
$expected = [ordered]@{
    'tailscale.exe' = '413c9e4622853e64c1cd092d20c0a46c2ece6f3673658a11d32ce6ce63f893b0'
    'tailscaled.exe' = '85a43c420c5c2d74881127ef08facc61e7f96a7ce942fb82f4a3f208376d22db'
}
$repo = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '../..')).Path
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
if (Test-Path -LiteralPath $OutputDirectory) { throw 'Use a new output directory.' }
$assets = (New-Item -ItemType Directory -Path (Join-Path $OutputDirectory 'assets') -Force).FullName
$extracted = (New-Item -ItemType Directory -Path (Join-Path $OutputDirectory 'extracted')).FullName
$payload = (New-Item -ItemType Directory -Path (Join-Path $OutputDirectory "mytailscale-v$Version-windows-amd64")).FullName
$log = Join-Path $OutputDirectory 'extract.log'

# Administrative extraction only: this neither installs nor starts the service.
$process = Start-Process msiexec.exe -ArgumentList ('/a "{0}" /qn /norestart TARGETDIR="{1}" /L*V "{2}"' -f $Msi, $extracted, $log) -PassThru
if (!$process.WaitForExit(180000)) { throw 'Timed out extracting the original MSI.' }
if ($process.ExitCode -ne 0) {
    Get-Content -LiteralPath $log -Tail 80
    throw "MSI administrative extraction failed: $($process.ExitCode)"
}
foreach ($name in $expected.Keys) {
    $matches = @(Get-ChildItem -LiteralPath $extracted -Recurse -File -Filter $name)
    if ($matches.Count -ne 1) { throw "Expected exactly one $name in the MSI." }
    $hash = (Get-FileHash -LiteralPath $matches[0].FullName -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($hash -cne $expected[$name]) { throw "The recovered $name differs from the original delivered file." }
    Copy-Item -LiteralPath $matches[0].FullName -Destination (Join-Path $assets $name)
    Copy-Item -LiteralPath $matches[0].FullName -Destination (Join-Path $payload $name)
}
$versionOutput = (& (Join-Path $assets 'tailscale.exe') version) -join "`n"
$daemonVersion = (& (Join-Path $assets 'tailscaled.exe') --version) -join "`n"
if (!$versionOutput.StartsWith("1.107.42`n") -or !$versionOutput.Contains('long version: 1.107.42-tfb719a2a4') -or $versionOutput -cne $daemonVersion) {
    Write-Host "tailscale.exe version:`n$versionOutput"
    Write-Host "tailscaled.exe version:`n$daemonVersion"
    throw 'Unexpected original executable version.'
}
& (Join-Path $assets 'tailscale.exe') --help 2>&1 | Out-Null
& (Join-Path $assets 'tailscaled.exe') --help 2>&1 | Out-Null

$notices = @(Get-ChildItem -LiteralPath $extracted -Recurse -File -Filter 'THIRD-PARTY-LICENSES.zip')
if ($notices.Count -ne 1) { throw 'Missing original third-party license archive.' }
Copy-Item -LiteralPath $notices[0].FullName -Destination (Join-Path $payload 'THIRD-PARTY-LICENSES.zip')
Copy-Item -LiteralPath $notices[0].FullName -Destination (Join-Path $assets 'THIRD-PARTY-LICENSES-windows-amd64.zip')
Copy-Item -LiteralPath (Join-Path $repo 'README.md'), (Join-Path $repo 'LICENSE') -Destination $payload
$docs = (New-Item -ItemType Directory -Path (Join-Path $payload 'docs')).FullName
foreach ($name in 'upstream-socks5.md', 'linux-install.md', 'commit-messages.md') {
    Copy-Item -LiteralPath (Join-Path $repo "docs/$name") -Destination $docs
}
$info = @"
Community bundle: mytailscale-v$Version
Platform: windows/amd64
Source commit: fb719a2a48c2ad907d32c413a403a13543d0f3ee
Provenance: unchanged executables delivered on 2026-12-01; no Windows rebuild
Original build: https://github.com/CoderDoubleflower/tailscale/actions/runs/46589409847
Original artifact ID: 15458951547
Original MSI SHA-256: $expectedMsi
Go version: go1.27.4
Build: CGO_ENABLED=0; -trimpath; tags=ts_omit_clientupdate
Validation: SHA-256 equality with original files; native Windows version/help
Tailscale version output:
$versionOutput
Payload SHA-256:
$($expected['tailscale.exe'])  tailscale.exe
$($expected['tailscaled.exe'])  tailscaled.exe
"@
$infoPath = Join-Path $assets 'BUILD-INFO-windows-amd64.txt'
[IO.File]::WriteAllText($infoPath, ($info -replace "`r`n", "`n") + "`n", [Text.UTF8Encoding]::new($false))
Copy-Item -LiteralPath $infoPath -Destination (Join-Path $payload 'BUILD-INFO.txt')
$zip = Join-Path $assets "mytailscale-v$Version-windows-amd64.zip"
Compress-Archive -Path (Join-Path $payload '*') -DestinationPath $zip -CompressionLevel Optimal
$sums = Get-ChildItem -LiteralPath $assets -File | Sort-Object Name | ForEach-Object {
    "$((Get-FileHash -LiteralPath $_.FullName -Algorithm SHA256).Hash.ToLowerInvariant())  $($_.Name)"
}
[IO.File]::WriteAllText((Join-Path $assets 'SHA256SUMS-windows-amd64'), ($sums -join "`n") + "`n", [Text.UTF8Encoding]::new($false))
