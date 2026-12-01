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
    throw 'This test installs a machine-wide product and requires a disposable GitHub-hosted Windows desktop.'
}

$session = (Get-Process -Id $PID).SessionId
if ($session -eq 0 -or !(Get-Process explorer -ErrorAction SilentlyContinue | Where-Object SessionId -eq $session)) {
    throw 'An interactive Windows desktop with Explorer is required.'
}
if (Get-Service Tailscale -ErrorAction SilentlyContinue) { throw 'Expected a clean Windows installation.' }
$logs = (New-Item -Type Directory -Path $LogDirectory -Force).FullName
$packagePath = (Resolve-Path -LiteralPath $Package).Path
$msiLog = Join-Path $logs 'interactive.log'
$process = Start-Process msiexec.exe -ArgumentList ('/i "{0}" /norestart /L*V! "{1}"' -f $packagePath, $msiLog) -PassThru
if (!$process.WaitForExit(90000) -or $process.ExitCode -ne 0) { throw "Interactive MSI failed. See $msiLog" }
$program = Join-Path $env:ProgramFiles 'Tailscale'
$tray = Join-Path $program 'tailscale-tray.exe'
$svc = Get-CimInstance Win32_Service -Filter "Name='Tailscale'"
if ($svc.State -ne 'Running' -or $svc.PathName.Trim('"') -ne (Join-Path $program 'tailscaled.exe')) { throw 'Unexpected Tailscale service.' }
$wsh = New-Object -ComObject WScript.Shell
foreach ($name in 'CommonPrograms', 'CommonStartup') {
    $shortcut = Join-Path ([Environment]::GetFolderPath($name)) 'Tailscale.lnk'
    if (!(Test-Path -LiteralPath $shortcut) -or $wsh.CreateShortcut($shortcut).TargetPath -ne $tray) { throw "Wrong shortcut: $shortcut" }
}

# Find the actual notification icon registered with Explorer by this process.
Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
using System.Text;
public static class TrayCheck {
    [StructLayout(LayoutKind.Sequential)] public struct IconId { public uint size; public IntPtr hwnd; public uint id; public Guid guid; }
    [StructLayout(LayoutKind.Sequential)] public struct Rect { public int left,top,right,bottom; }
    [DllImport("user32", CharSet=CharSet.Unicode)] public static extern IntPtr FindWindow(string type,string name);
    [DllImport("user32")] public static extern uint GetWindowThreadProcessId(IntPtr hwnd,out uint pid);
    [DllImport("shell32")] public static extern int Shell_NotifyIconGetRect(ref IconId icon,out Rect rect);
    [DllImport("user32")] public static extern bool PostMessage(IntPtr hwnd,uint msg,IntPtr w,IntPtr l);
    [DllImport("user32")] public static extern IntPtr SendMessage(IntPtr hwnd,uint msg,IntPtr w,IntPtr l);
    [DllImport("user32")] public static extern int GetMenuItemCount(IntPtr menu);
    [DllImport("user32", CharSet=CharSet.Unicode)] public static extern int GetMenuString(IntPtr menu,uint at,StringBuilder text,int size,uint flags);
}
'@

$deadline = [DateTime]::UtcNow.AddSeconds(25)
do {
    $processes = @(Get-Process tailscale-tray -ErrorAction SilentlyContinue | Where-Object SessionId -eq $session)
    $hwnd = [TrayCheck]::FindWindow('SystrayClass', $null)
    [uint32] $trayPid = 0
    [void][TrayCheck]::GetWindowThreadProcessId($hwnd, [ref]$trayPid)
    $icon = New-Object TrayCheck+IconId
    $icon.size = [Runtime.InteropServices.Marshal]::SizeOf($icon)
    $icon.hwnd = $hwnd
    $icon.id = 100
    $rect = New-Object TrayCheck+Rect
    $hr = [TrayCheck]::Shell_NotifyIconGetRect([ref]$icon, [ref]$rect)
    if ($processes.Count -eq 1 -and $trayPid -eq $processes[0].Id -and $hr -ge 0 -and $rect.right -gt $rect.left) { break }
    Start-Sleep -Milliseconds 300
} while ([DateTime]::UtcNow -lt $deadline)
if ([DateTime]::UtcNow -ge $deadline) {
    $manual = Start-Process $tray -RedirectStandardError (Join-Path $logs 'manual-tray.log') -PassThru
    Write-Host "Manual launch exited within 3 seconds: $($manual.WaitForExit(3000))"
    throw "Auto-launch did not register a notification icon. Processes=$($processes.Count) HWND=$hwnd PID=$trayPid HRESULT=$hr"
}
Write-Host "Explorer confirmed the tray icon for PID $trayPid in session $session."

# Open its native right-click menu and read the visible item labels.
[void][TrayCheck]::PostMessage($hwnd, 0x401, 100, 0x205)
$deadline = [DateTime]::UtcNow.AddSeconds(10)
do {
    $popup = [TrayCheck]::FindWindow('#32768', $null)
    [uint32] $popupPid = 0
    [void][TrayCheck]::GetWindowThreadProcessId($popup, [ref]$popupPid)
    if ($popupPid -eq $trayPid) { break }
    Start-Sleep -Milliseconds 100
} while ([DateTime]::UtcNow -lt $deadline)
if ($popupPid -ne $trayPid) { throw 'The notification icon did not open a popup menu.' }
$menu = [TrayCheck]::SendMessage($popup, 0x1E1, 0, 0) # MN_GETHMENU
$labels = @(for ($i = 0; $i -lt [TrayCheck]::GetMenuItemCount($menu); $i++) {
    $label = [Text.StringBuilder]::new(256)
    if ([TrayCheck]::GetMenuString($menu, $i, $label, $label.Capacity, 0x400)) { $label.ToString() }
})
[void][TrayCheck]::PostMessage($hwnd, 0x1F, 0, 0) # WM_CANCELMODE
Write-Host "Menu items: $($labels -join ', ')"
if (('Log in…' -notin $labels -and 'Connect' -notin $labels) -or 'Quit' -notin $labels) { throw 'The login or quit item is missing.' }
$second = Start-Process $tray -PassThru
if (!$second.WaitForExit(5000) -or $second.ExitCode -ne 0) { throw 'The second tray instance did not exit cleanly.' }
