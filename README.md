<p align="center"><img src="server/internal/server/adminui/logo.svg" width="96" alt="XPush"></p>

<h1 align="center">XPush</h1>

<p align="center">让国内的 root 手机稳定收到 FCM 推送：自建服务器替手机连 Google，再经一条省电的长连接送回手机，原样交给应用。</p>

<p align="center">
  <a href="https://github.com/Pandaver/xpush/actions/workflows/ci.yml"><img src="https://github.com/Pandaver/xpush/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/Pandaver/xpush/releases"><img src="https://img.shields.io/github/v/release/Pandaver/xpush" alt="Release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Pandaver/xpush" alt="License"></a>
</p>

<p align="center"><sub>Self-hosted FCM relay and push for rooted Android: your own server holds the phone's FCM connection and relays pushes over one battery-friendly link. Docs are in Chinese.</sub></p>

<p align="center">
  <a href="#fcm-接管">FCM 接管</a> ·
  <a href="#自建推送">自建推送</a> ·
  <a href="#工作原理">工作原理</a> ·
  <a href="#省电设计">省电设计</a> ·
  <a href="#要求与兼容性">要求与兼容性</a> ·
  <a href="#快速开始">快速开始</a> ·
  <a href="#常见问题">常见问题</a> ·
  <a href="#文档">文档</a>
</p>

在国内，手机上的 Google 服务连不上 Google 的推送服务器，Gmail、两步验证器、各种海外应用的通知要么收不到，要么一开 VPN 就一起涌进来。一直挂着 VPN 收推送，费电又不稳定。

XPush 把手机的这条 FCM 连接搬到你自己的海外服务器上：服务器以手机的身份收 FCM，经 XPush 的长连接转给手机，手机上的 root 模块再把消息原样交给目标应用。手机不用挂 VPN，也不用装任何 App。

同一套服务也能当自建推送用：脚本、CI、监控告警发一个 HTTP 请求，手机上就以你指定应用的名义弹出通知。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/fcm-panel-dark.png">
    <img src="docs/images/fcm-panel-light.png" width="34%" alt="手机模块网页的 FCM 接管面板">
  </picture>
  &nbsp;
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/notify-dark.png">
    <img src="docs/images/notify-light.png" width="34%" alt="锁屏上以各应用名义显示的通知">
  </picture>
</p>

## FCM 接管

- **不用挂 VPN**：手机只连你自己的服务器，Google 那头由服务器去连。服务器网络稳定，推送不再时有时无。
- **应用照常收**：交给应用的就是系统原本会收到的 FCM 广播，应用自己的推送逻辑照常处理。带通知内容的推送直接以应用的名义显示，应用被后台冻结也照样弹出；要应用自己处理的消息，模块先把它解冻再交过去。
- **更省电**：高优先级的推送立即送到；普通优先级的不单独唤醒手机，等下一次心跳一起送，和 Android 在休眠时的做法一样。接管期间还会挡住 GMS 自己的推送连接，省掉它在国内整天连了又断的耗电，也不会再把服务器的连接挤掉。
- **按应用设置**：每个应用三档：不转发、按优先级、全部立即。哪个应用的通知总是来得慢，就切到全部立即；不想收的直接不转发。
- **Google 自己的推送也能转**：查找设备、登录确认这类发给 Google 服务自己的推送，也由服务器代收后交给它。Google 服务收到后还要联网取具体内容，需要时在手机上开一下 VPN 即可。
- **凭据在你自己手里**：接管只能在手机上开启，开启前会说明服务器能看到哪些内容。手机的 Google 设备凭据用你自己设的密钥加密，存在你自己的服务器上。后台和手机上都能随时暂停接管或清除凭据。服务器连不上 Google 时会自动放开 GMS，让它自己收，不会把推送弄丢。

**效果最好的**是推送里自带内容的应用，比如 Gmail、两步验证器和各种海外服务的提醒。有些应用的推送只是一个“有新消息”的信号，内容要应用自己联网去取，比如 WhatsApp、Telegram。这类应用在国内还得自己能连上它的服务器，XPush 只能保证信号准时送到。

**开启只要三步**：

1. 服务器的 `.env` 里加一行 `XPUSH_FCM_KEY=<openssl rand -hex 32 生成的密钥>`，重启服务。
2. 在手机的 root 管理器里打开 XPush 的模块网页，点首页的“FCM 接管”卡片，再点“开启接管”。
3. 之后在后台的设备详情里查看每个应用代收了多少，按需调整转发方式。

服务器必须能直接连上 `mtalk.google.com` 的 5228 端口，国内的服务器不行，要用海外的 VPS。手机要装有 Google 服务并登录 Google 账号。详细说明见[使用说明](docs/usage.md#fcm-接管)。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/admin-device-dark.png">
    <img src="docs/images/admin-device-light.png" width="90%" alt="管理后台设备详情里的 FCM 接管">
  </picture>
</p>

## 自建推送

- **像原生通知一样**：通知记在目标应用名下，状态栏显示应用图标，点击按 `link` 打开应用内页面；同一 `collapse_id` 的新通知替换旧通知；发出的通知可以按返回的 id 撤回，还没送到手机的直接作废，不会再唤醒手机。
- **可靠送达**：消息先入库再下发，手机累计确认；断网期间的消息联网后按顺序补发，不重复；后台能看到每条消息的送达状态和延迟。
- **好部署**：一个 Docker 容器，只有公网 IP 也能用：自动生成自签证书，手机按公钥指纹校验服务器。有域名的也可以放在 nginx 后面，两种入口还能同时存在。
- **扫码安装，管理器里升级**：后台添加设备时生成 30 分钟有效的安装包链接，手机扫码下载、在 root 管理器里安装即可，服务器地址和令牌都已写好。用域名入口时，以后在 KernelSU、Magisk 或 APatch 管理器里就能检查和安装模块更新。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/admin-overview-dark.png">
    <img src="docs/images/admin-overview-light.png" width="90%" alt="管理后台概览">
  </picture>
</p>

## 工作原理

```
Google FCM ◀──MCS── 服务端：以手机身份收 FCM            脚本 / CI / 监控
                    Docker，SQLite        ◀──HTTPS── POST /api/send
                         │
                         │ 一条 wss 长连接，由手机发起并负责心跳
                         ▼
               手机：root 模块 xpush
                 xpushd    Rust 守护进程：连接、心跳、收消息、确认、屏蔽 GMS 自己的连接
                 notifier  以目标应用的身份发通知，向应用注入 FCM 广播
                 WebUI     状态、FCM 接管、配置、日志，在 root 管理器里打开
```

## 省电设计

常驻后台的推送服务，耗电几乎全花在“把手机的蜂窝射频叫醒”上：射频单独醒来一次，连同发完数据后十几秒的“尾巴”，约 12 J。所以整套设计都围绕一件事：空闲时不额外唤醒射频和 CPU，必须唤醒时尽量搭别人的车。FCM 接管也走同一条连接，不另开连接、不另设心跳。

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

- **手机**：arm64，Android 12 及以上，已 root。用 FCM 接管还要装有 Google 服务并登录 Google 账号。
- **服务器**：Linux，装有 Docker 和 Compose 插件，amd64 或 arm64；有公网 IP 或域名，手机能访问到所用端口。用 FCM 接管还要能直连 `mtalk.google.com:5228`。

| | 已实测 | 按资料适配，等待反馈 |
|---|---|---|
| root 方案 | KernelSU-Next | KernelSU、SukiSU-Ultra、MKSU；APatch、FolkPatch；Magisk 20.4 及以上，含 Magisk Alpha、Kitsune Mask |
| 系统 | 小米 HyperOS 3、4，Android 16、17；原生 Android 13、15 模拟器 | Pixel、LineageOS 等原生系统；ColorOS、OxygenOS、OneUI、OriginOS |
| 蜂窝网卡 | 高通 | 联发科、Exynos、Tensor、展锐；IPv6 网络下的 464XLAT |

- **Magisk** 不支持模块网页。状态和配置页面可以用 [KsuWebUIStandalone](https://github.com/5ec1cff/KsuWebUIStandalone)、[MMRL](https://github.com/MMRLApp/MMRL) 或 WebUI X 打开；Magisk 28 及以上也可以用管理器里模块的“执行”按钮查看状态。FCM 接管要在模块网页里开启。
- **ColorOS、OneUI、OriginOS** 的后台冻结比较激进。XPush 的守护进程以 root 运行，不受影响；通知进程以目标应用的身份运行，在这些系统上还没有实测。
- 原生 Android 13、15 模拟器上验证过：连接与公钥固定、推送送达、两种射频事件标签的识别、状态栏小图标。

> 模块需要 root 权限，并以目标应用的身份发通知、注入推送。请只在自己的设备上使用。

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

要用 FCM 接管，再生成一个密钥写进 `.env`。它用来加密各手机的 Google 凭据，要和 `data/` 一起备份，以后不要更换，换了已存的凭据就解不开了：

```sh
echo "XPUSH_FCM_KEY=$(openssl rand -hex 32)" >> .env
```

然后启动，日志里有公钥指纹、证书指纹和初始化口令：

```sh
docker compose up -d
docker compose logs xpush | grep -E "listening|setup_token"
```

1. **设置管理员密码**：30 分钟内用浏览器打开后台，直连是 `https://<服务器IP>:8443/`，反代是 `https://<你的域名>/`，填入日志里的初始化口令。直连时浏览器会提示证书不安全，因为证书是服务器自己生成的，选择继续访问即可，可以对照日志里的 `cert_sha256` 确认没有连错。口令防止别人抢先设置；错过 30 分钟就 `docker compose restart xpush`，日志里会出现新口令。
2. **安装到手机**：在“设备”页添加设备，用手机扫码下载安装包，在 root 管理器的模块页从本地安装这个 ZIP，重启手机。直连时请用 Chrome、Firefox 等浏览器扫码，微信等应用的内置浏览器可能无法从自签证书的网站下载。
3. **开启 FCM 接管**：“设备”页显示手机在线后，在手机的模块网页里点“FCM 接管”卡片开启，几秒后卡片显示已连接。
4. **发一条试试**：在后台“发送”页选一个应用发条测试推送。手机上弹出以这个应用名义的通知，点开能进入应用，就装好了。

> 服务器的公钥指纹写在每台手机的配置里。`data/tls.key` 丢失或更换后，所有直连的手机都要重新安装安装包。请把整个 `data/` 目录和 `.env` 纳入备份。

镜像里自带配套的模块包，后台直接就能生成安装包；模块包也可以从 [Releases](https://github.com/Pandaver/xpush/releases) 下载后手动配置。

## 发送推送

先在后台“接入”页为脚本创建 API 令牌。然后：

```sh
curl https://<服务器IP>:8443/api/send \
  -k --pinnedpubkey 'sha256//<服务器公钥指纹>' \
  -H 'Authorization: Bearer <API_TOKEN>' -H 'Content-Type: application/json' \
  -d '{"to":"tv.danmaku.bili","title":"标题","body":"正文","link":"bilibili://video/170001"}'
```

- `to` 是目标应用的包名，通知以它的名义显示；目标应用要开着通知权限。
- 直连用的是自签证书：`-k` 跳过 CA 校验，`--pinnedpubkey` 让 curl 只认这台服务器的公钥，两者要一起用，不要只用 `-k`。指纹在后台概览页可以复制，也可以运行 `docker compose exec xpush xpush-server show-pin`。用 nginx 反代的，把地址换成域名，并去掉这两个参数。
- “接入”页有填好这台服务器地址的调用示例。还支持表单格式、图标、通知渠道、合并与撤回、有效期等，见[使用说明](docs/usage.md)。

## 常见问题

**FCM 接管和直接开 VPN 有什么区别？** 开 VPN 是让手机自己去连 Google，VPN 一断推送就停，挂一整天也费电。接管后连 Google 的是你的服务器，手机只保持和服务器的一条省电连接，不需要 VPN。

**服务器能看到我的推送吗？** 能。经服务器代收的推送，服务器看得到内容，所以只在你自己信任的服务器上开启。手机确认送达后，服务器立即删除消息正文，只留下时间、应用和结果这样的记录，保留 7 天。手机的 Google 设备凭据加密保存，密钥只在服务器的环境变量里，不写进数据库和配置文件。

**哪些应用能用 FCM 接管？** 用 Google 推送的应用都会被代收，系统组件的消息除外。被接管的应用要开着通知权限。后台的设备详情能看到每个应用代收、送达和失败的数量，失败原因在“记录”页里。

**为什么需要 root？** 以其他应用的名义发通知、向应用注入 FCM 推送、读取 Google 设备凭据、在系统休眠时保持连接和精确唤醒，都需要 root 权限。XPush 不装 APK，全部由模块里的守护进程完成。

**开着 Clash 等 VPN 有影响吗？** 一般没有。xpushd 用 root 权限绕过 VPN 直连服务器，域名也在实际网络上解析，不用在 Clash 里加直连规则；搭车心跳照常生效，Clash 切换节点也不会断开连接。服务器只能通过 VPN 访问时，比如经 Tailscale 连家里的服务器，直连失败后会自动改走 VPN。要注意的是，系统设置里开了“始终开启 VPN”并屏蔽无 VPN 连接时，xpushd 仍会直连。

**收不到通知？** 先在 root 管理器里打开 XPush 的模块网页，看连接状态和日志，Magisk 的打开方式见[要求与兼容性](#要求与兼容性)；再看后台“记录”页里的失败原因，可以只看 API 推送或 FCM 代收，也可以按状态筛出失败的。最常见的是 `notifications_disabled`，即目标应用关了通知权限。

## 文档

- [使用说明](docs/usage.md)：发推送、FCM 接管、管理后台、手机端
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
