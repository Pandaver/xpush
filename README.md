<p align="center"><img src="server/internal/server/adminui/logo.svg" width="96" alt="XPush"></p>

<h1 align="center">XPush</h1>

<p align="center">自建的低功耗 Android 推送：手机不装 App，消息以目标应用的名义弹出通知。</p>

<p align="center">
  <a href="https://github.com/Pandaver/xpush/actions/workflows/ci.yml"><img src="https://github.com/Pandaver/xpush/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/Pandaver/xpush/releases"><img src="https://img.shields.io/github/v/release/Pandaver/xpush" alt="Release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Pandaver/xpush" alt="License"></a>
</p>

> **English:** XPush is a self-hosted, battery-friendly push service for rooted Android phones. A KernelSU module keeps one WebSocket connection to your server and posts incoming messages as native notifications **on behalf of the target app**, opening the app's own page on tap. The server is a single Docker container; it works with just a public IP (self-signed TLS with public-key pinning) or behind nginx with a real certificate. Docs are in Chinese.

手机上只装一个 KernelSU 模块。服务器发来的消息会以**目标应用的名义**显示为系统通知（例如显示成微信、B 站的通知），点击直接打开应用里对应的页面。适合把 CI 结果、服务器告警、脚本通知推到自己手机上，又不想依赖第三方推送通道。

- **省电优先**：一条 WebSocket 长连接，服务器从不主动发包；手机按网络自适应心跳（Wi-Fi 下最长 60 分钟），并尽量搭在系统本来就有的射频唤醒上发送，空闲时没有任何周期性定时器。
- **像原生通知一样**：通知记在目标应用名下，状态栏显示应用图标，点击按 `link` 打开应用内页面；同一 `collapse_id` 的新通知替换旧通知，也可以撤回。
- **可靠送达**：消息先入库再下发，手机累计确认；断网期间的消息联网后按顺序补发，不重复；后台能看到每条消息的送达状态和延迟。
- **好部署**：一个 Docker 容器。只有公网 IP 也能用：自动生成自签证书，手机按公钥指纹校验服务器；有域名的也可以放在 nginx 后面，两种入口还能同时存在。
- **不用手抄配置**：后台添加设备时生成一次性安装包链接，手机扫码下载、在 KernelSU 管理器里安装即可，服务器地址、令牌和证书指纹都已写好。

<p align="center">
  <img src="docs/images/admin-overview.png" width="49%" alt="管理后台概览">
  <img src="docs/images/admin-add-device.png" width="49%" alt="添加设备">
</p>

## 要求

| | |
|---|---|
| 手机 | arm64，Android 14 及以上，已 root 并装有 [KernelSU](https://kernelsu.org/) 或 KernelSU-Next（暂不支持 Magisk） |
| 服务器 | Linux，Docker 与 Compose 插件，amd64 或 arm64；有公网 IP 或域名，手机能访问到所用端口 |

> 模块需要 root 权限，并以目标应用的身份发通知。请只在自己的设备上使用。

## 工作原理

```
脚本 / CI / 监控 ──HTTPS──▶ 服务端（Docker，SQLite）
  POST /api/send                 │
                                 │ 一条 wss 长连接（手机主动连接和心跳）
                                 ▼
                   手机：KernelSU 模块 xpush
                     xpushd    Rust 守护进程：连接、心跳、收消息、确认
                     notifier  以目标应用的 uid 发出通知
                     WebUI     状态、配置、日志（在 KernelSU 管理器里打开）
```

## 快速开始（只有公网 IP）

在服务器上：

```sh
mkdir -p /opt/xpush && cd /opt/xpush
curl -fsSLO https://raw.githubusercontent.com/Pandaver/xpush/main/deploy/docker-compose.yml
sudo install -d -o 65532 -g 65532 -m 0700 data
docker compose up -d
docker compose logs xpush | grep -E "listening|setup_token"   # 公钥指纹、证书指纹、初始化口令
```

默认对外端口是 **8443**，记得在云服务器的安全组和防火墙里放行 TCP 8443。要换端口，在同目录建 `.env` 写 `XPUSH_LISTEN=443`，再 `docker compose up -d`。

然后：

1. **30 分钟内**用浏览器打开 `https://<服务器IP>:8443/`。证书是服务器自己生成的，浏览器会提示不安全，选择继续访问（可以对照日志里的 `cert_sha256` 和浏览器显示的证书指纹）。填入日志里的**初始化口令**，设置管理员密码。口令防止别人在你之前抢先设置；错过 30 分钟就 `docker compose restart xpush`，会生成新口令。
2. 在“设备”页添加设备，用手机扫码下载安装包。请用 Chrome、Firefox 等浏览器打开，微信等应用的内置浏览器可能无法从自签证书的网站下载。
3. KernelSU 管理器 → 模块 → 从本地安装，选这个 ZIP，重启手机。
4. 在“令牌”页为调用方创建 API 令牌，在“发送”页发一条试试。

> 服务器的公钥指纹写在每台手机的配置里。`data/tls.key` 丢失或更换后，所有直连的手机都要重新安装安装包。请把整个 `data/` 目录纳入备份。

镜像里自带与之配套的模块包，后台直接就能生成安装包；模块包也可以从 [Releases](https://github.com/Pandaver/xpush/releases) 下载后手动配置。

## 发送推送

```sh
curl https://<服务器IP>:8443/api/send \
  -k --pinnedpubkey 'sha256//<服务器公钥指纹>' \
  -H 'Authorization: Bearer <API_TOKEN>' -H 'Content-Type: application/json' \
  -d '{"to":"tv.danmaku.bili","title":"标题","body":"正文","link":"bilibili://video/170001"}'
```

- `to` 是以哪个应用的名义显示（包名），目标应用要开着通知权限。
- 自签证书没有 CA 可校验：`-k` 跳过 CA 校验，`--pinnedpubkey` 让 curl 只认这台服务器的公钥。两者一起用，不要只用 `-k`。指纹在后台概览页可以复制，也可以运行 `docker compose exec xpush xpush-server show-pin`。走域名（正式证书）时这两个参数都不需要。
- 还支持表单格式、图标、通知渠道、合并与撤回、有效期等，见 [使用说明](docs/usage.md)。

## 有域名：放在 nginx 后面

nginx 持正式证书对外，反代到容器的 `https://127.0.0.1:18900`。在 Compose 目录的 `.env` 里写：

```sh
XPUSH_LISTEN=127.0.0.1:18900
XPUSH_MODE=proxy
```

nginx 的长连接超时**必须**调大到 7200 秒，否则手机只能频繁心跳，耗电成倍增加。完整配置见 [nginx 反代](docs/nginx.md)。

**安装包跟着访问地址走。** 生成安装包时，服务端会用你打开后台的那个地址实际握手一次：看到的是公共证书，包里就不写公钥指纹，手机按 CA 校验；看到的是自签证书，就写入指纹走直连。所以一台服务器可以同时开放 IP 直连端口和域名两个入口，从哪个地址打开后台，生成的安装包就连哪个地址。

## 文档

- [使用说明](docs/usage.md)：发推送、管理后台、手机端
- [服务端部署与运维](server/README.md)：配置项、证书、升级、备份、HTTP API
- [nginx 反代](docs/nginx.md)
- [设计文档](docs/design.md)：协议、心跳算法、耗电设计
- [更新记录](CHANGELOG.md)

## 常见问题

**为什么需要 root？** 以其他应用的名义发通知、在系统休眠时保持连接和精确唤醒，都需要 root 权限。XPush 不装 APK，全部由模块里的守护进程完成。

**耗电怎么样？** 空闲时守护进程完全阻塞，只有一个可唤醒深睡的兜底定时器。心跳间隔按网络自动学习，能搭在系统本来就有的射频唤醒上发送时就不单独唤醒。设计细节见 [设计文档](docs/design.md)。

**消息内容会保存在服务器上吗？** 手机确认送达后，服务器立即删除消息正文，统计只保留时间、结果和目标包名。没送达的消息按 `ttl`（默认 7 天）过期删除。

**收不到通知？** 先在手机的 KernelSU 管理器 → 模块 → XPush → WebUI 看连接状态和日志；再看后台“最近推送”里的失败原因，最常见的是目标应用关了通知权限（`notifications_disabled`）。

## 从源码构建

| 组件 | 目录 | 构建 |
|---|---|---|
| 服务端 | `server/` | `docker compose -f server/docker-compose.yml up -d --build` |
| 守护进程 xpushd | `daemon/` | `pwsh tools/build-daemon.ps1`（Docker 内 NDK 交叉编译） |
| notifier | `notifier/` | `pwsh tools/build-notifier.ps1`（需要 JDK 17+ 和 Android SDK） |
| 模块包 | `module/` | `pwsh tools/package-module.ps1` → `dist/xpush-<版本>.zip` |

打 `v*` 标签后，GitHub Actions 会构建模块包发布到 Releases，并把 amd64/arm64 镜像推送到 `ghcr.io/pandaver/xpush`。

## 许可证

[MIT](LICENSE)
