# Tailscale SOCKS5 (Community) for Windows

This independent Windows x64 MSI installs the fork's `tailscaled.exe`, CLI and
Wintun in `%ProgramFiles%\Tailscale`. The Windows interface is the original
Tailscale-signed `tailscale-ipn.exe` version 1.104.7. The community MSI is
unsigned. Verify its SHA-256 against `SHA256SUMS`.

## Install and log in

Double-click the MSI. First installation downloads the pinned x64 MSI from
`https://pkgs.tailscale.com/stable/tailscale-setup-1.104.7-amd64.msi`.
For installation from local media, place that exact official MSI in the same
local folder as this community MSI. Leave its original filename intact.
Setup checks the SHA-256 and Tailscale publisher signature of the MSI and
the extracted GUI. It installs only the GUI from the official package.
The start menu and Windows sign-in shortcuts both launch **Tailscale**.

Open **Tailscale** in the notification area (including hidden icons) or the
Start menu. Follow the official sign-in flow. Use this community MSI for
repairs and upgrades. A repair reuses a verified installed GUI. If the GUI
is missing or damaged, supply the official MSI beside the community package
or allow the download again. Existing community versions upgrade in place.
A registered official installation shares the service name and must be removed
through Windows Installed apps before installing this package.

The SOCKS5 settings belong to the fork's daemon and are read from
`%ProgramData%\Tailscale\tailscaled-env.txt`. The program directory changed
from `Tailscale SOCKS5 Community` to `Tailscale` in 0.1.2.
The open-source tray from 0.1.2 is removed by the upgrade.

You can also use the installed CLI in an elevated PowerShell:

```powershell
$ts = Join-Path $env:ProgramFiles 'Tailscale\tailscale.exe'
& $ts version --daemon
& $ts up
```

Follow the login URL from `tailscale up`. For removal or repair, select
**Tailscale SOCKS5 (Community)** in Windows Installed apps, or use `msiexec`
with the original MSI. Newer community packages replace older ones. Removal
keeps `%ProgramData%\Tailscale` (including configuration, state and
credentials) and leaves the shared Wintun driver in place. Existing state may
be reused if you switch distributions or reinstall. Review it before starting
another distribution if you want to keep the installations' identities separate.

The installer checks the state directory and `tailscaled-env.txt` before
starting the service. It creates a missing directory with a protected ACL
for SYSTEM and Administrators. It preserves existing secure state. If this
check fails, look for `PrepareTailscaleState` in the Windows Application log
(source `MsiInstaller`, event 11722), or save an MSI log with
`/L*V install.log`. Inspect the directory
and environment file in **Properties → Security → Advanced**. The directory
must disable inheritance. Assign ownership to SYSTEM or the built-in
Administrators group, and restrict write access to those principals. If the
path is a junction or symbolic link, or the environment file was hard-linked,
have an administrator restore a regular directory or file from a trusted
backup. Review any previously writable configuration and restore trusted
settings before retrying. Keep a secure backup of existing state and credentials.

### Recover a rejected environment file

An editor can leave `tailscaled-env.txt` owned by your personal account, or
leave that account with write access even after you change its owner. Either
condition prevents the installer from starting a LocalSystem service with
that file. This recovery also works with the 0.1.0 MSI.

Use the following steps when the state directory is a regular, protected
directory owned by SYSTEM or Administrators and only those two principals
can write to it or inherit write access to its files. Close the installer
and editors. In an **elevated PowerShell**, prepare a new file alongside the
original. Keep this PowerShell window open for the second step.

```powershell
$ErrorActionPreference = 'Stop'
$envFile = Join-Path $env:ProgramData 'Tailscale\tailscaled-env.txt'
$id = [guid]::NewGuid().ToString('N')
$reviewed = "$envFile.review-$id.txt"
$backup = "$envFile.bak-$id"
[IO.File]::Open($reviewed, [IO.FileMode]::CreateNew).Dispose()
Start-Process notepad.exe -ArgumentList ('"' + $reviewed + '"') -Wait
```

Enter the proxy and other settings you independently trust, then save and
close the editor. An empty file selects the default outbound connection.
Reset the **new file** to the verified directory's permissions and assign
its owner to the built-in Administrators group. Then move the original to its
backup name and put the reviewed file in place before retrying installation.

```powershell
icacls.exe $reviewed /reset
if ($LASTEXITCODE) { throw 'Could not reset the environment file permissions.' }
icacls.exe $reviewed /setowner '*S-1-5-32-544'
if ($LASTEXITCODE) { throw 'Could not set the environment file owner.' }
[IO.File]::Move($envFile, $backup)
try {
    [IO.File]::Move($reviewed, $envFile)
} catch {
    if (!(Test-Path -LiteralPath $envFile)) { [IO.File]::Move($backup, $envFile) }
    throw
}
Write-Host "Original configuration saved at $backup"
```

## Configure the daemon's upstream SOCKS5 proxy

New installations create an empty `%ProgramData%\Tailscale\tailscaled-env.txt`
owned by SYSTEM. Open it as an administrator. Add or
update the setting below without overwriting unrelated settings. Replace the
loopback example with the numeric IP and port of your own proxy. Omit or
clear the setting to use the daemon's default outbound behavior.

```ini
TS_UPSTREAM_SOCKS5=127.0.0.1:1080
```

If the proxy requires username/password authentication, add
`TS_UPSTREAM_SOCKS5_AUTH_FILE=C:\ProgramData\Tailscale\proxy-auth.json`.
Use an absolute path and leave the value unquoted, even if it contains spaces.
Before putting real credentials in the UTF-8 JSON file, restrict its Windows
ACL to SYSTEM and authorized administrators. Keep the environment file and
its containing directory writable only by trusted administrators and SYSTEM.
If an editor replaces the file on save, check its owner and write permissions
again before restarting the service. See **Recover a rejected environment
file** for older installations or a file created under an individual account.

```json
{"username":"example-user","password":"example-password"}
```

Restart the service with `Restart-Service Tailscale` in elevated PowerShell.
SOCKS5 username/password authentication does not encrypt the credentials on
its own. Use a local proxy or a trusted network path. This setting covers the
daemon's control, DERP and log upload TCP paths, and selected IPv4 UDP paths
via SOCKS5 UDP ASSOCIATE. Proxy UDP support, NAT and the remote peer affect
whether peer traffic can connect directly. The release workflow builds the
package, verifies its asset checksums and checks interactive installation
and the official GUI connection to the fork on a Windows desktop. See the source tree's
`docs/upstream-socks5.md` for the detailed data path boundaries.
