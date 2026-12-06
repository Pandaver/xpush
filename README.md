<p align="center"><img src="server/internal/server/adminui/logo.svg" width="96" alt="XPush"></p>

<h1 align="center">XPush</h1>

<p align="center">自建的低功耗 Android 推送：手机不装 App，消息以目标应用的名义弹出通知。</p>

<p align="center">
  <a href="https://github.com/Pandaver/xpush/actions/workflows/ci.yml"><img src="https://github.com/Pandaver/xpush/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/Pandaver/xpush/releases"><img src="https://img.shields.io/github/v/release/Pandaver/xpush" alt="Release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Pandaver/xpush" alt="License"></a>
</p>

> **English:** XPush is a self-hosted, battery-friendly push service for rooted Android phones. A KernelSU module keeps one WebSocket connection to your server and posts incoming messages as native notifications **on behalf of the target app**, opening the app's own page on tap. The server is a single Docker container; it works with just a public IP (self-signed TLS with public-key pinning) or behind nginx with a real certificate. Docs are in Chinese.

手机上只装一个 KernelSU 模块。服务器发来的消息会以**目标应用的名义**显示为系统通知，比如显示成微信、B 站的通知，点击直接打开应用里对应的页面。适合把 CI 结果、服务器告警、脚本通知推到自己手机上，又不想依赖第三方推送通道。

XPush 的第一目标是**省电**：常驻后台的推送服务，耗电几乎全花在“把手机的蜂窝射频叫醒”上，所以整套设计都围绕一件事——空闲时不额外唤醒射频和 CPU，必须唤醒时尽量搭别人的车。

<p align="center">
  <img src="docs/images/admin-overview.png" width="49%" alt="管理后台概览">
  <img src="docs/images/admin-add-device.png" width="49%" alt="添加设备">
</p>

## 省电设计

### 服务器永远不主动说话

手机和服务器之间只有一条 WebSocket 长连接，由手机发起。服务器只在两种情况下发包：下发消息，或回应手机的请求。没有服务器心跳、没有探测帧，TCP keepalive 也关掉了。这样手机射频只会因为“真有消息”或“手机自己要发心跳”而醒来。

### 心跳间隔按网络自己学

长连接要靠心跳防止运营商或路由器的 NAT 把连接回收。间隔太短费电，太长连接会被悄悄断掉，而不同网络的 NAT 超时差别很大。XPush 为每个网络单独学习：

- 蜂窝网络算一个，Wi-Fi 按网关 MAC 区分，每个网络各记一套间隔，切回来时直接沿用，不用重新学。
- 从 4 分钟起步，连续成功 3 次就试探更长的间隔，上限蜂窝 28 分钟、Wi-Fi 60 分钟。
- 试探失败就退回并锁定 24 小时；连续两次出现“心跳失败但立刻能重连”这种 NAT 超时的迹象，才把间隔调短。网络本身断了不算，不会误伤学到的间隔。

### 搭车发心跳

熄屏后系统和其他应用仍会不时用网，实测小米 14 熄屏时网卡每 30–60 秒就会被唤醒一次。射频一旦醒来，接下来十几秒的“尾巴”无论发不发数据都在耗电。

xpushd 监听内核的射频活跃事件，即 netd 给蜂窝接口装的 idletimer 发出的 uevent：射频刚被别人叫醒、而距离上次收发已经超过当前间隔的 75%，就**立刻顺手发心跳**。这次心跳几乎不额外花电，还会把下一次兜底时间往后推。只有一直等不到搭车机会，才由兜底定时器单独唤醒。

### 一个闹钟管所有长等待

兜底心跳、断线重连、失败重试这类长等待，全部共用**一个** `timerfd`，时钟用 `CLOCK_BOOTTIME_ALARM`：深睡时照样计时，到点能把手机叫醒，任何时刻内核里最多只挂一个闹钟。空闲时进程完全阻塞，除了这一个闹钟，没有任何周期性定时器，也不轮询任何东西。

### 醒来就干活，干完立刻睡

- wakelock 只在真正处理事情时持有，用引用计数管理，最后一项工作结束马上释放。
- 一条独立的交接线程用 `EPOLLWAKEUP` 监听连接和闹钟，保证从内核唤醒到进程开始处理之间不会又睡过去，避免“醒了没干完，过一会儿再醒一次”。
- 断线重连按 5 秒、15 秒、1 分钟、5 分钟、15 分钟退避，网络变化时立即重试；连续失败后不再被射频事件提前叫醒，避免在没信号的地方反复折腾。

### 其他细节

- 通知进程常驻，最多保留 4 个目标应用，避免每条消息都启动一次 Java 进程：首条约 1–1.5 秒，之后送达约 0.3 秒。
- TLS 会话复用，重连时少一次完整握手；`TCP_USER_TIMEOUT` 20 秒，坏连接尽快发现，不靠 keepalive 探测。
- 运行状态只放内存，只有确认号和心跳学习结果变化时才写盘，没有周期性日志或状态文件写入。
- 连接跟随系统默认网络：Wi‑Fi 恢复后，即使系统还保留着蜂窝数据连接，连接也会迁回 Wi‑Fi，不会继续在蜂窝上发心跳。
- 开着 Clash 等 VPN 时，连接绕过 VPN 直接走 Wi‑Fi 或移动网络，搭车心跳照常生效，Clash 切换节点也不影响连接。

更多细节见 [设计文档](docs/design.md) 和 [xpushd 唤醒点一览](daemon/README.md#唤醒点一览)。

## 理论耗电

下面是按公开测量数据做的**理论估算**，用来说明各项设计的量级，不是实测结果。

**假设**

| 项目 | 取值 |
|---|---|
| 电池 | 4600 mAh、3.87 V，约 17.8 Wh，即约 64 kJ |
| 蜂窝射频单独唤醒一次 | 约 12.6 J：唤醒约 0.26 秒、约 1.2 W，加上约 11.6 秒的尾巴、约 1.06 W。取自 LTE 实测文献[^lte] |
| 搭车发一次心跳 | 不到 0.5 J：射频已经醒着，只多发几百字节 |
| Wi-Fi 发一次心跳 | 不到 1 J：Wi-Fi 省电模式下没有蜂窝那样的长尾巴 |

**熄屏一整天，只算保持连接的心跳**

| 场景 | 每天心跳 | 每天耗电 | 占电池 |
|---|---|---|---|
| 对照：蜂窝固定 4 分钟心跳，每次单独唤醒 | 360 次 | 约 4.5 kJ | 约 7% |
| 蜂窝 28 分钟心跳，每次单独唤醒 | 约 51 次 | 约 650 J | 约 1% |
| **XPush，蜂窝 28 分钟，八成搭车** | 约 51 次 | 约 150 J | **约 0.25%** |
| **XPush，Wi-Fi 60 分钟** | 24 次 | 不到 25 J | **不到 0.05%** |

“八成搭车”对应设计的验收目标：一天里兜底心跳占全部心跳不到 20%。射频被别的应用唤醒得越频繁，搭车比例越高，耗电越接近零。

**消息本身**：每条消息如果赶上射频正在休眠，也要一次唤醒，约 12.6 J，再加通知进程约 0.3 秒的处理。一天 20 条约 250 J，约占电池 0.4%。这部分是任何推送方案都要付的成本，XPush 能做的是不在消息之外再多花电。

5G 非独立组网要同时维持 4G 和 5G，射频功率和尾巴通常更长，以上数字会按比例变大，但各场景之间的倍数关系不变。实际效果可以在手机 WebUI 里看：每个网络当前学到的间隔、搭车、兜底和试探心跳各发了多少次、兜底占比；后台的设备接口也给出 24 小时心跳次数和平均间隔。

[^lte]: Junxian Huang et al., *A Close Examination of Performance and Power Characteristics of 4G LTE Networks*, MobiSys 2012.

## 其他特点

- **像原生通知一样**：通知记在目标应用名下，状态栏显示应用图标，点击按 `link` 打开应用内页面；同一 `collapse_id` 的新通知替换旧通知；发出的通知可以按返回的 id 撤回，还没送到手机的直接作废，不会再唤醒手机。
- **可靠送达**：消息先入库再下发，手机累计确认；断网期间的消息联网后按顺序补发，不重复；后台能看到每条消息的送达状态和延迟。
- **好部署**：一个 Docker 容器，只有公网 IP 也能用：自动生成自签证书，手机按公钥指纹校验服务器。有域名的也可以放在 nginx 后面，两种入口还能同时存在。
- **扫码安装**：后台添加设备时生成一次性安装包链接，手机扫码下载、在 KernelSU 管理器里安装即可，服务器地址、令牌和证书指纹都已写好。用域名入口时，以后在管理器里就能检查和安装模块更新。

## 要求

| | |
|---|---|
| 手机 | arm64，Android 12 及以上，已 root |
| root 方案 | KernelSU 及其分支 KernelSU-Next、SukiSU-Ultra、MKSU；APatch、FolkPatch；Magisk 20.4 及以上，含 Magisk Alpha、Kitsune Mask |
| 服务器 | Linux，Docker 与 Compose 插件，amd64 或 arm64；有公网 IP 或域名，手机能访问到所用端口 |

> 模块需要 root 权限，并以目标应用的身份发通知。请只在自己的设备上使用。

## 兼容性

| | 已实测 | 按资料适配，等待反馈 |
|---|---|---|
| root 方案 | KernelSU-Next | KernelSU、SukiSU-Ultra、MKSU、APatch、FolkPatch、Magisk、Magisk Alpha、Kitsune Mask |
| 系统 | 小米 HyperOS 3，Android 16；原生 Android 13、15 模拟器 | Pixel、LineageOS 等原生系统；ColorOS、OxygenOS、OneUI、OriginOS |
| 蜂窝网卡 | 高通 | 联发科、Exynos、Tensor、展锐；IPv6 网络下的 464XLAT |

- **Magisk** 不支持模块网页。状态和配置页面可以用 [KsuWebUIStandalone](https://github.com/5ec1cff/KsuWebUIStandalone)、[MMRL](https://github.com/MMRLApp/MMRL) 或 WebUI X 打开；Magisk 28 及以上也可以用管理器里模块的“执行”按钮查看状态。
- **ColorOS、OneUI、OriginOS** 的后台冻结比较激进。XPush 的守护进程以 root 运行，不受影响；通知进程以目标应用的身份运行，在这些系统上还没有实测。
- 原生 Android 13、15 模拟器上验证过：连接与公钥固定、推送送达、两种射频事件标签的识别、状态栏小图标。

**帮忙反馈**：在手机的模块网页里打开 状态 → 运行信息 → 复制诊断信息，到 [设备兼容反馈](https://github.com/Pandaver/xpush/issues/new?template=device-report.yml) 提交。能正常工作的结果同样有用。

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

## 快速开始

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

1. **30 分钟内**用浏览器打开 `https://<服务器IP>:8443/`。证书是服务器自己生成的，浏览器会提示不安全，选择继续访问。可以对照日志里的 `cert_sha256` 和浏览器显示的证书指纹，确认没有连错。填入日志里的**初始化口令**，设置管理员密码。口令防止别人在你之前抢先设置；错过 30 分钟就 `docker compose restart xpush`，会生成新口令。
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

- `to` 是目标应用的包名，通知以它的名义显示；目标应用要开着通知权限。
- 自签证书没有 CA 可校验：`-k` 跳过 CA 校验，`--pinnedpubkey` 让 curl 只认这台服务器的公钥。两者一起用，不要只用 `-k`。指纹在后台概览页可以复制，也可以运行 `docker compose exec xpush xpush-server show-pin`。经 nginx 用正式证书访问时不需要这两个参数。
- 还支持表单格式、图标、通知渠道、合并与撤回、有效期等，见 [使用说明](docs/usage.md)。

## nginx 反代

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

**消息内容会保存在服务器上吗？** 手机确认送达后，服务器立即删除消息正文，统计只保留时间、结果和目标包名。没送达的消息超过 `ttl` 后删除，默认 7 天。

**开着 Clash 等 VPN 有影响吗？** 没有。xpushd 用 root 权限绕过 VPN 直连服务器，域名也在实际网络上解析，不用在 Clash 里加直连规则。服务器只能通过 VPN 访问时，比如经 Tailscale 连家里的服务器，直连失败后会自动改走 VPN。

**收不到通知？** 先在手机的 KernelSU 管理器 → 模块 → XPush → WebUI 看连接状态和日志；再看后台“记录”页里的失败原因，可以按状态筛出失败的推送，最常见的是 `notifications_disabled`，即目标应用关了通知权限。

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
