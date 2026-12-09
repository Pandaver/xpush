<p align="center"><img src="server/internal/server/adminui/logo.svg" width="96" alt="XPush"></p>

<h1 align="center">XPush</h1>

<p align="center">自建的低功耗 Android 推送：手机不装 App，消息以目标应用的名义弹出通知。</p>

<p align="center">
  <a href="https://github.com/Pandaver/xpush/actions/workflows/ci.yml"><img src="https://github.com/Pandaver/xpush/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/Pandaver/xpush/releases"><img src="https://img.shields.io/github/v/release/Pandaver/xpush" alt="Release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Pandaver/xpush" alt="License"></a>
</p>

<p align="center"><sub>Self-hosted, battery-friendly push for rooted Android: messages pop up as native notifications on behalf of the target app. Docs are in Chinese.</sub></p>

<p align="center">
  <a href="#特点">特点</a> ·
  <a href="#工作原理">工作原理</a> ·
  <a href="#省电设计">省电设计</a> ·
  <a href="#要求与兼容性">要求与兼容性</a> ·
  <a href="#快速开始">快速开始</a> ·
  <a href="#发送推送">发送推送</a> ·
  <a href="#常见问题">常见问题</a> ·
  <a href="#文档">文档</a>
</p>

手机上只装一个 root 模块，KernelSU、APatch 和 Magisk 都能用。服务器发来的消息会以**目标应用的名义**显示为系统通知，比如显示成微信、B 站的通知，点击直接打开应用里对应的页面。适合把 CI 结果、服务器告警、脚本通知推到自己手机上，又不想依赖第三方推送通道。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/notify-dark.png">
    <img src="docs/images/notify-light.png" width="34%" alt="锁屏上以各应用名义显示的通知">
  </picture>
  &nbsp;
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/webui-dark.png">
    <img src="docs/images/webui-light.png" width="34%" alt="手机上的模块网页">
  </picture>
</p>

## 特点

- **省电**：服务器从不主动唤醒手机，心跳间隔按网络自己学，并尽量搭其他应用唤醒射频的便车，见[省电设计](#省电设计)。
- **像原生通知一样**：通知记在目标应用名下，状态栏显示应用图标，点击按 `link` 打开应用内页面；同一 `collapse_id` 的新通知替换旧通知；发出的通知可以按返回的 id 撤回，还没送到手机的直接作废，不会再唤醒手机。
- **可靠送达**：消息先入库再下发，手机累计确认；断网期间的消息联网后按顺序补发，不重复；后台能看到每条消息的送达状态和延迟。
- **好部署**：一个 Docker 容器，只有公网 IP 也能用：自动生成自签证书，手机按公钥指纹校验服务器。有域名的也可以放在 nginx 后面，两种入口还能同时存在。
- **扫码安装**：后台添加设备时生成 30 分钟有效的安装包链接，手机扫码下载、在 root 管理器里安装即可。服务器地址和令牌都已写好，直连时还带着公钥指纹。用域名入口时，以后在管理器里就能检查和安装模块更新。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/admin-overview-dark.png">
    <img src="docs/images/admin-overview-light.png" width="90%" alt="管理后台概览">
  </picture>
</p>

## 工作原理

```
脚本 / CI / 监控 ──HTTPS──▶ 服务端：Docker，SQLite
  POST /api/send                 │
                                 │ 一条 wss 长连接，由手机发起并负责心跳
                                 ▼
                   手机：root 模块 xpush
                     xpushd    Rust 守护进程：连接、心跳、收消息、确认
                     notifier  以目标应用的 uid 发出通知
                     WebUI     状态、配置、日志，在 root 管理器里打开
```

## 省电设计

常驻后台的推送服务，耗电几乎全花在“把手机的蜂窝射频叫醒”上：射频单独醒来一次，连同发完数据后十几秒的“尾巴”，约 12 J。所以整套设计都围绕一件事：空闲时不额外唤醒射频和 CPU，必须唤醒时尽量搭别人的车。

- **服务器永远不主动说话**：服务器只在下发消息或回应手机时发包，没有服务器心跳、探测帧和 TCP keepalive。射频只会因为真有消息，或者手机自己要发心跳而醒来。
- **心跳间隔按网络自己学**：蜂窝网络和每个 Wi-Fi 各学一套间隔，从 4 分钟起逐步试探，上限蜂窝 28 分钟、Wi-Fi 60 分钟，切回来时直接沿用。
- **搭车发心跳**：xpushd 监听内核的射频活跃事件，射频刚被别的应用叫醒、离上次收发又已经够久，就顺手发心跳，几乎不额外花电。
- **一个闹钟管所有长等待**：兜底心跳、断线重连、失败重试共用一个深睡中照样计时的闹钟。空闲时进程完全阻塞，没有任何周期性定时器。
- **醒来就干活，干完立刻睡**：只在处理事情时持有唤醒锁，最后一项工作结束马上释放。

**真机表现**：在小米 14 上，搭车心跳能占到全部心跳的八成左右；开机 11 小时里，xpushd 一共只持有唤醒锁 56 秒。

**耗电估算**：射频单独唤醒一次约 12.6 J，按 LTE 实测文献[^lte]折算；搭车发一次心跳估计不到 0.5 J；电池按 4600 mAh 计。只算保持连接的心跳，一天的耗电如下：

| 心跳方式 | 每天耗电 | 占电池 |
|---|---|---|
| 对照：蜂窝固定 4 分钟，每次单独唤醒 | 约 4.5 kJ | 约 7% |
| 蜂窝 28 分钟，每次单独唤醒 | 约 650 J | 约 1% |
| **XPush，蜂窝 28 分钟，八成搭车** | 约 150 J | **约 0.25%** |
| **XPush，Wi-Fi 60 分钟** | 不到 25 J | **不到 0.05%** |

这些是按单次能耗推算的估计，不是电池实测。完整的机制说明、假设和推算见[省电设计详解](docs/power.md)；手机的模块网页里能看到每个网络学到的间隔和各类心跳的次数。

[^lte]: Junxian Huang et al., *A Close Examination of Performance and Power Characteristics of 4G LTE Networks*, MobiSys 2012.

## 要求与兼容性

- **手机**：arm64，Android 12 及以上，已 root。
- **服务器**：Linux，装有 Docker 和 Compose 插件，amd64 或 arm64；有公网 IP 或域名，手机能访问到所用端口。

| | 已实测 | 按资料适配，等待反馈 |
|---|---|---|
| root 方案 | KernelSU-Next | KernelSU、SukiSU-Ultra、MKSU；APatch、FolkPatch；Magisk 20.4 及以上，含 Magisk Alpha、Kitsune Mask |
| 系统 | 小米 HyperOS 3，Android 16；原生 Android 13、15 模拟器 | Pixel、LineageOS 等原生系统；ColorOS、OxygenOS、OneUI、OriginOS |
| 蜂窝网卡 | 高通 | 联发科、Exynos、Tensor、展锐；IPv6 网络下的 464XLAT |

- **Magisk** 不支持模块网页。状态和配置页面可以用 [KsuWebUIStandalone](https://github.com/5ec1cff/KsuWebUIStandalone)、[MMRL](https://github.com/MMRLApp/MMRL) 或 WebUI X 打开；Magisk 28 及以上也可以用管理器里模块的“执行”按钮查看状态。
- **ColorOS、OneUI、OriginOS** 的后台冻结比较激进。XPush 的守护进程以 root 运行，不受影响；通知进程以目标应用的身份运行，在这些系统上还没有实测。
- 原生 Android 13、15 模拟器上验证过：连接与公钥固定、推送送达、两种射频事件标签的识别、状态栏小图标。

> 模块需要 root 权限，并以目标应用的身份发通知。请只在自己的设备上使用。

**帮忙反馈**：在手机的模块网页里打开 概览 → 运行信息 → 复制诊断信息，到 [设备兼容反馈](https://github.com/Pandaver/xpush/issues/new?template=device-report.yml) 提交。能正常工作的结果同样有用。

## 快速开始

在服务器上准备目录：

```sh
mkdir -p /opt/xpush && cd /opt/xpush
curl -fsSLO https://raw.githubusercontent.com/Pandaver/xpush/main/deploy/docker-compose.yml
sudo install -d -o 65532 -g 65532 -m 0700 data
```

启动前先选入口。手机连的是你打开后台时用的地址，从哪个地址打开后台，生成的安装包就连哪个地址。

- **只有公网 IP**：什么都不用改，服务在 **8443** 端口直连，证书由服务器自己生成，手机按公钥指纹校验。记得在云服务器的安全组和防火墙里放行 TCP 8443；要换端口，在同目录建 `.env` 写 `XPUSH_LISTEN=443`。
- **有域名、想用正式证书**：在同目录建 `.env` 写 `XPUSH_LISTEN=127.0.0.1:18900` 和 `XPUSH_MODE=proxy` 两行，再按 [nginx 反代](docs/nginx.md) 配好 nginx。`/ws` 的读超时**必须**调到 7200 秒，否则手机只能频繁心跳，耗电成倍增加。

然后启动，日志里有公钥指纹、证书指纹和初始化口令：

```sh
docker compose up -d
docker compose logs xpush | grep -E "listening|setup_token"
```

1. **设置管理员密码**：30 分钟内用浏览器打开后台，直连是 `https://<服务器IP>:8443/`，反代是 `https://<你的域名>/`，填入日志里的初始化口令。直连时浏览器会提示证书不安全，因为证书是服务器自己生成的，选择继续访问即可，可以对照日志里的 `cert_sha256` 确认没有连错。口令防止别人抢先设置；错过 30 分钟就 `docker compose restart xpush`，日志里会出现新口令。
2. **安装到手机**：在“设备”页添加设备，用手机扫码下载安装包，在 root 管理器的模块页从本地安装这个 ZIP，重启手机。直连时请用 Chrome、Firefox 等浏览器扫码，微信等应用的内置浏览器可能无法从自签证书的网站下载。
3. **发一条试试**：“设备”页显示手机在线后，在“发送”页选一个应用发条测试推送。手机上弹出以这个应用名义的通知，点开能进入应用，就装好了。

> 服务器的公钥指纹写在每台手机的配置里。`data/tls.key` 丢失或更换后，所有直连的手机都要重新安装安装包。请把整个 `data/` 目录纳入备份。

镜像里自带配套的模块包，后台直接就能生成安装包；模块包也可以从 [Releases](https://github.com/Pandaver/xpush/releases) 下载后手动配置。

## 发送推送

先在后台“接入”页为脚本创建 API 令牌，创建时保存完整值。然后：

```sh
curl https://<服务器IP>:8443/api/send \
  -k --pinnedpubkey 'sha256//<服务器公钥指纹>' \
  -H 'Authorization: Bearer <API_TOKEN>' -H 'Content-Type: application/json' \
  -d '{"to":"tv.danmaku.bili","title":"标题","body":"正文","link":"bilibili://video/170001"}'
```

- `to` 是目标应用的包名，通知以它的名义显示；目标应用要开着通知权限。
- 直连用的是自签证书：`-k` 跳过 CA 校验，`--pinnedpubkey` 让 curl 只认这台服务器的公钥，两者要一起用，不要只用 `-k`。指纹在后台概览页可以复制，也可以运行 `docker compose exec xpush xpush-server show-pin`。用 nginx 反代的，把地址换成域名，并去掉这两个参数。
- 还支持表单格式、图标、通知渠道、合并与撤回、有效期等，见[使用说明](docs/usage.md)。

## 常见问题

**为什么需要 root？** 以其他应用的名义发通知、在系统休眠时保持连接和精确唤醒，都需要 root 权限。XPush 不装 APK，全部由模块里的守护进程完成。

**消息内容会保存在服务器上吗？** 手机确认送达后，服务器立即删除消息正文，只留下时间、设备、目标包名和结果这样的推送记录，保留 7 天。没送达的消息超过 `ttl` 后删除，默认也是 7 天。

**开着 Clash 等 VPN 有影响吗？** 一般没有。xpushd 用 root 权限绕过 VPN 直连服务器，域名也在实际网络上解析，不用在 Clash 里加直连规则；搭车心跳照常生效，Clash 切换节点也不会断开连接。服务器只能通过 VPN 访问时，比如经 Tailscale 连家里的服务器，直连失败后会自动改走 VPN。要注意的是，系统设置里开了“始终开启 VPN”并屏蔽无 VPN 连接时，xpushd 仍会直连。

**收不到通知？** 先在 root 管理器里打开 XPush 的模块网页，看连接状态和日志，Magisk 的打开方式见[要求与兼容性](#要求与兼容性)；再看后台“记录”页里的失败原因，可以按状态筛出失败的推送。最常见的是 `notifications_disabled`，即目标应用关了通知权限。

## 文档

- [使用说明](docs/usage.md)：发推送、管理后台、手机端
- [服务端部署与运维](server/README.md)：配置项、证书、升级、备份、HTTP API
- [nginx 反代](docs/nginx.md)
- [省电设计详解](docs/power.md)：各项机制、耗电估算和真机表现
- [设计文档](docs/design.md)：协议和各部分的实现规格
- [xpushd 说明](daemon/README.md)：唤醒点、状态文件和调试
- [更新记录](CHANGELOG.md)

## 从源码构建

| 组件 | 目录 | 构建 |
|---|---|---|
| 服务端 | `server/` | `docker compose -f server/docker-compose.yml up -d --build` |
| 守护进程 xpushd | `daemon/` | `pwsh tools/build-daemon.ps1`，在 Docker 里用 NDK 交叉编译 |
| notifier | `notifier/` | `pwsh tools/build-notifier.ps1`，需要 JDK 17+ 和 Android SDK |
| 模块包 | `module/` | `pwsh tools/package-module.ps1` → `dist/xpush-<版本>.zip` |

打 `v*` 标签后，GitHub Actions 会构建模块包发布到 Releases，并把 amd64/arm64 镜像推送到 `ghcr.io/pandaver/xpush`。

## 许可证

[MIT](LICENSE)
