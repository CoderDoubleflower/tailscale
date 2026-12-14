# myTailscale Linux 使用说明

Linux 包包含 `tailscale` 命令行工具、`tailscaled` 后台服务、systemd 模板和许可证。提供 `amd64`（x86_64）与 `arm64`（aarch64）两种架构，使用 `CGO_ENABLED=0` 构建。本分支的上游 SOCKS5 功能由后台服务读取配置。

## 1. 下载并解压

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

## 2. 安装服务

以下命令适用于使用 systemd 的 Linux；常规 TUN 模式需要系统提供 `/dev/net/tun`。容器、NAS 专用套件以及不使用 systemd 的系统需要按其运行环境配置服务。

### 已经安装过 Tailscale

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

### 全新安装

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

## 3. 配置 SOCKS5 代理并启动

使用 systemd drop-in 为服务配置环境变量。这种方式也适用于已经安装的官方服务：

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
sudo tailscale up
tailscale status
```

首次运行 `tailscale up` 后，按终端给出的链接登录。已经登录的设备可直接检查 `tailscale status`。普通终端中的 `export` 不会更改已经启动的 systemd 服务环境。

### 代理需要用户名和密码时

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

## 4. 检查、更新和恢复

```bash
systemctl status tailscaled --no-pager
journalctl -u tailscaled -n 80 --no-pager
tailscale status
```

TCP 控制连接、DERP 中继和日志上传使用 SOCKS5 CONNECT。IPv4 的 STUN、打洞和 WireGuard 数据使用 UDP ASSOCIATE；代理不支持 UDP 时，可在 CONNECT 可用的情况下使用 DERP。独立 DNS 解析器、CLI 的独立 `netcheck` 和本地 peer-relay 服务不在此设置覆盖范围内。完整行为见 [上游 SOCKS5 说明](https://github.com/CoderDoubleflower/tailscale/blob/main/docs/upstream-socks5.md)。

停用代理时，从设置过的 drop-in 或环境文件中删除 `TS_UPSTREAM_SOCKS5`、`TS_UPSTREAM_SOCKS5_AUTH_FILE`，执行 `daemon-reload` 并重启服务。

本发行包禁用内置自更新；更新本分支时，从 Releases 下载新文件并停止服务后替换。发行版包管理器更新官方 Tailscale 时可能覆盖这些文件。需要恢复官方版本时，使用保留的备份或官方包管理器重新安装，并保留原状态目录。
