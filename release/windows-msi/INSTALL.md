# Tailscale SOCKS5 (Community) for Windows

This independent, unsigned Windows x64 prerelease includes the open-source
`tailscaled` service, `tailscale` CLI, Wintun, and the community tray built
from `cmd/systray`. `BUILD-INFO.txt` identifies the package version, Tailscale code
version, source commit, and toolchain. Verify the MSI SHA-256 against
`SHA256SUMS` before installing.

## Install and log in

The MSI installs for all users in `%ProgramFiles%\Tailscale`
and starts the `Tailscale` service under LocalSystem. The service name is
shared with other Tailscale distributions. If the installer reports a service
conflict, uninstall the other distribution using its own uninstaller first.
After double-clicking the MSI, open **Tailscale** from the notification area
(including hidden icons) or the Start menu. Select **Log in…** or **Connect**
to sign in through your browser. The tray starts at the next Windows sign-in,
including after a silent installation. The menu also shows connection status,
profiles and available exit nodes. The daemon uses the existing SOCKS5 settings
in `%ProgramData%\Tailscale`. Upgrade from community 0.1.0 or 0.1.1 to move
the program files from `Tailscale SOCKS5 Community` to `Tailscale`.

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
and the notification-area menu on a Windows desktop. See the source tree's
`docs/upstream-socks5.md` for the detailed data path boundaries.
