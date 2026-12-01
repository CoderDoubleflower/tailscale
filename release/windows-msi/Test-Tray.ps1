# SPDX-License-Identifier: BSD-3-Clause
#Requires -Version 7.4
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string] $Package,
    [Parameter(Mandatory)][string] $LogDirectory
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
if ($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or $env:RUNNER_OS -ne 'Windows') {
    throw 'This test requires a disposable GitHub-hosted Windows desktop.'
}
$session = (Get-Process -Id $PID).SessionId
if ($session -eq 0 -or !(Get-Process explorer | Where-Object SessionId -eq $session)) { throw 'Explorer is required.' }
if (Get-Service Tailscale -ErrorAction SilentlyContinue) { throw 'Expected a clean Windows installation.' }

$logs = (New-Item -ItemType Directory -Path $LogDirectory -Force).FullName
$packagePath = (Resolve-Path -LiteralPath $Package).Path
function RunMsi($operation, $name, $flags) {
    $log = Join-Path $logs "$name.log"
    $argsMsi = '{0} "{1}" {2} /norestart /L*V! "{3}"' -f $operation, $packagePath, $flags, $log
    $p = Start-Process msiexec.exe -ArgumentList $argsMsi -PassThru
    if (!$p.WaitForExit(180000) -or $p.ExitCode -notin 0,3010) { throw "$name failed. See $log" }
}
RunMsi '/i' 'interactive' ''
$program = Join-Path $env:ProgramFiles 'Tailscale'
$gui = Join-Path $program 'tailscale-ipn.exe'
$cli = Join-Path $program 'tailscale.exe'
$service = Get-CimInstance Win32_Service -Filter "Name='Tailscale'"
if ($service.State -ne 'Running' -or $service.PathName.Trim('"') -ne (Join-Path $program 'tailscaled.exe')) { throw 'Unexpected service.' }
$sign = Get-AuthenticodeSignature $gui
if ($sign.Status -ne 'Valid' -or $sign.SignerCertificate.Subject -notmatch 'CN=Tailscale Inc\.' -or
    (Get-FileHash $gui).Hash -ne 'a9d86321053f50175127ae7af3fb55e87f39d8ef69340f3f59d847b533e68b78') { throw 'Unexpected official GUI.' }
$wsh = New-Object -ComObject WScript.Shell
foreach ($name in 'CommonPrograms', 'CommonStartup') {
    $shortcut = Join-Path ([Environment]::GetFolderPath($name)) 'Tailscale.lnk'
    if (!(Test-Path $shortcut) -or $wsh.CreateShortcut($shortcut).TargetPath -ne $gui) { throw "Wrong shortcut: $shortcut" }
}
if ((Test-Path (Join-Path $program 'tailscale-tray.exe')) -or (Get-Process tailscale-tray -ErrorAction SilentlyContinue)) {
    throw 'The community tray is still installed or running.'
}
function Test-GuiConnection {
    $guiProcesses = @(Get-Process tailscale-ipn -ErrorAction SilentlyContinue | Where-Object SessionId -eq $session)
    $stacks = @(& $cli debug daemon-goroutines)
    return $guiProcesses.Count -ge 1 -and $guiProcesses[0].Path -eq $gui -and
        @($stacks | Where-Object { $_.Contains('.serveWatchIPNBus(') }).Count -gt 0
}
$deadline = [datetime]::UtcNow.AddSeconds(30)
while (!(Test-GuiConnection)) {
    if ([datetime]::UtcNow -ge $deadline) { throw 'The official GUI did not start and subscribe to the fork backend.' }
    Start-Sleep -Milliseconds 500
}
Write-Host "The signed official GUI started in session $session and subscribed to the community service."

# Observe an actual SOCKS5 handshake from the installed service, without a test account.
$config = Join-Path $env:ProgramData 'Tailscale/tailscaled-env.txt'
$original = [IO.File]::ReadAllBytes($config)
$proxy = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
$proxy.Start()
try {
    [IO.File]::WriteAllText($config, "TS_UPSTREAM_SOCKS5=127.0.0.1:$($proxy.LocalEndpoint.Port)")
    $accepted = $proxy.AcceptTcpClientAsync()
    Restart-Service -Name Tailscale
    # The test proxy never forwards traffic. A signed-out daemon still attempts
    # the control connection when asked to connect.
    $request = Start-Process -FilePath $cli -ArgumentList @('up', '--timeout=12s') -PassThru -WindowStyle Hidden
    $client = $accepted.WaitAsync([timespan]::FromSeconds(45)).GetAwaiter().GetResult()
    try {
        $stream = $client.GetStream()
        $stream.ReadTimeout = 5000
        $version = $stream.ReadByte()
        $numMethods = $stream.ReadByte()
        if ($version -ne 5 -or $numMethods -lt 1 -or $stream.ReadByte() -ne 0) { throw 'Unexpected proxy greeting.' }
        Write-Host 'The installed daemon read tailscaled-env.txt and reached the configured SOCKS5 listener.'
    } finally { $client.Dispose() }
} finally {
    $proxy.Stop()
    if ((Get-Variable request -ErrorAction SilentlyContinue) -and !$request.HasExited) { $request.Kill(); $request.WaitForExit() }
    [IO.File]::WriteAllBytes($config, $original)
}
RunMsi '/x' 'uninstall-running-gui' '/qn'
if ((Test-Path $program) -or (Get-Process tailscale-ipn -ErrorAction SilentlyContinue) -or
    (Get-Service Tailscale -ErrorAction SilentlyContinue) -or !(Test-Path $config)) { throw 'Incomplete uninstall or missing user configuration.' }
