# SPDX-License-Identifier: BSD-3-Clause
#Requires -Version 7.4
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string] $Version,
    [Parameter(Mandatory)][string] $WorkRoot,
    [Parameter(Mandatory)][string] $WixPath,
    [string] $ExpectedCommit,
    [string] $GoArchive,
    [string] $WintunArchive,
    [switch] $SmokeUpgrade
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true
Set-StrictMode -Version Latest

# Windows Installer compares only these three fields (8, 8 and 16 bits).
if ($Version -cnotmatch '\A(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,4})\z') {
    throw 'Package version must have exactly three decimal fields without leading zeroes.'
}
$major, $minor, $patch = $Version.Split('.') | ForEach-Object { [int]$_ }
if ($major -gt 255 -or $minor -gt 255 -or $patch -gt 65535 -or $Version -eq '0.0.0') {
    throw 'Package version must be between 0.0.1 and 255.255.65535 using MSI field limits.'
}
if ($patch -gt 0) { $previousVersion = "$major.$minor.$($patch - 1)" }
elseif ($minor -gt 0) { $previousVersion = "$major.$($minor - 1).65535" }
else { $previousVersion = "$($major - 1).255.65535" }

function Get-VerifiedArchive($Path, $Uri, $Sha256, $Destination) {
    if (!$Path) {
        $Path = $Destination
        Invoke-WebRequest -Uri $Uri -OutFile $Path -MaximumRetryCount 3 -RetryIntervalSec 2 -OperationTimeoutSeconds 180
    }
    if ((Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash -ne $Sha256) {
        throw "SHA-256 mismatch for $Uri"
    }
    return (Resolve-Path -LiteralPath $Path).Path
}

$WixPath = (Resolve-Path -LiteralPath $WixPath).Path
$WorkRoot = [IO.Path]::GetFullPath($WorkRoot)
New-Item -Path $WorkRoot -ItemType Directory -Force | Out-Null
$work = (New-Item -Path (Join-Path $WorkRoot ([guid]::NewGuid().ToString('N'))) -ItemType Directory).FullName
$assets = (New-Item -Path (Join-Path $WorkRoot 'assets') -ItemType Directory).FullName
$payload = (New-Item -Path (Join-Path $work 'payload') -ItemType Directory).FullName
$repo = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '../..')).Path

function Invoke-Wix {
    if ($WixPath.EndsWith('.dll', [StringComparison]::OrdinalIgnoreCase)) {
        & dotnet $WixPath @args
    } else {
        & $WixPath @args
    }
}
if ((Invoke-Wix --version) -cnotmatch '\A4\.0\.6(?:\+\w+)?\z') { throw 'WiX 4.0.6 is required.' }

Push-Location -LiteralPath $repo
try {
    $commit = (git rev-parse --verify HEAD).Trim()
    $dirty = [bool](git status --porcelain)
    if ($ExpectedCommit -and ($ExpectedCommit -cnotmatch '\A[0-9a-f]{40}\z' -or $ExpectedCommit -cne $commit -or $dirty)) {
        throw 'CI requires a clean checkout at the exact event commit.'
    }
    $rev = (Get-Content -LiteralPath 'go.toolchain.rev' -Raw).Trim()
    # Windows archive for the repo-pinned Tailscale Go revision. Update the
    # hash after reviewing a go.toolchain.rev bump. Go modules use go.sum.
    $goDigests = @{
        'ee691292343f9e120054d09de48b27f42af2af6c' = '99054b720cc4e70cd23b68b6da5ad1b63ef35782bda7404c2793cfab018fc5d5'
    }
    if (!$goDigests.ContainsKey($rev)) { throw "No verified Windows Go archive digest for revision $rev" }
    $goUrl = "https://github.com/tailscale/go/releases/download/build-$rev/windows-amd64.tar.gz"
    $GoArchive = Get-VerifiedArchive $GoArchive $goUrl $goDigests[$rev] (Join-Path $work 'go.tar.gz')
    $goRoot = (New-Item -Path (Join-Path $work 'go') -ItemType Directory).FullName
    & "$env:SystemRoot/System32/tar.exe" -xf $GoArchive -C $goRoot --strip-components=1
    $go = Join-Path $goRoot 'bin/go.exe'
    $env:GOROOT = $goRoot
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'
    $env:GOAMD64 = 'v1'
    $env:CGO_ENABLED = '0'
    $env:GOENV = 'off'
    $env:GOWORK = 'off'
    $env:GOTOOLCHAIN = 'local'
    $env:GOFLAGS = '-mod=readonly'
    foreach ($name in 'TS_VERSION_LONG', 'TS_VERSION_GIT_HASH', 'TS_VERSION_TRACK') {
        Remove-Item -LiteralPath "Env:$name" -ErrorAction SilentlyContinue
    }
    $goDirective = (Select-String -LiteralPath 'go.mod' -Pattern '^go ([0-9.]+)$').Matches.Groups[1].Value
    $goVersion = & $go env GOVERSION
    if ($goVersion -cne "go$goDirective") { throw "Unexpected Go toolchain version $goVersion" }

    $versionVariables = (& $go run ./cmd/mkversion) -join "`n"
    $short = [regex]::Match($versionVariables, '(?m)^VERSION_SHORT="([0-9]+\.[0-9]+\.[0-9]+)"$').Groups[1].Value
    $long = [regex]::Match($versionVariables, '(?m)^VERSION_LONG="([0-9A-Za-z.\-]+)"$').Groups[1].Value
    $stampCommit = [regex]::Match($versionVariables, '(?m)^VERSION_GIT_HASH="([0-9a-f]{40})(?:-dirty)?"$').Groups[1].Value
    if (!$short -or !$long -or $stampCommit -cne $commit) { throw 'mkversion did not describe the checked-out source.' }
    $tags = 'ts_omit_clientupdate'
    $ldflags = "-X tailscale.com/version.longStamp=$long -X tailscale.com/version.shortStamp=$short"
    foreach ($name in 'tailscaled', 'tailscale') {
        & $go build -buildvcs=true -tags $tags -trimpath -ldflags $ldflags -o (Join-Path $payload "$name.exe") "./cmd/$name"
    }
    & $go test -count=1 ./client/systray ./release/windows-msi/setrecovery
    & $go build -trimpath -o (Join-Path $payload 'setrecovery.exe') ./release/windows-msi/setrecovery

    $winSpec = Get-Content -LiteralPath 'tsconst/wintun/wintun.go' -Raw
    $winVersion = [regex]::Match($winSpec, 'Version\s*=\s*"([0-9.]+)"').Groups[1].Value
    $winSha = [regex]::Match($winSpec, 'SHA256\s*=\s*"([0-9a-f]{64})"').Groups[1].Value
    if (!$winVersion -or !$winSha -or !$winSpec.Contains('"https://www.wintun.net/builds/wintun-" + Version + ".zip"') -or !$winSpec.Contains('"wintun/bin/" + arch + "/wintun.dll"')) {
        throw 'Review the packaging script after Wintun source constants change.'
    }
    $winUrl = "https://www.wintun.net/builds/wintun-$winVersion.zip"
    $WintunArchive = Get-VerifiedArchive $WintunArchive $winUrl $winSha (Join-Path $work 'wintun.zip')
    $winZip = [IO.Compression.ZipFile]::OpenRead($WintunArchive)
    try {
        [IO.Compression.ZipFileExtensions]::ExtractToFile($winZip.GetEntry('wintun/bin/amd64/wintun.dll'), (Join-Path $payload 'wintun.dll'))
        [IO.Compression.ZipFileExtensions]::ExtractToFile($winZip.GetEntry('wintun/LICENSE.txt'), (Join-Path $payload 'WINTUN-LICENSE.txt'))
    } finally { $winZip.Dispose() }

    # Read modules from the actual tagged dependency graph, including transitive ones.
    $modules = & $go list -tags $tags -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}|{{.Version}}|{{.Dir}}{{end}}{{end}}' ./cmd/tailscaled ./cmd/tailscale ./release/windows-msi/setrecovery |
        Where-Object { $_ } | Sort-Object -Unique
    $licenseZip = [IO.Compression.ZipFile]::Open((Join-Path $payload 'THIRD-PARTY-LICENSES.zip'), 'Create')
    try {
        foreach ($module in $modules) {
            $modulePath, $moduleVersion, $moduleDir = $module.Split('|', 3)
            $files = @(Get-ChildItem -LiteralPath $moduleDir -File | Where-Object { $_.Name -match '^(LICEN[CS]E|COPYING|NOTICE|PATENTS)' })
            if ($files.Count -eq 0) { throw "No license files found at the root of $modulePath $moduleVersion" }
            foreach ($file in $files) {
                [void][IO.Compression.ZipFileExtensions]::CreateEntryFromFile($licenseZip, $file.FullName, "modules/$modulePath@$moduleVersion/$($file.Name)")
            }
        }
        foreach ($name in 'LICENSE', 'PATENTS') {
            [void][IO.Compression.ZipFileExtensions]::CreateEntryFromFile($licenseZip, (Join-Path $goRoot $name), "Go/$name")
        }
        foreach ($name in 'windows.md', 'tailscale.md') {
            [void][IO.Compression.ZipFileExtensions]::CreateEntryFromFile($licenseZip, (Join-Path 'licenses' $name | Resolve-Path).Path, "upstream-index/$name")
        }
    } finally { $licenseZip.Dispose() }

    Copy-Item -LiteralPath 'LICENSE' -Destination (Join-Path $payload 'LICENSE.txt')
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'INSTALL.md') -Destination $payload
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'Tray.ico') -Destination $payload
    $vendorSpec = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'setrecovery/vendor_windows.go') -Raw
    $traySha = [regex]::Match($vendorSpec, 'vendorTraySHA\s*=\s*"([0-9a-f]{64})"').Groups[1].Value
    if (!$traySha) { throw 'No pinned official tray hash found.' }
    $wintunDllSha = (Get-FileHash -LiteralPath (Join-Path $payload 'wintun.dll')).Hash.ToLowerInvariant()
    $buildInfo = @"
Component version: $Version
Tailscale version: $short
Tailscale long version: $long
Source commit: $commit
Source dirty: $dirty
Go version: $goVersion
Go toolchain revision: $rev
Go toolchain archive SHA-256: $($goDigests[$rev])
Build tags: $tags
Wintun version: $winVersion
Wintun archive SHA-256: $winSha
Official Windows tray: 1.104.7 (obtained at installation)
Official tray SHA-256: $traySha
WiX version: 4.0.6
"@
    [IO.File]::WriteAllText((Join-Path $payload 'BUILD-INFO.txt'), ($buildInfo -replace "`r`n", "`n") + "`n")
    Copy-Item -LiteralPath (Join-Path $payload 'INSTALL.md'), (Join-Path $payload 'BUILD-INFO.txt') -Destination $assets

    $msiName = "tailscale-socks5-$Version-windows-amd64.msi"
    $msi = Join-Path $assets $msiName
    $product = Join-Path $PSScriptRoot 'Product.wxs'
    # Keep the pinned extension in this build's work directory.
    Push-Location -LiteralPath $work
    try {
        $util = 'WixToolset.Util.wixext/4.0.6'
        Invoke-Wix extension add $util
        Invoke-Wix build -ext $util -arch x64 -d "PackageVersion=$Version" -d "PayloadDir=$payload" -intermediatefolder (Join-Path $work 'obj') -out $msi $product
        Move-Item -LiteralPath ([IO.Path]::ChangeExtension($msi, '.wixpdb')) -Destination $work
        $previous = $null
        if ($SmokeUpgrade) {
            $previous = Join-Path $work 'upgrade-from.msi'
            Invoke-Wix build -ext $util -arch x64 -d TestTrayRollback=1 -d "PackageVersion=$previousVersion" -d "PayloadDir=$payload" -intermediatefolder (Join-Path $work 'obj-previous') -out $previous $product
        }
    } finally { Pop-Location }
    $sums = $msiName, 'INSTALL.md', 'BUILD-INFO.txt' | ForEach-Object {
        $hash = (Get-FileHash -LiteralPath (Join-Path $assets $_)).Hash.ToLowerInvariant()
        "$hash  $_"
    }
    [IO.File]::WriteAllText((Join-Path $assets 'SHA256SUMS'), ($sums -join "`n") + "`n")
    [ordered]@{
        version = $Version; commit = $commit; longVersion = $long; shortVersion = $short
        wintunDllSha = $wintunDllSha; msi = $msi; previousMsi = $previous
        sha256 = @{ 'tailscale.exe' = (Get-FileHash -LiteralPath (Join-Path $payload 'tailscale.exe')).Hash
                    'tailscale-ipn.exe' = $traySha
                    'tailscaled.exe' = (Get-FileHash -LiteralPath (Join-Path $payload 'tailscaled.exe')).Hash }
    } | ConvertTo-Json -Depth 3 | Set-Content -LiteralPath (Join-Path $WorkRoot 'test-input.json') -Encoding utf8
    Write-Host "Built $msi from $commit (dirty=$dirty)"
} finally {
    Pop-Location
}
