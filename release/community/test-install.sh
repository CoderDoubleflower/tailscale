#!/usr/bin/env bash
# SPDX-License-Identifier: BSD-3-Clause
# Destructive lifecycle checks for a fresh, disposable GitHub-hosted Linux VM.
# Uses published binaries and real systemd; never logs in to a tailnet.
set -euo pipefail
umask 077

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
[[ $EUID == 0 ]] || fail 'Run this test as root.'
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_OS:-} == Linux ]] || \
  fail 'This test is only for a disposable GitHub Actions Linux runner.'
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64) arch=arm64 ;;
  *) fail 'Unsupported test host architecture.' ;;
esac
[[ $arch == "${EXPECTED_ARCH:?Missing EXPECTED_ARCH}" ]] || fail 'Runner architecture mismatch.'
[[ -d /run/systemd/system ]] || fail 'A running systemd instance is required.'
if [[ ! -c /dev/net/tun ]]; then modprobe tun; fi
[[ -c /dev/net/tun ]] || fail '/dev/net/tun is unavailable.'
[[ $(systemctl show tailscaled.service --property=LoadState --value) == not-found ]] || \
  fail 'Use a fresh runner without an existing Tailscale service.'

repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
installer="$repo/install.sh"
[[ -f $installer ]] || fail 'install.sh is missing from the checkout.'
work=$(mktemp -d /tmp/mytailscale-install-test.XXXXXX)
started=$(date --iso-8601=seconds)
real_systemctl=$(command -v systemctl)
proxy_env=/etc/tailscale/mytailscale-proxy.env
proxy_auth=/etc/tailscale/mytailscale-socks5-auth.json
marker=/var/lib/tailscale/installer-ci-marker
unit=''

# All credentials below are synthetic. Still omit credential-related lines from
# failure output so the logging pattern stays suitable for credential tests.
redact_logs() {
  python3 -c 'import re,sys; print("".join(line for line in sys.stdin if not re.search(r"password|username|auth.file|ci.user|ci.test.secret", line, re.I)), end="")'
}
finish() {
  local result=$?
  trap - EXIT
  set +e
  if (( result != 0 )); then
    printf '\nInstaller test failed; service state and recent non-credential logs:\n' >&2
    "$real_systemctl" show tailscaled.service \
      --property=ActiveState,SubState,MainPID,UnitFileState,Result >&2
    journalctl -u tailscaled.service --since "$started" -n 60 --no-pager --output=cat 2>/dev/null | redact_logs >&2
  fi
  "$real_systemctl" stop tailscaled.service >/dev/null 2>&1
  rm -rf -- "$work"
  exit "$result"
}
trap finish EXIT

run_install() {
  local label=$1
  shift
  printf '\nTEST: %s\n' "$label"
  if ! bash "$installer" --no-login "$@" > "$work/$label.log" 2>&1; then
    tail -n 60 "$work/$label.log" | redact_logs >&2
    fail "$label: installer returned an error."
  fi
}

check_service() {
  "$real_systemctl" is-active --quiet tailscaled.service || fail 'Service is not active.'
  [[ $("$real_systemctl" is-enabled tailscaled.service) == enabled ]] || fail 'Service is not persistently enabled.'
  local pid
  pid=$("$real_systemctl" show tailscaled.service --property=MainPID --value)
  [[ $pid =~ ^[1-9][0-9]*$ ]] || fail 'Service has no live MainPID.'
  # Read only the two requested proxy values; never print the process environment.
  python3 - "$pid" "$1" "$2" <<'PY'
import pathlib
import sys

pid, endpoint, auth = sys.argv[1:]
wanted = {b'TS_UPSTREAM_SOCKS5': endpoint, b'TS_UPSTREAM_SOCKS5_AUTH_FILE': auth}
actual = {}
for item in pathlib.Path(f'/proc/{pid}/environ').read_bytes().split(b'\0'):
    key, _, value = item.partition(b'=')
    if key in wanted:
        actual[key] = value.decode()
if any(actual.get(key, '') != value for key, value in wanted.items()):
    raise SystemExit('Daemon proxy environment differs from the requested configuration')
PY
}

check_preserved() {
  [[ $(sha256sum "$unit") == "$unit_hash" ]] || fail 'Existing service unit changed.'
  [[ $(sha256sum /etc/default/tailscaled) == "$defaults_hash" ]] || fail 'Existing PORT, FLAGS or environment file changed.'
  [[ $(sha256sum "$marker") == "$marker_hash" ]] || fail 'Existing state-directory marker changed.'
  local pid
  pid=$("$real_systemctl" show tailscaled.service --property=MainPID --value)
  python3 - "$pid" <<'PY'
import pathlib
import sys

args = pathlib.Path(f'/proc/{sys.argv[1]}/cmdline').read_bytes().split(b'\0')
if b'--port=41852' not in args or b'--no-logs-no-support' not in args:
    raise SystemExit('The running daemon lost the existing PORT or FLAGS setting')
PY
}

# Content and ownership/modes of the deployment, excluding mutable daemon state.
snapshot() {
  python3 - "$unit" "$marker" <<'PY'
import hashlib
import json
import os
import pathlib
import stat
import sys

roots = [pathlib.Path(p) for p in ['/usr/bin/tailscale', '/usr/sbin/tailscaled',
         '/etc/default/tailscaled', '/etc/tailscale',
         '/etc/systemd/system/tailscaled.service.d', *sys.argv[1:]]]
items = {}
for root in roots:
    paths = [root]
    if root.is_dir() and not root.is_symlink():
        paths += sorted(root.rglob('*'))
    for path in paths:
        if not path.exists() and not path.is_symlink():
            items[str(path)] = None
            continue
        meta = path.lstat()
        value = [stat.S_IMODE(meta.st_mode), meta.st_uid, meta.st_gid]
        if path.is_symlink():
            value += ['symlink', os.readlink(path)]
        elif path.is_file():
            with path.open('rb') as stream:
                value += ['sha256', hashlib.file_digest(stream, 'sha256').hexdigest()]
        items[str(path)] = value
print(json.dumps(items, sort_keys=True))
PY
}

printf 'Testing published myTailscale 0.1.4 installation on native %s.\n' "$arch"
run_install fresh --socks5 127.0.0.1:1
check_service 127.0.0.1:1 ''
[[ -f $proxy_env ]] || fail 'Installer-owned proxy environment file is missing.'
/usr/bin/tailscale version > "$work/client-version"
/usr/sbin/tailscaled --version > "$work/daemon-version"
cmp "$work/client-version" "$work/daemon-version"
grep -q '^  tailscale commit: [0-9a-f]\{40\}$' "$work/client-version"
printf 'Installed versions agree: '
head -n 1 "$work/client-version"

# Turn the fresh service into an existing customized installation. The stale
# authentication path must be cleared by the later EnvironmentFile override.
unit=$("$real_systemctl" show tailscaled.service --property=FragmentPath --value)
[[ -f $unit ]] || fail 'Cannot locate the installed service unit.'
printf '\n# Preserve this existing unit during subsequent installs.\n' >> "$unit"
printf 'Preserve the existing Tailscale state directory.\n' > "$marker"
cat > /etc/default/tailscaled <<'EOF'
PORT="41852"
FLAGS="--no-logs-no-support --verbose=0"
TS_UPSTREAM_SOCKS5=198.51.100.42:1080
TS_UPSTREAM_SOCKS5_AUTH_FILE=/nonexistent/legacy-socks5-auth.json
EOF
unit_hash=$(sha256sum "$unit")
defaults_hash=$(sha256sum /etc/default/tailscaled)
marker_hash=$(sha256sum "$marker")
"$real_systemctl" daemon-reload
run_install repeat --version 0.1.4 --socks5 127.0.0.1:1
check_service 127.0.0.1:1 ''
check_preserved

cat > "$work/auth.json" <<'EOF'
{"username":"ci-user","password":"ci-test-secret-one"}
EOF
run_install authenticated --version 0.1.4 --socks5 127.0.0.1:2 --auth-file "$work/auth.json"
check_service 127.0.0.1:2 "$proxy_auth"
check_preserved
[[ $(stat -c '%u:%g:%a' "$proxy_auth") == 0:0:600 ]] || fail 'Managed authentication file must be root:root mode 0600.'
python3 - "$work/auth.json" "$proxy_auth" <<'PY'
import json
import pathlib
import sys

expected, installed = (json.loads(pathlib.Path(p).read_text()) for p in sys.argv[1:])
if expected != installed:
    raise SystemExit('Installed proxy credentials differ from the supplied document')
PY
env TS_UPSTREAM_SOCKS5=127.0.0.1:2 TS_UPSTREAM_SOCKS5_AUTH_FILE="$proxy_auth" \
  /usr/sbin/tailscaled --version > /dev/null

# Duplicate keys are rejected by the real daemon's credential parser.
cat > "$work/invalid-auth.json" <<'EOF'
{"username":"ci-user","username":"duplicate","password":"ci-test-secret-one"}
EOF
snapshot > "$work/before-invalid"
before_pid=$("$real_systemctl" show tailscaled.service --property=MainPID --value)
printf '\nTEST: reject invalid address and credential JSON before modifying the installation\n'
for invalid in endpoint auth; do
  if [[ $invalid == endpoint ]]; then
    args=(--socks5 localhost:1080)
  else
    args=(--socks5 127.0.0.1:2 --auth-file "$work/invalid-auth.json")
  fi
  if bash "$installer" --no-login --version 0.1.4 "${args[@]}" > "$work/invalid-$invalid.log" 2>&1; then
    fail "Invalid $invalid configuration was accepted."
  fi
  snapshot > "$work/after-invalid"
  cmp "$work/before-invalid" "$work/after-invalid" || fail "Invalid $invalid input changed deployment files."
  [[ $("$real_systemctl" show tailscaled.service --property=MainPID --value) == "$before_pid" ]] || \
    fail "Invalid $invalid input restarted the service."
  check_service 127.0.0.1:2 "$proxy_auth"
done

# Only this test invocation injects a failure. Rollback's subsequent service
# operation reaches the real systemctl, without any test hooks in install.sh.
printf '\nTEST: restore the previous installation after a restart failure\n'
mkdir "$work/bin"
cat > "$work/bin/systemctl" <<EOF
#!/usr/bin/env bash
set -euo pipefail
for arg in "\$@"; do
  if [[ \$arg == restart && ! -e '$work/restart-failed' ]]; then
    : > '$work/restart-failed'
    printf 'Injected first restart failure.\n' >&2
    exit 1
  fi
done
exec '$real_systemctl' "\$@"
EOF
chmod 0755 "$work/bin/systemctl"
cat > "$work/next-auth.json" <<'EOF'
{"username":"ci-user","password":"ci-test-secret-two"}
EOF
snapshot > "$work/before-rollback"
if env PATH="$work/bin:$PATH" bash "$installer" --no-login --version 0.1.4 \
  --socks5 127.0.0.1:3 --auth-file "$work/next-auth.json" > "$work/rollback.log" 2>&1; then
  fail 'The injected restart failure was reported as a successful installation.'
fi
[[ -f $work/restart-failed ]] || {
  tail -n 60 "$work/rollback.log" | redact_logs >&2
  fail 'The restart failure was not reached.'
}
snapshot > "$work/after-rollback"
cmp "$work/before-rollback" "$work/after-rollback" || fail 'Rollback did not restore deployment contents and permissions.'
check_service 127.0.0.1:2 "$proxy_auth"
check_preserved

# The fixture's --no-logs-no-support flag stays in place, and no login is made.
run_install clear-proxy --version 0.1.4 --no-proxy
check_service '' ''
check_preserved
printf '\nPASS: fresh install, repeat install, preserved service/state/settings, proxy authentication, invalid-input rejection, rollback, and proxy removal on %s.\n' "$arch"
