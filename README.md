# XPush

自建的低功耗 Android 推送。手机上不装任何 App，只装一个 KernelSU 模块；服务器发来的消息以**目标应用的名义**显示为系统通知，点击直接打开目标应用里对应的页面。

- **省电优先**：一条 WebSocket 长连接，服务器从不主动发包；手机端按网络自适应心跳（Wi-Fi 下最长 60 分钟），并尽量搭在系统本来就有的射频唤醒上发送，空闲时没有任何周期性定时器。
- **像原生通知一样**：通知记在目标应用名下，状态栏显示应用图标，点击按 `link` 打开应用内页面。
- **可靠送达**：消息先入库再下发，手机累计确认；断网期间的消息联网后按顺序补发，不重复。
- **好部署**：一个 Docker 容器。只有公网 IP 也能用：默认 HTTPS 自签证书，手机按公钥指纹校验服务器；有域名的也可以放在 nginx 后面。
- **管理后台**：设备和 API 凭据管理、图标、送达统计、测试推送；添加设备时生成一次性安装包链接，手机扫码下载、在管理器里安装即可，不用手抄配置。

## 要求

| | |
|---|---|
| 手机 | arm64，Android 14 及以上，已 root 并装有 [KernelSU](https://kernelsu.org/) 或 KernelSU-Next |
| 服务器 | Linux，Docker 与 Compose 插件，amd64 或 arm64；有公网 IP（或域名），手机能访问到所用端口 |

> 模块会以目标应用的身份发通知，需要 root 权限。请只在自己的设备上使用。

## 工作原理

```
调用方 ──HTTPS──▶ 服务端（Docker，SQLite）
  POST /api/send            │
                            │ wss 长连接（手机主动连接和心跳）
                            ▼
              手机：KernelSU 模块 xpush
                xpushd    Rust 守护进程：连接、心跳、收消息、确认
                notifier  以目标应用的 uid 发出通知
                WebUI     状态、配置、日志（在 KernelSU 管理器里打开）
```

## 快速开始（公网 IP 直连）

在服务器上：

```sh
mkdir -p /opt/xpush && cd /opt/xpush
curl -fsSLO https://raw.githubusercontent.com/Pandaver/xpush/main/deploy/docker-compose.yml
sudo install -d -o 65532 -g 65532 -m 0700 data
docker compose up -d
docker compose logs xpush | grep -E "listening|setup_token"   # 监听地址、公钥指纹、初始化口令
```

默认对外端口是 **8443**（在云服务器的安全组 / 防火墙里放行 TCP 8443）。要换端口，在同目录建 `.env` 写 `XPUSH_LISTEN=443`，再 `docker compose up -d`。

> 服务器的公钥指纹会写进手机配置，`data/tls.key` 一旦丢失或更换，所有手机都要重新安装安装包。请把整个 `data/` 目录纳入备份。

然后：

1. **30 分钟内**用浏览器打开 `https://<服务器IP>:8443/`。证书是服务器自己生成的，浏览器会提示“不安全”，选择继续访问即可（可以对照日志里的 `cert_sha256` 和浏览器显示的证书指纹）。填入日志里的**初始化口令**并设置管理员密码。初始化口令防止别人在你之前抢先设置密码；错过 30 分钟就 `docker compose restart xpush`，会生成新口令。
2. 在“设备”页添加设备，用手机扫码或打开链接，下载安装包。
3. 在 KernelSU 管理器 → 模块 → 从本地安装，选这个 ZIP，重启手机。安装包里已经写好服务器地址、设备令牌和服务器公钥指纹。请用 Chrome、Firefox 等浏览器打开下载链接，微信等应用的内置浏览器可能无法从自签证书的网站下载文件。
4. 在“Token”页为调用方创建 API 凭据，在“测试推送”页发一条试试。

镜像里自带与之配套的模块包，所以后台直接就能生成安装包；模块包也可以从 [Releases](https://github.com/Pandaver/xpush/releases) 下载。

## 发送推送

```sh
curl https://<服务器IP>:8443/api/send \
  -k --pinnedpubkey 'sha256//<服务器公钥指纹>' \
  -H 'Authorization: Bearer <API_TOKEN>' -H 'Content-Type: application/json' \
  -d '{"to":"tv.danmaku.bili","title":"标题","body":"正文","link":"bilibili://video/170001"}'
```

- `to` 是以哪个应用的名义显示（包名），目标应用必须开着通知权限。
- 自签证书没有 CA 可校验：`-k` 跳过 CA 校验，`--pinnedpubkey` 让 curl 只认这台服务器的公钥，两者要一起用，不要只用 `-k`。指纹在后台概览页、启动日志里，也可以运行 `docker compose exec xpush xpush-server show-pin`。

字段、撤回、图标上传、送达统计见 [使用说明](docs/usage.md)。

## 有域名：放在 nginx 后面

用 nginx 持正式证书对外，反代到容器的 `https://127.0.0.1:18900`。在 Compose 目录的 `.env` 里写：

```sh
XPUSH_LISTEN=127.0.0.1:18900
XPUSH_MODE=proxy
```

从域名打开后台生成的安装包不带公钥指纹，手机按公共 CA 校验 nginx 的证书；同一台服务器若同时开放了直连端口，从 IP 地址打开后台生成的包则走直连。nginx 的长连接超时**必须**调大，详见 [nginx 配置](docs/nginx.md)。

## 文档

- [使用说明](docs/usage.md)：发推送、管理后台、手机端
- [服务端部署与运维](server/README.md)：配置项、证书、升级、备份、HTTP API
- [nginx 反代](docs/nginx.md)
- [设计文档](docs/design.md)：协议、心跳算法、耗电设计
- [更新记录](CHANGELOG.md)

## 从源码构建

| 组件 | 目录 | 构建 |
|---|---|---|
| 服务端 | `server/` | `docker compose -f server/docker-compose.yml up -d --build` |
| 守护进程 xpushd | `daemon/` | `pwsh tools/build-daemon.ps1`（Docker 内 NDK 交叉编译） |
| notifier | `notifier/` | `pwsh tools/build-notifier.ps1`（需要 JDK 和 Android SDK） |
| 模块包 | `module/` | `pwsh tools/package-module.ps1` → `dist/xpush-<版本>.zip` |

## 许可证

[MIT](LICENSE)
