#!/usr/bin/env bash
# SPDX-License-Identifier: BSD-3-Clause
# Install the published myTailscale binaries without replacing an existing
# tailscaled unit, its arguments, preferences, or state. Requires Bash 4.4+.
set -Eeuo pipefail
umask 077

VERSION=0.1.4
PROXY_MODE=
SOCKS5=
AUTH_SOURCE=
ASK_AUTH=0
NO_LOGIN=0
UNIT=tailscaled.service
PROXY_ENV=/etc/tailscale/mytailscale-proxy.env
AUTH_DEST=/etc/tailscale/mytailscale-socks5-auth.json
DROPIN=/etc/systemd/system/tailscaled.service.d/zz-mytailscale-proxy.conf
NEW_UNIT=/etc/systemd/system/tailscaled.service
DEFAULTS=/etc/default/tailscaled
STAGE=
BACKUP=
CHANGING=0
COMMITTED=0
EXISTING=0
WAS_ACTIVE=0
OLD_ENABLED=disabled
declare -a TARGETS=() HAD_FILE=() NEW_DIRS=() TEMP_FILES=()

say() { printf '%s\n' "$*"; }
warn() { printf '提示：%s\n' "$*" >&2; }
die() { printf '错误：%s\n' "$*" >&2; exit 1; }
usage() {
  cat <<'EOF'
myTailscale Linux 安装器（systemd，amd64 / arm64）

用法：sudo bash install.sh --socks5 127.0.0.1:1080 [选项]
      sudo bash install.sh --no-proxy [选项]

  --socks5 IP:端口     上游 SOCKS5；数字 IP，不加 socks5://
  --no-proxy           明确关闭本分支的上游 SOCKS5 设置
  --auth-file /路径    从 UTF-8 JSON 文件复制代理用户名和密码
  --proxy-auth         从 /dev/tty 输入代理用户名和密码，密码不回显
  --version 0.1.4       选择已发布版本（默认固定为 0.1.4）
  --no-login           安装并启动服务，不执行 tailscale up
  --help               显示帮助

不提供代理选项时，仅在有控制终端的情况下询问代理地址。
认证文件只含 {"username":"...","password":"..."}。
已有 Tailscale 状态和身份不变；启动失败会恢复本次改动的文件及服务状态。
EOF
}

while (($#)); do
  case "$1" in
    --socks5)
      (($# >= 2)) || die '--socks5 缺少地址。'
      [[ -z "$PROXY_MODE" ]] || die '--socks5 和 --no-proxy 只能选择一次。'
      PROXY_MODE=socks5; SOCKS5=$2; shift 2 ;;
    --no-proxy)
      [[ -z "$PROXY_MODE" ]] || die '--socks5 和 --no-proxy 只能选择一次。'
      PROXY_MODE=direct; shift ;;
    --auth-file)
      (($# >= 2)) || die '--auth-file 缺少绝对路径。'
      [[ -z "$AUTH_SOURCE" && "$ASK_AUTH" == 0 ]] || die '认证选项只能选择一次。'
      AUTH_SOURCE=$2; shift 2 ;;
    --proxy-auth)
      [[ -z "$AUTH_SOURCE" && "$ASK_AUTH" == 0 ]] || die '认证选项只能选择一次。'
      ASK_AUTH=1; shift ;;
    --version)
      (($# >= 2)) || die '--version 缺少版本号。'
      VERSION=$2; shift 2 ;;
    --no-login) NO_LOGIN=1; shift ;;
    --help|-h) usage; exit 0 ;;
    *) die "未知参数：$1（查看 --help）。" ;;
  esac
done

(( BASH_VERSINFO[0] > 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] >= 4) )) || die '需要 Bash 4.4 或更新版本。'
(( EUID == 0 )) || die '请使用 sudo bash 运行此脚本。'
[[ "$(uname -s)" == Linux ]] || die '此脚本仅支持 Linux。'
[[ "$VERSION" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || die '版本号应为 0.1.4 这样的三段数字。'
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) die '仅提供 amd64（x86_64）和 arm64（aarch64）安装包。' ;;
esac
for command in systemctl tar sha256sum awk sed grep install cp mv rm mkdir rmdir mktemp chmod chown stat readlink dirname basename date timeout flock env sleep; do
  command -v "$command" >/dev/null 2>&1 || die "缺少依赖：$command。请先通过系统包管理器安装。"
done
SYSTEMCTL=$(command -v systemctl)
if command -v curl >/dev/null 2>&1; then
  DOWNLOADER=curl
elif command -v wget >/dev/null 2>&1; then
  DOWNLOADER=wget
else
  die '需要 curl 或 wget 来下载 Release。'
fi
[[ -d /run/systemd/system ]] || die '系统未运行 systemd；请按仓库文档手工安装。'
"$SYSTEMCTL" show --property=Version --value >/dev/null || die '无法连接 systemd。'
[[ -c /dev/net/tun ]] || die '未找到 /dev/net/tun。请先启用 TUN 设备，再运行安装器。'

open_tty() {
  { exec 3<>/dev/tty; } 2>/dev/null || die '没有可用控制终端；请显式传入 --socks5 或 --no-proxy，认证使用 --auth-file。'
}
if [[ -z "$PROXY_MODE" ]]; then
  open_tty
  printf 'SOCKS5 数字 IP:端口（例如 127.0.0.1:1080；输入 direct 表示直连）：' >&3
  IFS= read -r SOCKS5 <&3 || die '未读取到代理地址。'
  if [[ "$SOCKS5" == direct ]]; then PROXY_MODE=direct; SOCKS5=; else PROXY_MODE=socks5; fi
fi
if [[ "$PROXY_MODE" == direct ]]; then
  [[ -z "$AUTH_SOURCE" && "$ASK_AUTH" == 0 ]] || die '--no-proxy 不能同时配置代理认证。'
else
  [[ -n "$SOCKS5" ]] || die '代理地址不能为空；如需直连请使用 --no-proxy。'
  # A zone name must also be safe as one EnvironmentFile value.
  [[ ! "$SOCKS5" =~ [[:space:][:cntrl:]] ]] || die '代理地址不能包含空白或控制字符。'
  for forbidden in "'" '"' '\' '$' '`' '#' '='; do
    [[ "$SOCKS5" != *"$forbidden"* ]] || die '代理地址含不支持的字符。'
  done
fi
if [[ -n "$AUTH_SOURCE" ]]; then
  [[ "$AUTH_SOURCE" == /* && -f "$AUTH_SOURCE" && -r "$AUTH_SOURCE" ]] || die '--auth-file 必须是可读取的普通文件的绝对路径。'
fi

property() { "$SYSTEMCTL" show "$UNIT" --property="$1" --value; }
safe_path() {
  local path=$1 parent mode
  [[ "$path" =~ ^/[a-zA-Z0-9_./+-]+$ && "$path" != *'/../'* && "$path" != *'/./'* ]] || die "不支持自动修改此路径：$path"
  [[ ! -L "$path" && ( ! -e "$path" || -f "$path" ) ]] || die "目标必须是普通文件，不能是符号链接：$path"
  if [[ -e "$path" ]]; then [[ "$(stat -c %u "$path")" == 0 ]] || die "目标不属于 root：$path"; fi
  parent=$(dirname "$path")
  while [[ ! -e "$parent" ]]; do parent=$(dirname "$parent"); done
  parent=$(readlink -f "$parent")
  while :; do
    mode=$(stat -c %a "$parent")
    [[ "$(stat -c %u "$parent")" == 0 ]] && (( (8#$mode & 0022) == 0 )) || die "目标路径的上级目录可由非 root 用户修改：$parent"
    [[ "$parent" == / ]] && break
    parent=$(dirname "$parent")
  done
}
find_socket() {
  local arg next=0 found=
  for arg in "$@"; do
    if (( next )); then found=$arg; next=0; continue; fi
    case "$arg" in
      --socket=*|-socket=*) found=${arg#*=} ;;
      --socket|-socket) next=1 ;;
    esac
  done
  (( ! next )) && [[ "$found" =~ ^/[a-zA-Z0-9_./+-]+$ ]] || die '无法安全识别已有服务的 socket；请使用明确 --socket=/绝对路径 的 tailscaled unit。'
  SOCKET=$found
}

# /run is root-owned; unlike /run/lock it is not normally world-writable.
safe_path /run/mytailscale-install.lock
exec 9>/run/mytailscale-install.lock
flock -n 9 || die '已有 myTailscale 安装器正在运行。'

load_state=$(property LoadState)
if [[ "$load_state" == loaded ]]; then
  EXISTING=1
  [[ "$(property User)" == '' || "$(property User)" == root ]] || die '不支持自动修改以非 root 用户运行的自定义 tailscaled 服务。'
  [[ "$(property DynamicUser)" != yes && -z "$(property RootDirectory)" && -z "$(property RootImage)" ]] || die '不支持 DynamicUser、RootDirectory 或 RootImage 自定义服务。'
  unit_type=$(property Type)
  [[ "$unit_type" == simple || "$unit_type" == exec || "$unit_type" == notify ]] || die "不支持此自定义服务类型：$unit_type"
  start=$(property ExecStart)
  start_pattern='^\{ path=([^ ;]+) ; argv\[\]='
  [[ "$start" =~ $start_pattern ]] || die '无法识别 ExecStart；安装器只支持直接运行 tailscaled 的服务。'
  DAEMON=${BASH_REMATCH[1]}
  [[ "$(basename "$DAEMON")" == tailscaled && "${start#*'{ path='}" != *'{ path='* ]] || die '不支持启动包装器或多个 ExecStart 命令。'
  [[ -f "$DAEMON" ]] || die '已有 unit 的 tailscaled 文件不存在，请先修复原安装。'
  DAEMON=$(readlink -f "$DAEMON")
  if ! IFS= read -r -N 4 elf_magic < "$DAEMON" || [[ "$elf_magic" != $'\177ELF' ]]; then
    die '已有 tailscaled 不是 ELF 二进制；安装器不会替换同名启动脚本或包装器。'
  fi
  active=$(property ActiveState)
  case "$active" in active) WAS_ACTIVE=1 ;; inactive|failed) ;; *) die "服务正在切换状态（$active），请稍后再试。" ;; esac
  OLD_ENABLED=$("$SYSTEMCTL" is-enabled "$UNIT" 2>/dev/null || true)
  case "$OLD_ENABLED" in enabled|enabled-runtime|disabled) ;; *) die "不支持自动修改此启用状态的 unit：$OLD_ENABLED" ;; esac
  unset_env=$(property UnsetEnvironment)
  [[ ! "$unset_env" =~ (^|[[:space:]])TS_UPSTREAM_SOCKS5(_AUTH_FILE)?([=[:space:]]|$) ]] || die '已有 unit 的 UnsetEnvironment 会移除代理变量，请先调整该自定义配置。'
  if (( WAS_ACTIVE )); then
    pid=$(property MainPID)
    [[ "$pid" =~ ^[1-9][0-9]*$ && -r "/proc/$pid/cmdline" ]] || die '无法读取已有服务的真实启动参数。'
    mapfile -d '' -t args < "/proc/$pid/cmdline"
    find_socket "${args[@]}"
  else
    # Do not evaluate systemd shell-like text. Only an explicit socket and an
    # empty FLAGS expansion can be identified safely in an inactive service.
    argv=${start#*' ; argv[]='}; argv=${argv%%' ; ignore_errors='*}
    read -r -a args <<< "$argv"
    find_socket "${args[@]}"
    [[ "$(property Environment)" != *FLAGS=* && "$(property PassEnvironment)" != *FLAGS* ]] || die '停止的自定义服务含 FLAGS 环境设置；请先启动原服务后重试。'
    env_paths=$(property EnvironmentFiles)
    env_paths=${env_paths//' (ignore_errors=no)'/}; env_paths=${env_paths//' (ignore_errors=yes)'/}
    read -r -a env_files <<< "$env_paths"
    for env_file in "${env_files[@]}"; do
      [[ "$env_file" =~ ^/[a-zA-Z0-9_./+-]+$ ]] || die '无法安全解析停止服务的 EnvironmentFile 路径。'
      [[ -f "$env_file" ]] || continue
      while IFS= read -r line || [[ -n "$line" ]]; do
        if [[ "$line" =~ ^[[:space:]]*FLAGS[[:space:]]*= ]]; then
          value=${line#*=}; value=${value//[[:space:]]/}
          [[ -z "$value" || "$value" == '""' || "$value" == "''" ]] || die '停止的自定义服务使用非空 FLAGS；请先启动原服务后重试，以读取真实 socket。'
        fi
      done < "$env_file"
    done
    for arg in "${args[@]}"; do
      if [[ "$arg" == '$'* && "$arg" != '$FLAGS' && "$arg" != '${FLAGS}' ]]; then die '无法安全解析停止服务中的自定义参数变量。'; fi
    done
  fi
elif [[ "$load_state" == not-found ]]; then
  DAEMON=$(readlink -f /usr/sbin/tailscaled)
  SOCKET=/run/tailscale/tailscaled.sock
else
  die "tailscaled unit 状态为 $load_state；不会覆盖损坏、屏蔽或无法识别的 unit。"
fi
CLI=$(type -P tailscale || true)
if [[ -n "$CLI" ]]; then CLI=$(readlink -f "$CLI"); else CLI=$(readlink -f /usr/bin/tailscale); fi
[[ "$CLI" != "$DAEMON" ]] || die 'CLI 与 daemon 指向同一个文件，无法安全分别替换。'
safe_path "$CLI"; safe_path "$DAEMON"
safe_path "$PROXY_ENV"; safe_path "$DROPIN"
if [[ -e "$DROPIN" ]]; then
  grep -Fxq '# Managed by myTailscale install.sh.' "$DROPIN" || die "专用 drop-in 已有其他内容，安装器不会覆盖：$DROPIN"
fi
if (( EXISTING )); then
  read -r -a dropins <<< "$(property DropInPaths)"
  for path in "${dropins[@]}"; do
    [[ "$path" =~ ^/[a-zA-Z0-9_./+-]+$ ]] || die '已有 drop-in 路径无法安全识别。'
    if [[ "$(basename "$path")" == "$(basename "$DROPIN")" && "$path" != "$DROPIN" ]]; then die "已有同名 drop-in 冲突：$path"; fi
    if [[ "$(basename "$path")" > "$(basename "$DROPIN")" ]] && grep -Eq '^[[:space:]]*EnvironmentFile[[:space:]]*=' "$path"; then
      die "此后置 drop-in 会覆盖专用代理环境文件，请先调整：$path"
    fi
  done
else
  safe_path "$NEW_UNIT"; safe_path "$DEFAULTS"
fi
if [[ -n "$AUTH_SOURCE" || "$ASK_AUTH" == 1 ]]; then safe_path "$AUTH_DEST"; fi
[[ ! -L /var/backups && ( ! -e /var/backups || -d /var/backups ) ]] || die '/var/backups 必须是普通目录，不能是符号链接。'
safe_path /var/backups/.mytailscale-backup-check

cleanup() {
  local result=$?
  trap - EXIT INT TERM
  set +e
  for path in "${TEMP_FILES[@]}"; do rm -f -- "$path"; done
  if (( CHANGING && ! COMMITTED )); then rollback; fi
  [[ -z "$STAGE" ]] || rm -rf -- "$STAGE"
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
STAGE=$(mktemp -d /tmp/mytailscale-install.XXXXXX)
asset="mytailscale-v$VERSION-linux-$ARCH.tar.gz"
package=${asset%.tar.gz}
url="https://github.com/CoderDoubleflower/tailscale/releases/download/mytailscale-v$VERSION"
fetch() {
  if [[ "$DOWNLOADER" == curl ]]; then
    curl --fail --silent --show-error --location --retry 3 --connect-timeout 15 --max-time 240 --proto '=https' --tlsv1.2 "$1" --output "$2"
  else
    wget --quiet --https-only --timeout=30 --tries=3 --output-document="$2" "$1"
  fi
}
say "下载 myTailscale $VERSION（Linux $ARCH）并校验文件……"
fetch "$url/$asset" "$STAGE/$asset"
fetch "$url/SHA256SUMS" "$STAGE/SHA256SUMS"
checksum=$(awk -v file="$asset" '$2 == file { count++; if (NF != 2) bad=1; value=$1 } END { if (count != 1 || bad) exit 1; print value }' "$STAGE/SHA256SUMS") || die 'SHA256SUMS 中找不到唯一的所选压缩包记录。'
[[ "$checksum" =~ ^[0-9a-fA-F]{64}$ ]] || die '校验记录格式无效。'
printf '%s  %s\n' "$checksum" "$asset" > "$STAGE/selected.sha256"
(cd "$STAGE" && sha256sum --check --strict selected.sha256) || die '下载文件的 SHA-256 不匹配，系统未作更改。'
tar -tzf "$STAGE/$asset" > "$STAGE/members"
while IFS= read -r member; do
  [[ "$member" == "$package/"* && "$member" != *'/../'* && "$member" != *'/./'* ]] || die '压缩包包含非预期路径。'
done < "$STAGE/members"
tar -tvzf "$STAGE/$asset" | awk 'substr($0,1,1) != "-" && substr($0,1,1) != "d" { bad=1 } END { exit bad }' || die '压缩包包含符号链接或特殊文件。'
mkdir "$STAGE/unpacked"
tar -xzf "$STAGE/$asset" --no-same-owner --no-same-permissions -C "$STAGE/unpacked"
payload="$STAGE/unpacked/$package"
for file in tailscale tailscaled systemd/tailscaled.service systemd/tailscaled.defaults; do
  [[ -f "$payload/$file" && ! -L "$payload/$file" ]] || die "压缩包缺少文件：$file"
done
chmod 0755 "$payload/tailscale" "$payload/tailscaled"

json_string() {
  local value=$1 char code i
  printf '"'
  for ((i=0; i<${#value}; i++)); do
    char=${value:i:1}
    case "$char" in
      '"') printf '\\"' ;; '\') printf '\\\\' ;;
      *) printf -v code '%d' "'$char"; if (( code < 32 )); then printf '\\u%04x' "$code"; else printf '%s' "$char"; fi ;;
    esac
  done
  printf '"'
}
auth_staged=
if (( ASK_AUTH )); then
  open_tty
  printf 'SOCKS5 用户名：' >&3; IFS= read -r username <&3 || die '未读取到用户名。'
  printf 'SOCKS5 密码：' >&3; IFS= read -r -s password <&3 || die '未读取到密码。'; printf '\n' >&3
  auth_staged="$STAGE/auth.json"
  { printf '{"username":'; json_string "$username"; printf ',"password":'; json_string "$password"; printf '}\n'; } > "$auth_staged"
  unset username password
elif [[ -n "$AUTH_SOURCE" ]]; then
  auth_staged="$STAGE/auth.json"
  install -m 0600 -- "$AUTH_SOURCE" "$auth_staged"
fi
# Use the released daemon's own strict IP/JSON parser. A clean environment
# prevents inherited TS_BE_CLI or other TS_* settings from changing this check.
if ! env -i PATH="$PATH" TS_UPSTREAM_SOCKS5="$SOCKS5" TS_UPSTREAM_SOCKS5_AUTH_FILE="$auth_staged" \
  "$payload/tailscaled" --version > "$STAGE/version.txt"; then
  die '代理地址或认证文件校验失败，系统未作更改。'
fi
env -i PATH="$PATH" "$payload/tailscale" version >/dev/null
auth_value=
[[ -z "$auth_staged" ]] || auth_value=$AUTH_DEST
printf 'TS_UPSTREAM_SOCKS5=%s\nTS_UPSTREAM_SOCKS5_AUTH_FILE=%s\n' "$SOCKS5" "$auth_value" > "$STAGE/proxy.env"
printf '# Managed by myTailscale install.sh.\n[Service]\nEnvironmentFile=%s\n' "$PROXY_ENV" > "$STAGE/proxy.conf"

TARGETS=("$CLI" "$DAEMON" "$PROXY_ENV" "$DROPIN")
[[ -z "$auth_staged" ]] || TARGETS+=("$AUTH_DEST")
if (( ! EXISTING )); then
  TARGETS+=("$NEW_UNIT")
  [[ -e "$DEFAULTS" ]] || TARGETS+=("$DEFAULTS")
fi
[[ -d /var/backups ]] || mkdir -m 0755 /var/backups
BACKUP=$(mktemp -d "/var/backups/mytailscale-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")
chmod 0700 "$BACKUP"
for i in "${!TARGETS[@]}"; do
  path=${TARGETS[$i]}
  if [[ -e "$path" ]]; then
    cp -a -- "$path" "$BACKUP/$i"
    HAD_FILE[$i]=1
  else
    HAD_FILE[$i]=0
  fi
  printf '%s\t%s\t%s\n' "$i" "${HAD_FILE[$i]}" "$path" >> "$BACKUP/files.tsv"
done
printf 'Unit: %s\nExisting unit: %s\nPreviously active: %s\nPrevious enable state: %s\n' "$UNIT" "$EXISTING" "$WAS_ACTIVE" "$OLD_ENABLED" > "$BACKUP/service.txt"

ensure_dir() {
  local directory=$1
  if [[ ! -d "$directory" ]]; then
    mkdir -p -m 0755 -- "$directory"
    NEW_DIRS+=("$directory")
  fi
}
replace_file() {
  local source=$1 target=$2 mode=$3 temporary
  ensure_dir "$(dirname "$target")"
  temporary=$(mktemp "$(dirname "$target")/.mytailscale.XXXXXX")
  TEMP_FILES+=("$temporary")
  install -o root -g root -m "$mode" -- "$source" "$temporary"
  mv -fT -- "$temporary" "$target"
}
rollback() {
  local failed=0 i path temporary
  warn '安装或服务启动失败，正在恢复原文件和服务状态……'
  timeout 60 "$SYSTEMCTL" stop "$UNIT" >/dev/null 2>&1 || true
  if [[ "$OLD_ENABLED" != enabled ]]; then "$SYSTEMCTL" disable "$UNIT" >/dev/null 2>&1 || true; fi
  for ((i=${#TARGETS[@]}-1; i>=0; i--)); do
    path=${TARGETS[$i]}
    if [[ "${HAD_FILE[$i]}" == 1 ]]; then
      temporary=$(mktemp "$(dirname "$path")/.mytailscale-restore.XXXXXX") || { failed=1; continue; }
      if cp -a -- "$BACKUP/$i" "$temporary" && mv -fT -- "$temporary" "$path"; then :; else failed=1; rm -f -- "$temporary"; fi
    else
      rm -f -- "$path" || failed=1
    fi
  done
  for ((i=${#NEW_DIRS[@]}-1; i>=0; i--)); do rmdir -- "${NEW_DIRS[$i]}" 2>/dev/null || true; done
  "$SYSTEMCTL" daemon-reload || failed=1
  if (( EXISTING )); then
    case "$OLD_ENABLED" in
      enabled) "$SYSTEMCTL" enable "$UNIT" >/dev/null 2>&1 || failed=1 ;;
      enabled-runtime) "$SYSTEMCTL" enable --runtime "$UNIT" >/dev/null 2>&1 || failed=1 ;;
      disabled) "$SYSTEMCTL" disable "$UNIT" >/dev/null 2>&1 || failed=1 ;;
    esac
    if (( WAS_ACTIVE )); then timeout 60 "$SYSTEMCTL" restart "$UNIT" || failed=1; else timeout 60 "$SYSTEMCTL" stop "$UNIT" || failed=1; fi
  fi
  if (( failed )); then warn "回滚未完全成功，请检查 systemctl status tailscaled。原文件备份：$BACKUP"; else warn "已恢复原文件和服务状态。备份保留在：$BACKUP"; fi
}

say "安装到 $CLI 和 $DAEMON；原文件备份：$BACKUP"
CHANGING=1
if (( EXISTING )); then timeout 60 "$SYSTEMCTL" stop "$UNIT"; fi
replace_file "$payload/tailscale" "$CLI" 0755
replace_file "$payload/tailscaled" "$DAEMON" 0755
replace_file "$STAGE/proxy.env" "$PROXY_ENV" 0600
replace_file "$STAGE/proxy.conf" "$DROPIN" 0644
[[ -z "$auth_staged" ]] || replace_file "$auth_staged" "$AUTH_DEST" 0600
if (( ! EXISTING )); then
  replace_file "$payload/systemd/tailscaled.service" "$NEW_UNIT" 0644
  [[ -e "$DEFAULTS" ]] || replace_file "$payload/systemd/tailscaled.defaults" "$DEFAULTS" 0644
fi
"$SYSTEMCTL" daemon-reload
effective_files=$(property EnvironmentFiles)
[[ "$effective_files" == *"$PROXY_ENV (ignore_errors=no)" ]] || die '专用代理环境文件不是最后生效的 EnvironmentFile，无法保证配置优先级。'
"$SYSTEMCTL" enable "$UNIT"
timeout 60 "$SYSTEMCTL" restart "$UNIT"
"$SYSTEMCTL" is-active --quiet "$UNIT" || die 'tailscaled 未保持运行。'
backend=
for ((attempt=0; attempt<20; attempt++)); do
  if timeout 5 env -i PATH="$PATH" "$CLI" --socket="$SOCKET" status --json --peers=false > "$STAGE/status.json" 2>/dev/null; then
    backend=$(sed -n 's/^[[:space:]]*"BackendState":[[:space:]]*"\([^"]*\)".*/\1/p' "$STAGE/status.json")
    [[ -z "$backend" ]] || break
  fi
  sleep 1
done
[[ -n "$backend" ]] || die '服务已启动，但无法通过已识别的 socket 访问 LocalAPI。'
COMMITTED=1
say "安装完成：myTailscale $VERSION（$ARCH），服务已启用。"
say "代理配置：$PROXY_ENV"
if (( NO_LOGIN )); then
  say "已按 --no-login 跳过登录/连接。需要时运行：sudo $CLI --socket=$SOCKET up"
elif [[ "$backend" == NeedsLogin || "$backend" == Stopped ]]; then
  say '正在连接；首次登录请打开下方 tailscale up 给出的链接。'
  # Do not pass up flags: bare up preserves an existing profile's preferences.
  if timeout --foreground 120 env -i PATH="$PATH" "$CLI" --socket="$SOCKET" up; then
    say 'Tailscale 已连接。'
  else
    warn "程序和服务已安装，登录/连接尚未完成。可继续运行：sudo $CLI --socket=$SOCKET up"
  fi
elif [[ "$backend" == NeedsMachineAuth ]]; then
  say '安装完成；该设备正在等待 Tailscale 管理员批准。'
else
  say "当前 Tailscale 状态：$backend。已有偏好和登录身份保持不变。"
fi
