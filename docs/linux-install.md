# myTailscale Linux 使用说明

Linux 包包含 `tailscale` 命令行工具、`tailscaled` 后台服务、systemd 模板和许可证。提供 `amd64`（x86_64）与 `arm64`（aarch64）两种架构，使用 `CGO_ENABLED=0` 构建。本分支的上游 SOCKS5 功能由后台服务读取配置。

## 一键安装（推荐）

适用于运行 systemd 的 Linux，支持 `amd64`（x86_64）和 `arm64`（aarch64）。OpenWrt、Alpine OpenRC、NAS 专用套件等其他服务管理方式不在此脚本支持范围内；常规 TUN 模式需提供 `/dev/net/tun`。

需要 Bash 4.4 或更新版本、`curl` 或 `wget`，以及 GNU/Linux 常用工具（包括 `tar`、`sha256sum`、`timeout` 和 `flock`）。下列一行命令使用 `curl`；缺少依赖时，先用系统包管理器安装。已有 systemd 服务应直接以 root 运行 `tailscaled`；启动包装器、非 root 账户或无法识别的自定义配置请使用手动安装方式。

把 `127.0.0.1:1080` 替换为实际可访问的 SOCKS5 地址，然后执行：

```bash
curl -fsSL https://raw.githubusercontent.com/CoderDoubleflower/tailscale/main/install.sh | sudo bash -s -- --socks5 127.0.0.1:1080
```

脚本自动识别架构，下载指定版本的发行包并校验 SHA-256，安装二进制、配置 systemd 和代理环境、启用开机启动并启动服务。已有安装保留原服务参数和状态目录；安装或服务启动校验失败时恢复本次变更。安装会重启 Tailscale 服务，如果当前远程连接依赖 Tailscale，请通过其他管理连接执行。

本次替换前的文件保存在脚本显示的 `/var/backups/mytailscale-*` 目录，目录仅供 root 访问。

### 用户名密码认证

交互填写凭据：

```bash
curl -fsSL https://raw.githubusercontent.com/CoderDoubleflower/tailscale/main/install.sh | sudo bash -s -- --socks5 127.0.0.1:1080 --proxy-auth
```

脚本从 `/dev/tty` 读取用户名和密码。也可以导入现有的认证文件；将下例路径替换为自己的绝对路径：

```bash
curl -fsSL https://raw.githubusercontent.com/CoderDoubleflower/tailscale/main/install.sh | sudo bash -s -- --socks5 127.0.0.1:1080 --auth-file /root/socks5-auth.json
```

认证文件必须是 UTF-8 无 BOM，内容示例：

```json
{"username":"your-user","password":"your-password"}
```

两种方式都会把凭据保存到 `/etc/tailscale/mytailscale-socks5-auth.json`，由 root 持有，权限为 `0600`。`--auth-file` 使用副本，之后修改原文件不会同步到服务；更新凭据时重新导入或编辑该副本并重启服务。

### 参数

| 参数 | 作用 |
| --- | --- |
| `--socks5 IP:PORT` | 指定代理，例如 `127.0.0.1:1080` 或 `[::1]:1080`；只能填数字 IP 和非零端口 |
| `--proxy-auth` | 从终端交互填写用户名密码，需要可用的 `/dev/tty` |
| `--auth-file /绝对路径` | 导入已有认证 JSON，与 `--proxy-auth` 互斥 |
| `--no-proxy` | 显式停用本分支的上游 SOCKS5 代理，与 `--socks5` 互斥 |
| `--no-login` | 跳过自动 `tailscale up`；服务仍会安装、启用和启动 |
| `--version 0.1.4` | 指定发行包版本，默认 `0.1.4` |

未指定代理模式时，有终端的会话可按提示选择；无人值守执行必须明确提供 `--socks5` 或 `--no-proxy`。代理地址不要加 `socks5://`，也不要填写 `localhost` 或域名。

### 登录与已有状态

首次使用时，脚本在需要登录时调用 `tailscale up`，在终端显示登录链接；需要在浏览器打开链接并完成授权。已在线的设备保持当前偏好，不会通过 `--reset` 或 `--force-reauth` 重新配置。如果设备需要管理员批准，按提示完成批准。

文件安装成功与加入 tailnet 是两个步骤。自动登录等待最多 120 秒，超时或连接暂未完成时保留已成功安装的程序和服务，并显示继续连接的命令。等待浏览器登录、管理员批准或代理连接时，应按终端提示继续处理；不应通过删除状态目录重新登录。使用 `--no-login` 后，可自行执行 `sudo tailscale up`；已有非默认 socket 的服务应使用脚本提示的完整命令。

### 后续修改代理

一键安装使用专用环境文件：

```bash
sudoedit /etc/tailscale/mytailscale-proxy.env
sudo systemctl restart tailscaled
```

例如无认证代理的配置为：

```ini
TS_UPSTREAM_SOCKS5=127.0.0.1:1080
TS_UPSTREAM_SOCKS5_AUTH_FILE=
```

使用用户名密码时，第二行应保留脚本生成的绝对路径：`TS_UPSTREAM_SOCKS5_AUTH_FILE=/etc/tailscale/mytailscale-socks5-auth.json`。修改凭据文件后也需要重启服务。

该文件通过 systemd drop-in 的 `EnvironmentFile` 加载，并追加到既有环境文件之后。`EnvironmentFile` 中的值优先于 `Environment=`，多个环境文件中的同名变量以最后加载的值为准。因此，一键安装后请修改此专用文件，保留原服务环境文件中的 `PORT`、`FLAGS` 等设置。

停用上游 SOCKS5 代理可重新运行脚本并选择 `--no-proxy`；也可将专用文件中的两个变量显式置空，再重启服务：

```ini
TS_UPSTREAM_SOCKS5=
TS_UPSTREAM_SOCKS5_AUTH_FILE=
```

不要只删除专用文件或其中的变量行，否则既有配置里的旧代理值可能重新生效。普通 Linux 不会读取 Windows 风格的 `tailscaled-env.txt`，终端中的 `export` 也不会改变 systemd 服务的环境。

## 手动安装

以下保留手动下载、替换和配置方法。已经使用一键脚本的设备，请按前一节修改专用环境文件；不要同时在多个位置修改同名代理变量。

### 1. 下载并解压

在 [GitHub Releases](https://github.com/CoderDoubleflower/tailscale/releases/tag/mytailscale-v0.1.4) 下载对应架构的 `.tar.gz` 和 `SHA256SUMS`。执行 `uname -m` 查看架构：`x86_64` 选 `amd64`，`aarch64` 选 `arm64`。

以下以 amd64 为例，在下载目录执行：

```bash
sha256sum --ignore-missing --check SHA256SUMS
tar -xzf mytailscale-v0.1.4-linux-amd64.tar.gz
cd mytailscale-v0.1.4-linux-amd64
./tailscale version
./tailscaled --version
```

请确认校验结果包含所下载压缩包的 `OK`。arm64 替换以上文件名中的 `amd64` 即可。

### 2. 安装服务

以下命令适用于使用 systemd 的 Linux；常规 TUN 模式需要系统提供 `/dev/net/tun`。容器、NAS 专用套件以及不使用 systemd 的系统需要按其运行环境配置服务。

#### 已经安装过 Tailscale

先查看实际路径，并保留现有服务、环境文件和 `/var/lib/tailscale` 状态目录：

```bash
command -v tailscale
systemctl cat tailscaled
```

下例适用于 CLI 在 `/usr/bin/tailscale`、服务的 `ExecStart` 和 `ExecStopPost` 使用 `/usr/sbin/tailscaled` 的安装。路径不同时，将命令中的目标路径改为查到的实际路径。停止服务会暂时断开此设备的 Tailscale 连接，远程操作请使用另一条管理连接。

```bash
sudo systemctl stop tailscaled
sudo cp -an /usr/bin/tailscale /usr/bin/tailscale.before-mytailscale
sudo cp -an /usr/sbin/tailscaled /usr/sbin/tailscaled.before-mytailscale
sudo install -m 0755 tailscale /usr/bin/tailscale
sudo install -m 0755 tailscaled /usr/sbin/tailscaled
```

接着按第 3 节配置代理，再启动服务。无需重新安装 systemd 模板或覆盖已有 `/etc/default/tailscaled`；保留原有登录状态。

#### 全新安装

在解压后的目录执行：

```bash
sudo install -m 0755 tailscale /usr/bin/tailscale
sudo install -m 0755 tailscaled /usr/sbin/tailscaled
sudo install -d -m 0755 /etc/default
sudo install -m 0644 systemd/tailscaled.service /etc/systemd/system/tailscaled.service
if ! sudo test -e /etc/default/tailscaled; then
  sudo install -m 0644 systemd/tailscaled.defaults /etc/default/tailscaled
fi
sudo systemctl daemon-reload
sudo systemctl enable tailscaled
```

### 3. 配置 SOCKS5 代理并启动

未使用一键脚本时，可以用 systemd drop-in 为服务配置环境变量。这种方式也适用于已有的官方服务：

```bash
sudo systemctl edit tailscaled
```

在编辑区加入以下内容，保存退出：

```ini
[Service]
Environment="TS_UPSTREAM_SOCKS5=127.0.0.1:1080"
```

将 `127.0.0.1:1080` 改成可供后台服务访问的 SOCKS5 地址。必须使用**数字 IP:端口**，不要加 `socks5://`，不要使用 `localhost` 或域名；IPv6 代理地址示例为 `[::1]:1080`。若现有服务的 `EnvironmentFile` 已定义 `TS_UPSTREAM_SOCKS5` 或 `TS_UPSTREAM_SOCKS5_AUTH_FILE`，请在原位置修改，避免环境文件覆盖 drop-in 中的值；实际路径以 `systemctl cat tailscaled` 为准。使用本包模板时，也可直接在该环境文件里加入 `TS_UPSTREAM_SOCKS5=127.0.0.1:1080`，并保留原来的 `PORT`、`FLAGS` 和其他设置。

```bash
sudo systemctl daemon-reload
sudo systemctl restart tailscaled
tailscale status
```

首次登录或需要恢复连接时执行 `sudo tailscale up`，按终端给出的链接登录。已经在线的设备只需检查 `tailscale status`，不要为替换二进制添加 `--reset` 或 `--force-reauth`。原服务使用非默认 socket 时，CLI 也需指定相同路径，例如 `sudo tailscale --socket=/实际路径/tailscaled.sock up`。普通终端中的 `export` 不会更改已经启动的 systemd 服务环境。

#### 代理需要用户名和密码时

创建只有 root 可读写的认证文件，再用编辑器填写；不要把真实凭据写进公开仓库或命令示例：

```bash
sudo install -d -m 0700 /etc/tailscale
sudo touch /etc/tailscale/socks5-auth.json
sudo chown root:root /etc/tailscale/socks5-auth.json
sudo chmod 0600 /etc/tailscale/socks5-auth.json
sudoedit /etc/tailscale/socks5-auth.json
```

文件内容为 UTF-8 无 BOM 的 JSON：

```json
{"username":"your-user","password":"your-password"}
```

在同一个 systemd drop-in 的 `[Service]` 节下追加：

```ini
Environment="TS_UPSTREAM_SOCKS5_AUTH_FILE=/etc/tailscale/socks5-auth.json"
```

若原服务环境文件已有 `TS_UPSTREAM_SOCKS5_AUTH_FILE`，请直接修改原值。执行 `sudo systemctl daemon-reload` 和 `sudo systemctl restart tailscaled`。认证路径必须是绝对路径；修改密码后也需重启服务。SOCKS5 用户名/密码认证本身没有传输加密，适合本地代理或可信链路。

## 检查、更新和恢复

```bash
systemctl status tailscaled --no-pager
journalctl -u tailscaled -n 80 --no-pager
tailscale status
```

TCP 控制连接、DERP 中继和日志上传使用 SOCKS5 CONNECT。IPv4 的 STUN、打洞和 WireGuard 数据使用 UDP ASSOCIATE；代理不支持 UDP 时，可在 CONNECT 可用的情况下使用 DERP。独立 DNS 解析器、CLI 的独立 `netcheck` 和本地 peer-relay 服务不在此设置覆盖范围内。完整行为见 [上游 SOCKS5 说明](https://github.com/CoderDoubleflower/tailscale/blob/main/docs/upstream-socks5.md)。

手动安装停用代理时，在设置过的 drop-in 或环境文件中清空 `TS_UPSTREAM_SOCKS5`、`TS_UPSTREAM_SOCKS5_AUTH_FILE`，避免其他配置中的旧值重新生效；修改 drop-in 后执行 `daemon-reload`，再重启服务。一键安装的主机按上文专用环境文件的说明操作。

本发行包禁用内置自更新；更新本分支时，从 Releases 下载新文件并停止服务后替换。发行版包管理器更新官方 Tailscale 时可能覆盖这些文件。需要恢复官方版本时，使用保留的备份或官方包管理器重新安装，并保留原状态目录。
