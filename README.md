# myTailscale

基于 [Tailscale](https://github.com/tailscale/tailscale) 的个人分支，为 `tailscaled` 增加上游 SOCKS5 代理支持。`tailscale` 是命令行工具，`tailscaled` 是后台服务。

## 功能

- 控制连接、DERP 中继连接和日志上传通过 SOCKS5 TCP CONNECT。
- IPv4 的 STUN、打洞和 WireGuard 数据通过 SOCKS5 UDP ASSOCIATE；UDP 不可用且 TCP CONNECT 可用时，可通过 SOCKS5 TCP 使用 DERP。
- 支持无认证、用户名/密码认证；修改配置后重启服务生效。
- 不设置 `TS_UPSTREAM_SOCKS5` 时，保留原有网络行为。

## 下载

打开 [mytailscale-v0.1.4 Release](https://github.com/CoderDoubleflower/tailscale/releases/tag/mytailscale-v0.1.4)，按系统选择：

| 文件 | 用途 |
| --- | --- |
| `tailscale.exe`、`tailscaled.exe` | Windows x64：替换官方安装目录中的同名文件 |
| `mytailscale-v0.1.4-windows-amd64.zip` | Windows x64 两个 exe 的打包下载 |
| `mytailscale-v0.1.4-linux-amd64.tar.gz` | Linux x86_64 / Intel、AMD 64 位 |
| `mytailscale-v0.1.4-linux-arm64.tar.gz` | Linux aarch64 / ARM 64 位 |
| `SHA256SUMS`、`BUILD-INFO.txt` | 文件校验与构建来源 |

本次 Windows 两个 exe 复用此前基于 `fb719a2` 构建的原文件，没有重新编译；Linux 版本为本次新构建。准确的源码版本及构建信息见 Release 中的 `BUILD-INFO.txt`。

## Windows：使用官方托盘

1. 安装 [官方 Windows x64 客户端](https://tailscale.com/download/windows)，退出托盘，并备份安装目录中的两个同名 exe。保留官方 `tailscale-ipn.exe`、`wintun.dll` 等文件。
2. 下载两个 exe，或解压 Windows zip。在存放两个 exe 的目录打开**管理员 PowerShell**，执行：

```powershell
$ts = Join-Path $env:ProgramFiles 'Tailscale'
Stop-Service Tailscale
Copy-Item .\tailscale.exe, .\tailscaled.exe -Destination $ts -Force
```

3. 以管理员身份创建或编辑 `%ProgramData%\Tailscale\tailscaled-env.txt`，通常是 `C:\ProgramData\Tailscale\tailscaled-env.txt`。保留其他配置，加入或修改：

```ini
TS_UPSTREAM_SOCKS5=127.0.0.1:1080
```

4. 将文件保存为 **UTF-8 无 BOM**，然后启动服务，重新打开官方托盘登录：

```powershell
Start-Service Tailscale
& "$ts\tailscale.exe" status
```

以后修改代理配置后执行 `Restart-Service Tailscale`。官方安装器升级或修复可能覆盖替换文件，届时需重新替换。

## Linux

先用 `uname -m` 查看架构：`x86_64` 选 `amd64`，`aarch64` 选 `arm64`。以 amd64 为例：

```bash
tar -xzf mytailscale-v0.1.4-linux-amd64.tar.gz
cd mytailscale-v0.1.4-linux-amd64
```

包内包含 `tailscale`、`tailscaled`、systemd 服务模板及说明文件。

- **已有官方安装**：优先保留现有服务。用 `command -v tailscale` 和 `systemctl cat tailscaled` 确认 CLI、服务 `ExecStart` 的实际路径；停止服务，备份并替换对应二进制，保留现有状态、服务和环境配置。
- **全新安装**：使用包内 `systemd/tailscaled.service`、`systemd/tailscaled.defaults` 安装 systemd 服务。默认安装路径为 `/usr/bin/tailscale`、`/usr/sbin/tailscaled`，环境文件为 `/etc/default/tailscaled`；详细命令见 [Linux 安装说明](docs/linux-install.md) 或包内 `INSTALL.md`。

服务安装完成后，用 systemd 设置代理：

```bash
sudo systemctl edit tailscaled
```

在编辑器中写入：

```ini
[Service]
Environment="TS_UPSTREAM_SOCKS5=127.0.0.1:1080"
```

然后执行：

```bash
sudo systemctl daemon-reload
sudo systemctl restart tailscaled
sudo tailscale up
tailscale status
```

使用包内模板时，也可把 `TS_UPSTREAM_SOCKS5=127.0.0.1:1080` 加到 `/etc/default/tailscaled`，保留原有 `PORT`、`FLAGS` 等内容。两种配置方式选一种；已有同名变量时修改原位置，避免重复配置。

普通 Linux 不会读取 Windows 风格的 `tailscaled-env.txt`；在终端执行 `export` 也不会改变已运行的 systemd 服务环境。

## 代理地址与认证

`TS_UPSTREAM_SOCKS5` 必须是**数字 IP:端口**，例如 `127.0.0.1:1080`、`[::1]:1080`；不要加 `socks5://`，也不要填 `localhost` 或域名。

需要用户名密码时，创建 UTF-8 无 BOM 的 JSON 文件：

```json
{"username":"your-user","password":"your-password"}
```

把 `TS_UPSTREAM_SOCKS5_AUTH_FILE` 设置为该文件的**绝对路径**。Windows 环境文件示例：

```ini
TS_UPSTREAM_SOCKS5_AUTH_FILE=C:\ProgramData\Tailscale\socks5-auth.json
```

Linux systemd override 示例（放在同一个 `[Service]` 下）：

```ini
Environment="TS_UPSTREAM_SOCKS5_AUTH_FILE=/etc/tailscale/socks5-auth.json"
```

限制认证文件权限，只允许服务账户和管理员读取；修改后重启服务。认证字段、文件权限及协议细节见 [上游 SOCKS5 说明](docs/upstream-socks5.md)。

## 使用范围

- UDP 功能需要代理支持 **UDP ASSOCIATE**，目前仅支持 IPv4 目的地址；能否直连对端还取决于代理、NAT 和对端网络。
- 代理覆盖上述 daemon 数据路径；独立 DNS 解析器、单独执行的 `tailscale netcheck` 和本地 peer-relay 服务不在覆盖范围内。这不是系统全局代理。
- 覆盖范围内的连接失败后不会自动直连目标。停用时删除或清空 `TS_UPSTREAM_SOCKS5`，再重启服务。
- 原生 `HTTP_PROXY` / `HTTPS_PROXY` 仍可用于 HTTP 代理，但不提供 SOCKS5 UDP 转发；启用本分支配置时，上述路径优先使用 `TS_UPSTREAM_SOCKS5`。

## 上游与贡献

本项目基于 [Tailscale 开源代码](https://github.com/tailscale/tailscale)，遵循 [LICENSE](LICENSE)。构建可使用仓库中的 `build_dist.sh`；贡献请遵循 [提交规范](docs/commit-messages.md)，并添加 `Signed-off-by`。

WireGuard 是 Jason A. Donenfeld 的注册商标。
