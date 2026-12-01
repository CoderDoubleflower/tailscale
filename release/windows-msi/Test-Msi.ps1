# SPDX-License-Identifier: BSD-3-Clause
#Requires -Version 7.4
[CmdletBinding()]
param([Parameter(Mandatory)][string] $WorkRoot)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
if ($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or $env:RUNNER_OS -ne 'Windows') {
    throw 'This test installs services and must run on a disposable GitHub-hosted Windows runner.'
}

$build = Get-Content -LiteralPath (Join-Path $WorkRoot 'test-input.json') -Raw | ConvertFrom-Json
$logs = (New-Item -Path (Join-Path $WorkRoot 'logs') -ItemType Directory -Force).FullName
$program = Join-Path $env:ProgramFiles 'Tailscale'
$state = Join-Path $env:ProgramData 'Tailscale'
$serviceKey = 'HKLM:\SYSTEM\CurrentControlSet\Services\Tailscale'
$cli = Join-Path $program 'tailscale.exe'
$msiexec = Join-Path $env:SystemRoot 'System32/msiexec.exe'
$sc = Join-Path $env:SystemRoot 'System32/sc.exe'
$uninstall = 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall'
$productName = 'Tailscale SOCKS5 (Community)'
$files = 'tailscale.exe', 'tailscaled.exe', 'tailscale-ipn.exe', 'Assets/Tray.ico', 'wintun.dll', 'INSTALL.md', 'BUILD-INFO.txt', 'LICENSE.txt', 'WINTUN-LICENSE.txt', 'THIRD-PARTY-LICENSES.zip'
$shortcuts = 'CommonPrograms', 'CommonStartup' | ForEach-Object { Join-Path ([Environment]::GetFolderPath($_)) 'Tailscale.lnk' }
$markerValue = '9965C82D-FAEC-4BAE-82E8-F08759F202D3'
$adminSid = [Security.Principal.SecurityIdentifier]::new('S-1-5-32-544')
$envFile = Join-Path $state 'tailscaled-env.txt'

function Invoke-Process($File, [string[]] $Arguments, [int] $TimeoutSeconds, [string[]] $ClearEnvironment = @()) {
    $info = [Diagnostics.ProcessStartInfo]::new($File)
    $info.UseShellExecute = $false
    $info.RedirectStandardOutput = $true
    $info.RedirectStandardError = $true
    foreach ($argument in $Arguments) { $info.ArgumentList.Add($argument) }
    foreach ($name in $ClearEnvironment) { [void]$info.Environment.Remove($name) }
    $process = [Diagnostics.Process]::Start($info)
    try {
        $stdout = $process.StandardOutput.ReadToEndAsync()
        $stderr = $process.StandardError.ReadToEndAsync()
        if (!$process.WaitForExit($TimeoutSeconds * 1000)) {
            $process.Kill($true)
            [void]$process.WaitForExit(5000)
            throw "$File exceeded ${TimeoutSeconds}s"
        }
        $out = $stdout.WaitAsync([TimeSpan]::FromSeconds(5)).GetAwaiter().GetResult()
        $errText = $stderr.WaitAsync([TimeSpan]::FromSeconds(5)).GetAwaiter().GetResult()
        return @{ Code = $process.ExitCode; Out = $out; Err = $errText }
    } finally { $process.Dispose() }
}

function Invoke-Msi($Operation, $Package, $Name, [int] $Expected = 0, [string[]] $Properties = @()) {
    $log = Join-Path $logs "$Name.log"
    $arguments = @($Operation, $Package)
    $expectedCodes = @($Expected)
    if ($Operation -eq 'repair') {
        # /f ignores command-line properties, including the one set by /norestart.
        # Force the same repair via /i so a file in use can defer replacement until reboot (3010).
        $arguments = @('/i', $Package, 'REINSTALL=ALL', 'REINSTALLMODE=a')
        $expectedCodes = @(0, 3010)
    }
    $result = Invoke-Process $msiexec ($arguments + $Properties + @('/qn', '/norestart', '/L*V', $log)) 160
    Write-Host "MSI $Name exited $($result.Code) (expected $($expectedCodes -join ' or '))"
    if ($result.Code -notin $expectedCodes) { throw "Unexpected exit code for MSI $Name. See $log" }
    return $log
}

function Get-TailscaleService {
    Get-Service -Name 'Tailscale' -ErrorAction SilentlyContinue
}

function Get-CommunityProducts {
    Get-ChildItem -LiteralPath $uninstall | ForEach-Object {
        $entry = Get-ItemProperty -LiteralPath $_.PSPath
        if ($entry.PSObject.Properties['DisplayName'] -and $entry.DisplayName -eq $productName) { $entry }
    }
}

function Wait-ServiceGone {
    $deadline = [DateTime]::UtcNow.AddSeconds(20)
    do {
        if (!(Get-TailscaleService) -and !(Test-Path -LiteralPath $serviceKey)) { return }
        Start-Sleep -Milliseconds 500
    } while ([DateTime]::UtcNow -lt $deadline)
    throw 'Tailscale service still exists after removal.'
}

function Assert-Installed([string] $PackageVersion) {
    $products = @(Get-CommunityProducts)
    if ($products.Count -ne 1 -or $products[0].DisplayVersion -ne $PackageVersion) {
        throw "Expected exactly one registered community product at version $PackageVersion."
    }
    foreach ($file in $files) {
        if (!(Test-Path -LiteralPath (Join-Path $program $file) -PathType Leaf)) { throw "Missing installed file $file" }
    }
    foreach ($name in 'tailscale.exe', 'tailscaled.exe', 'tailscale-ipn.exe') {
        if ((Get-FileHash -LiteralPath (Join-Path $program $name)).Hash -ne $build.sha256.$name) { throw "Hash mismatch for $name" }
    }
    if ((Get-FileHash -LiteralPath (Join-Path $program 'wintun.dll')).Hash -ne $build.wintunDllSha) { throw 'Installed Wintun hash mismatch' }
    if ((Get-AuthenticodeSignature (Join-Path $program 'tailscale-ipn.exe')).Status -ne 'Valid' -or (Test-Path (Join-Path $program 'tailscale-tray.exe'))) { throw 'Unexpected GUI installation' }
    $shell = New-Object -ComObject WScript.Shell
    foreach ($link in $shortcuts) {
        if (!(Test-Path -LiteralPath $link) -or $shell.CreateShortcut($link).TargetPath -ne (Join-Path $program 'tailscale-ipn.exe')) { throw "Incorrect tray shortcut $link" }
    }
    $config = Get-ItemProperty -LiteralPath $serviceKey
    $expectedImage = Join-Path $program 'tailscaled.exe'
    if ($config.TailscaleCommunityMSI -ne $markerValue -or $config.Type -ne 16 -or $config.Start -ne 2 -or $config.ObjectName -ne 'LocalSystem' -or $config.ImagePath.Trim('"') -ne $expectedImage -or
        @(Compare-Object @('Dnscache', 'iphlpsvc', 'netprofm', 'WinHttpAutoProxySvc') $config.DependOnService).Count -ne 0) {
        throw 'Unexpected Tailscale service configuration.'
    }
    $recovery = Invoke-Process $sc @('qfailure', 'Tailscale') 10
    $recovery.Out | Set-Content -LiteralPath (Join-Path $logs "recovery-$PackageVersion.txt")
    if ($recovery.Code -ne 0 -or $recovery.Out -notmatch 'RESET_PERIOD\s*\(in seconds\)\s*:\s*60\b') { throw 'Unexpected service recovery reset period.' }
    $delays = [regex]::Matches($recovery.Out, 'RESTART\s+-- Delay = (\d+) milliseconds') | ForEach-Object { $_.Groups[1].Value }
    if (($delays -join ',') -ne '1000,2000,4000,9000,16000,25000,36000,49000,64000') { throw 'Unexpected service recovery actions.' }

    $deadline = [DateTime]::UtcNow.AddSeconds(60)
    do {
        $service = Get-TailscaleService
        if ($service -and $service.Status -eq 'Running') {
            $check = Invoke-Process $cli @('status', '--json', '--peers=false') 10
            if ($check.Code -eq 0) {
                $status = $check.Out | ConvertFrom-Json
                if ($status.BackendState -in @('NeedsLogin', 'Stopped') -and !$status.TailscaleIPs) { break }
            }
        }
        Start-Sleep -Seconds 2
    } while ([DateTime]::UtcNow -lt $deadline)
    if ([DateTime]::UtcNow -ge $deadline) { throw 'LocalAPI never returned an unconnected daemon in the Running service.' }
    $check = Invoke-Process $cli @('version', '--json', '--daemon') 10
    if ($check.Code -ne 0) { throw "CLI version failed: $($check.Err)" }
    $versions = $check.Out | ConvertFrom-Json
    if ($versions.short -ne $build.shortVersion -or $versions.long -ne $build.longVersion -or
        $versions.daemonLong -ne $build.longVersion -or $versions.gitCommit -ne $build.commit) {
        throw "Wrong source or version: $($check.Out)"
    }
    $check.Out | Set-Content -LiteralPath (Join-Path $logs "version-$PackageVersion.json")
    return $products[0].PSChildName
}

function Set-FixtureAcl($Path, $Sddl) {
    $acl = Get-Acl -LiteralPath $Path
    $acl.SetSecurityDescriptorSddlForm($Sddl)
    Set-Acl -LiteralPath $Path -AclObject $acl
}

function Assert-RejectedState($Name) {
    $log = Invoke-Msi '/i' $build.msi $Name 1603
    if (!(Select-String -LiteralPath $log -Pattern 'CustomAction PrepareTailscaleState returned actual error code [1-9]|Action ended .*: PrepareTailscaleState\. Return value 3')) {
        throw 'Expected the pre-start state check to reject the fixture.'
    }
    Wait-ServiceGone
    if ((Test-Path -LiteralPath $program) -or @(Get-CommunityProducts).Count -ne 0) { throw 'Failed installation left product files or registration.' }
}

function Remove-FixtureService {
    $result = Invoke-Process $sc @('delete', 'Tailscale') 10
    if ($result.Code -ne 0) { throw "Failed to delete the test service: $($result.Out) $($result.Err)" }
    Wait-ServiceGone
}

if ((Get-TailscaleService) -or (Test-Path -LiteralPath $serviceKey) -or (Test-Path -LiteralPath $state) -or
    (Test-Path -LiteralPath $program) -or @(Get-CommunityProducts).Count -ne 0) {
    throw 'Runner has existing Tailscale service, state, or package files. No installation attempted.'
}

# Test a foreign service without starting it or touching an existing service.
$dummy = Join-Path $env:SystemRoot 'System32/cmd.exe'
$service = New-Service -Name 'Tailscale' -BinaryPathName $dummy -StartupType Manual -DisplayName 'MSI test conflict fixture'
$service.Dispose()
try {
    $failureLog = Invoke-Msi '/i' $build.msi 'conflict' 1603
    if (!(Select-String -LiteralPath $failureLog -SimpleMatch 'An existing Tailscale service is not owned by this package.') -or
        (Get-ItemProperty -LiteralPath $serviceKey).ImagePath -ne $dummy -or (Test-Path -LiteralPath $program)) {
        throw 'Conflicting service did not trigger the expected launch condition or was altered.'
    }
} finally {
    Remove-FixtureService
}

# Reject a pre-created directory, a linked state path, and writable config.
$fixtureValue = 'untrusted fixture'
New-Item -Path $state -ItemType Directory | Out-Null
Set-FixtureAcl $state 'O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FW;;;BU)'
Set-Content -LiteralPath $envFile -Value $fixtureValue
Assert-RejectedState 'unsafe-state-directory'
if ((Get-Content -LiteralPath $envFile) -ne $fixtureValue) { throw 'Rejected directory contents changed.' }
Remove-Item -LiteralPath $state -Recurse
$junctionTarget = (New-Item -Path (Join-Path $WorkRoot 'junction-target') -ItemType Directory).FullName
New-Item -Path $state -ItemType Junction -Target $junctionTarget | Out-Null
try {
    Assert-RejectedState 'state-junction'
    if (@(Get-ChildItem -LiteralPath $junctionTarget -Force).Count -ne 0) { throw 'Rejected junction target was modified.' }
} finally { [IO.Directory]::Delete($state) }
New-Item -Path $state -ItemType Directory | Out-Null
Set-FixtureAcl $state 'O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)'
Set-Content -LiteralPath $envFile -Value $fixtureValue
Set-FixtureAcl $envFile 'O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FW;;;BU)'
Assert-RejectedState 'unsafe-env-file'
if ((Get-Content -LiteralPath $envFile) -ne $fixtureValue) { throw 'Rejected config contents changed.' }
Remove-Item -LiteralPath $state -Recurse

if (!$build.previousMsi) { throw 'The runner test requires a synthetic older package built with -SmokeUpgrade.' }
# The synthetic package alone has a deliberate error after GUI deployment.
$rollbackLog = Invoke-Msi '/i' $build.previousMsi 'rollback-new-tray' 1603 @('TEST_TRAY_ROLLBACK=1')
if (!(Select-String -LiteralPath $rollbackLog -Pattern 'Action ended .*InstallOfficialTray\. Return value 1') -or
    !(Select-String -LiteralPath $rollbackLog -Pattern 'TestTrayRollback.*(returned actual error|Return value 3)') -or
    (Test-Path $program)) { throw 'The failed installation did not roll back the signed GUI and program directory.' }

Invoke-Msi '/i' $build.previousMsi 'install-previous' | Out-Null
$priorProducts = @(Get-CommunityProducts)
if ($priorProducts.Count -ne 1) { throw 'Synthetic older package was not registered.' }
$oldProduct = Assert-Installed $priorProducts[0].DisplayVersion

$stateAcl = Get-Acl -LiteralPath $state
if (!$stateAcl.AreAccessRulesProtected -or $stateAcl.GetOwner([Security.Principal.SecurityIdentifier]).Value -ne 'S-1-5-18') {
    throw 'Fresh state directory does not have the protected SYSTEM-owned ACL.'
}

# Recreate the same service name and executable path without MSI ownership.
$stop = Invoke-Process $sc @('stop', 'Tailscale') 10
if ($stop.Code -ne 0) { throw "Failed to stop the installed test service: $($stop.Out)" }
$service = Get-TailscaleService
try { $service.WaitForStatus([ServiceProcess.ServiceControllerStatus]::Stopped, [TimeSpan]::FromSeconds(25)) }
finally { $service.Dispose() }
Remove-FixtureService
$image = '"' + (Join-Path $program 'tailscaled.exe') + '"'
$service = New-Service -Name 'Tailscale' -BinaryPathName $image -StartupType Manual -DisplayName 'MSI same-path conflict fixture'
$service.Dispose()
try {
    $failureLog = Invoke-Msi '/i' $build.msi 'same-path-conflict' 1603
    $config = Get-ItemProperty -LiteralPath $serviceKey
    if (!(Select-String -LiteralPath $failureLog -SimpleMatch 'An existing Tailscale service is not owned by this package.') -or
        $config.ImagePath -ne $image -or $config.PSObject.Properties['TailscaleCommunityMSI'] -or $config.Start -ne 3) {
        throw 'Upgrade altered or accepted the independently recreated service.'
    }
} finally { Remove-FixtureService }
Invoke-Msi 'repair' $build.previousMsi 'repair-missing-service' | Out-Null
if ((Assert-Installed $priorProducts[0].DisplayVersion) -ne $oldProduct) { throw 'Repair replaced the product registration.' }

$marker = Join-Path $state 'msi-smoke-state.txt'
$sentinel = [guid]::NewGuid().ToString('N')
Set-Content -LiteralPath $marker -Value $sentinel
if (!(Test-Path -LiteralPath $envFile -PathType Leaf) -or (Get-Item -LiteralPath $envFile).Length -ne 0) {
    throw 'Expected the installer to seed an empty daemon environment file.'
}
$envAcl = Get-Acl -LiteralPath $envFile
if (!$envAcl.AreAccessRulesProtected -or $envAcl.GetOwner([Security.Principal.SecurityIdentifier]).Value -ne 'S-1-5-18') {
    throw 'Fresh daemon environment file does not have the protected SYSTEM-owned ACL.'
}
Set-Content -LiteralPath $envFile -Value 'TS_UPSTREAM_SOCKS5=redact-msi-marker.invalid:1080'
$acl = Get-Acl -LiteralPath $envFile
$acl.SetOwner($adminSid)
Set-Acl -LiteralPath $envFile -AclObject $acl
# The real binary reads the default disk config before handling -version.
# No SCM start or failure-recovery retries are needed for this assertion.
try {
    $failure = Invoke-Process (Join-Path $program 'tailscaled.exe') @('-version') 10 @('TS_DEBUG_ENV_FILE', 'TS_UPSTREAM_SOCKS5', 'TS_BE_CLI')
    $output = $failure.Out + $failure.Err
    if ($failure.Code -ne 1 -or $output -notmatch 'TS_UPSTREAM_SOCKS5 must be a numeric unicast' -or $output -match 'redact-msi-marker') {
        throw 'Installed daemon did not reject the invalid disk SOCKS5 setting with a redacted diagnostic.'
    }
} finally {
    Set-Content -LiteralPath $envFile -Value 'TS_UPSTREAM_SOCKS5=127.0.0.1:1'
}
Invoke-Msi '/i' $build.msi 'upgrade' | Out-Null
$newProduct = Assert-Installed $build.version
if ($oldProduct -eq $newProduct -or (Test-Path -LiteralPath (Join-Path $uninstall $oldProduct))) { throw 'Old MSI product registration survived the upgrade.' }
if ((Get-Content -LiteralPath $marker) -ne $sentinel) { throw 'Upgrade did not preserve the state directory.' }

Remove-Item -LiteralPath (Join-Path $program 'INSTALL.md')
[IO.File]::WriteAllText((Join-Path $program 'tailscale-ipn.exe'), 'damaged test copy')
Invoke-Msi 'repair' $build.msi 'repair' | Out-Null
[void](Assert-Installed $build.version)
Invoke-Msi '/x' $newProduct 'uninstall' | Out-Null
Wait-ServiceGone
if ((Test-Path -LiteralPath $program) -or @(Get-CommunityProducts).Count -ne 0) { throw 'Program directory or product registration survived uninstall.' }
foreach ($link in $shortcuts) { if (Test-Path -LiteralPath $link) { throw "Tray shortcut survived uninstall: $link" } }
if ((Get-Content -LiteralPath $marker) -ne $sentinel -or (Get-Content -LiteralPath $envFile) -ne 'TS_UPSTREAM_SOCKS5=127.0.0.1:1') {
    throw 'Uninstall did not preserve test state and configuration.'
}
Write-Host 'MSI ACL, ownership, disk SOCKS5 configuration, LocalAPI, upgrade, repair and uninstall checks passed.'
