# XPush 设计文档（v1）

> 目标：自建推送。手机上不装任何 App，只装一个 KernelSU 模块；服务器发来的消息以**目标应用的名义**显示为系统通知，点击按 scheme **直接**打开目标应用。
> **第一优先级是耗电低**，其次是延迟低（目标：服务器收到消息后数秒内弹出通知）。

## 0. 已验证的事实（2026-12-04，小米 14 / HyperOS 3.0 / Android 16 / KernelSU-Next）

| 事项 | 结论 |
|---|---|
| root 进程在 Doze 下联网 | 可以。`force-idle` 后 uid 0 能连服务器，app uid 被断网 |
| root（app_process）以其他包名发通知 | 可以。`enqueueNotificationWithTag(pkg=目标, opPkg="android")`，记录在目标 uid 下，重要性 HIGH，HyperOS 未折叠 |
| 点击跳转 | `PendingIntent.getActivity(目标包的 Context, ACTION_VIEW + scheme + setPackage)`，creatorPkg=目标包、creatorUid=0，点击直接打开目标页面（已实测 bilibili://video/170001） |
| 目标应用无 POST_NOTIFICATIONS 权限 | 通知被系统静默丢弃（知乎实测） |
| app_process 中用 Paint 画文字 | 崩溃（Typeface 未初始化）。图标只用 `BitmapFactory` 解码 PNG 或直接写像素 |
| 射频活跃事件 | netd 为蜂窝接口装了 `IDLETIMER --timeout 10 --send_nl_msg`，内核发 `SUBSYSTEM=xt_idletimer STATE=active/inactive` 的 uevent；待机下的触发频率待测 |
| 手机→服务器 RTT | 联通 5G 约 210–257 ms（ICMP 被屏蔽） |


## 1. 总体结构

```
服务器（Docker，push.example.com，nginx 反代 TLS）
  ├─ POST /api/send        发消息（API token）
  ├─ PUT  /api/icons/{name} 上传图标（API token）
  ├─ GET  /ws              手机长连接（设备 token），WebSocket
  └─ SQLite                未确认消息、图标、统计
            │  一条 wss 长连接（手机主动心跳，服务器从不主动发包）
            ▼
手机：KernelSU 模块 xpush（无 APK）
  ├─ xpushd     Rust 原生守护进程（root）：连接、心跳、收消息、确认、统计
  ├─ notifier   Java dex，xpushd 用 app_process 拉起并常驻：以目标包名发通知
  ├─ service.sh 开机启动 + 崩溃重启
  └─ webroot/   KernelSU WebUI：状态、配置、测试通知
```

## 2. 服务器（`server/`）

- Go，单二进制，`CGO_ENABLED=0`；WebSocket 用 `github.com/coder/websocket`；SQLite 用 `modernc.org/sqlite`（纯 Go）。
- Docker 多阶段构建，目标 `linux/arm64`（服务器是 Oracle A1 aarch64），`docker compose up -d --build` 部署；容器监听 8080，compose 只发布到 `127.0.0.1:18900`；数据卷 `./data:/data`。
- 配置 `/data/config.toml`（不进仓库，仓库只放 `config.example.toml`）：
  ```toml
  listen = ":8080"
  api_tokens = ["<随机 32 字节 hex>"]
  [[devices]]
  id = "mi14"
  token = "<随机 32 字节 hex>"
  ```
- nginx 由用户配置，要求见 `docs/nginx.md`（`/ws` 的 `proxy_read_timeout` 必须 ≥ 3600s）。

### 2.1 发送 API

`POST /api/send`，`Authorization: Bearer <api_token>`，JSON：

| 字段 | 必填 | 说明 |
|---|---|---|
| `to` | 是 | 目标应用包名，通知以它的名义显示 |
| `title` | 是 | 标题 |
| `body` | 否 | 正文（展开后显示全文，BigTextStyle） |
| `link` | 否 | 点击打开的 URI（scheme 或 https）。不填或目标包无法处理时打开目标应用首页 |
| `icon` | 否 | 大图标名（先用 `/api/icons` 上传） |
| `small_icon` | 否 | 状态栏小图标名（只取透明通道）。不填用内置默认图标 |
| `channel` | 否 | 通知渠道名，默认 `推送`；同一应用下按名字建渠道 |
| `importance` | 否 | `high`（默认，弹出+声音）/`default`/`low`，仅在首次建渠道时生效 |
| `collapse_id` | 否 | 相同值的新通知替换旧通知 |
| `priority` | 否 | `high`（默认，立即下发）/`normal`（等手机下一次心跳时随回包下发，省电但最多晚一个心跳间隔） |
| `ttl` | 否 | 秒，默认 604800（7 天）；过期未送达则丢弃 |
| `device` | 否 | 设备 id；不填发给所有设备 |

返回 `{"id":"<uuid>","seq":<int>}`。为方便脚本，也接受 `application/x-www-form-urlencoded` 同名字段。

其他：`PUT /api/icons/{name}`（body 为 PNG，≤ 64 KiB，存 sha256）、`GET /api/devices`（在线状态、最后心跳、待送达数）、`GET /api/stats`（送达延迟等）、`GET /healthz`。

### 2.2 WebSocket 协议（`GET /ws`，`Authorization: Bearer <device_token>`）

全部是 JSON 文本帧，字段尽量短。**服务器除了 `msg` 和对客户端请求的应答，绝不主动发任何帧（包括 WebSocket ping）。**

| 方向 | 帧 | 说明 |
|---|---|---|
| C→S | `{"t":"hello","v":1,"ack":N}` | 连上后第一帧。`ack` = 客户端已处理的最大 seq，服务器据此删除 ≤N 的消息，然后按 seq 升序补发全部未确认消息 |
| S→C | `{"t":"msg","seq":N,"ts":<ms>,"m":{发送 API 的字段，icon/small_icon 附带 sha256}}` | 每台设备独立的递增 seq |
| C→S | `{"t":"ack","seq":N}` | 累计确认：≤N 全部完成 |
| C→S | `{"t":"p"}` | 心跳 |
| S→C | `{"t":"P"}` | 心跳回应；同时把该设备积压的 `priority=normal` 消息随后发出 |
| C→S | `{"t":"icon","name":"x"}` | 请求图标 |
| S→C | `{"t":"icon","name":"x","sha":"…","png":"<base64>"}` | 图标数据 |

- 同一设备新连接到来时关闭旧连接。
- 服务器读超时 = 2 小时（只用来清理死连接，不能靠它保活）。
- `ack` 到达时记录送达延迟（ack 时间 − 入库时间），供 `/api/stats`。

## 3. 手机守护进程 xpushd（`daemon/`）

- Rust，目标 `aarch64-linux-android`（minSdk 34），用 NDK 在 Docker 里交叉编译（`tools/android-build/`）。release + LTO + strip。
- 运行时：tokio `current_thread`；TLS：rustls + webpki-roots，客户端会话缓存（TLS 1.3 恢复，重连省一个往返）；WebSocket：tokio-tungstenite。
- DNS 走 bionic `getaddrinfo`（经 netd，支持私人 DNS）。

### 3.1 时间与唤醒（耗电关键）

- **所有“空闲多久”的计算一律用 `CLOCK_BOOTTIME`**（含深睡时间）。tokio 的 `Instant`/`sleep` 用 MONOTONIC，深睡时不走，**不能**用于心跳和退避这类长定时。
- 长定时（兜底心跳、重连退避）用 `timerfd_create(CLOCK_BOOTTIME_ALARM)` 注册到 tokio（`AsyncFd`），能把手机从深睡唤醒。
- 短等待（等 pong 10 s、等图标 5 s）可以用 tokio 定时器，但期间必须持有 wakelock。
- wakelock：写 `/sys/power/wake_lock`（`xpushd <超时纳秒>`，带超时防泄漏），用完写 `/sys/power/wake_unlock`。以下时刻持有：发心跳到收到 pong；收到消息到通知发出并 ack 完成；重连过程中。
- 空闲时进程必须完全阻塞，没有任何周期性定时器。

### 3.2 心跳

- 每个网络一个安全间隔 T，网络键 = 连接所用接口的类型（`rmnet*`/`ccmni*`→mobile，`wlan*`→wifi）+ 默认网关（读 `/proc/net/route`）。学到的 T 持久化到 `/data/adb/xpush/state.json`。
- 自适应：初始 T=240 s；同一 T 连续 3 次“空闲满 T 后心跳成功”则 T += 120 s（上限 mobile 1680 s、wifi 3600 s）；空闲后心跳 10 s 内没收到 pong（或连接已断）视为 NAT 超时：T 退回上一个成功值，并在该网络上锁定 24 小时不再试探。
- **搭车**：监听 `NETLINK_KOBJECT_UEVENT`，收到 `SUBSYSTEM=xt_idletimer` 且 `STATE=active` 时，如果本连接已空闲 ≥ 0.5·T，立刻发心跳（先拿 wakelock）。
- **兜底**：`CLOCK_BOOTTIME_ALARM` 定时器设在 `最后一次收发 + 0.9·T`；连接上任何收发都把它往后推。
- 统计区分 `ping_piggyback` / `ping_backstop`，用来衡量搭车效果。

### 3.3 连接与重连

- 断线后：立即重试一次；失败则退避 5 s、15 s、60 s、5 min、15 min（封顶），退避用 BOOTTIME_ALARM。
- 以下事件提前重试（限速：两次尝试间隔 ≥ 5 s）：射频 active uevent；`NETLINK_ROUTE` 的地址/默认路由变化。
- 地址变化导致当前连接的本地地址消失时，主动关闭并重连，不等超时。
- 连上后发 `hello`（带本地已处理的最大 seq，持久化在 state.json）。

### 3.4 收到消息

1. 拿 wakelock。
2. 图标：按 `sha256` 查缓存 `/data/adb/xpush/icons/<sha>.png`，没有则通过 WS 请求（等 5 s，超时就不带图标发）。
3. 交给 notifier（见 §4），等结果（10 s 超时）。
4. 无论成功还是确定性失败（如目标应用不存在、无通知权限）都 `ack`，失败写日志和统计；notifier 崩溃/超时则重启它并重试一次。
5. 释放 wakelock。延迟（`now - ts`）记入统计。

### 3.5 notifier 进程管理

- 启动时拉起：`CLASSPATH=<模块目录>/notifier.dex app_process /system/bin xpush.Notifier`，stdin/stdout 管道，常驻。
- 退出后自动重启（退避，防止崩溃循环）。xpushd 和 notifier 的 `oom_score_adj` 都设 -1000。

### 3.6 文件与配置

| 路径 | 内容 |
|---|---|
| `/data/adb/modules/xpush/` | 模块本体：`bin/xpushd`、`notifier.dex`、`service.sh`、`action.sh`、`webroot/` |
| `/data/adb/xpush/config.toml` | 配置（模块升级不覆盖） |
| `/data/adb/xpush/state.json` | 已处理 seq、各网络 T |
| `/data/adb/xpush/status.json` | 运行状态和统计（WebUI 读取）；事件触发写入，最多 60 s 一次 |
| `/data/adb/xpush/icons/` | 图标缓存 |
| `/data/adb/xpush/xpushd.log` | 日志，1 MiB 轮转留 1 份 |

```toml
server = "wss://push.example.com/ws"
token = "<device token>"
# 可选
hb_initial = 240
hb_max_mobile = 1680
hb_max_wifi = 3600
piggyback_ratio = 0.5
log_level = "info"
```

命令行：`xpushd run`（前台运行）、`xpushd status`（打印 status.json）、`xpushd notify '<json>'`（不经服务器，直接让 notifier 发一条，用于 WebUI 测试按钮）。

## 4. notifier（`notifier/`）

- Java，`javac --release 11` + d8 生成 `notifier.dex`，只依赖 Android 框架（反射调用隐藏 API），JSON 用 `org.json`。
- 协议：stdin 每行一个 JSON 请求，stdout 每行一个 JSON 结果（stdout 只能输出结果行，日志走 stderr）。
  - `{"op":"post","seq":N,"m":{…消息字段…},"icon_path":"…","small_icon_path":"…"}` → `{"seq":N,"ok":true}` 或 `{"seq":N,"ok":false,"err":"no_package|notifications_disabled|…","msg":"…"}`
  - `{"op":"cancel","to":"pkg","collapse_id":"…"}`、`{"op":"ping"}`
- 发通知：
  - 上下文：`ActivityThread.systemMain().getSystemContext().createPackageContext(pkg, CONTEXT_IGNORE_SECURITY)`，按包缓存。
  - 渠道：`INotificationManager.createNotificationChannelsForPackage(pkg, uid, ParceledListSlice)`，渠道 id = `xpush_` + 渠道名的短哈希；已建过的缓存，不重复调用。
  - 发送：`enqueueNotificationWithTag(pkg, "android", "xpush", id, notification, 0)`；`id` 有 `collapse_id` 时取其哈希，否则取 seq。
  - 先检查 `areNotificationsEnabledForPackage(pkg, uid)`，被禁用就返回 `notifications_disabled`，不静默丢失。
  - 点击：`link` 能在目标包内解析（`resolveActivity` + `setPackage`）就用它；否则用 `getLaunchIntentForPackage`。`PendingIntent.getActivity(目标包 Context, …, FLAG_IMMUTABLE|FLAG_UPDATE_CURRENT)`。`setAutoCancel(true)`。
  - 图标：`BitmapFactory.decodeFile`；**不要用 Paint 画文字**。小图标缺省用内置的白色圆形位图。
- 进程常驻、空闲时阻塞在 stdin 读上，不做任何周期性工作。

## 5. 模块（`module/`）

- KernelSU-Next 模块：`module.prop`（id=xpush）、`service.sh`、`action.sh`（重启守护进程）、`uninstall.sh`、`webroot/index.html`。
- `service.sh`：等 `sys.boot_completed=1`；没有 `config.toml` 就只写日志不启动；守护循环 `xpushd run`，异常退出按 5 s→5 min 退避重启；设 `oom_score_adj=-1000`。
- WebUI（KernelSU 的 `ksu.exec`）：显示 status.json（在线状态、各网络 T、搭车/兜底次数、重连次数、最近延迟）、编辑 config.toml、重启、发测试通知。
- 打包：`tools/package-module.sh` 产出 `dist/xpush-<版本>.zip`。

## 6. 验收标准

1. 服务器 `POST /api/send` 后，手机亮屏时 3 s 内、深度 Doze 下 10 s 内弹出通知，以目标应用名义显示，标题/正文/图标与请求一致，点击直接打开 `link`。
2. 手机断网 10 分钟后恢复，期间的消息全部补发、不重复。
3. 杀掉 xpushd 或 notifier 后 10 s 内自动恢复。
4. 待机 24 小时：xpushd 的兜底心跳占全部心跳 < 20%，Battery Historian 中没有 xpushd 的异常唤醒。
5. 服务器从不主动发 ping；nginx 按 `docs/nginx.md` 配置后连接能空闲 ≥ 30 分钟不断开。
