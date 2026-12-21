# XPush 设计文档

> 目标：自建推送。手机上不装任何 App，只装一个 root 模块，支持 KernelSU、APatch、Magisk；服务器发来的消息以**目标应用的名义**显示为系统通知，点击按 scheme **直接**打开目标应用。
> **第一优先级是耗电低**，其次是延迟低（服务器收到后数秒内弹出）。

## 0. 已验证的事实

验证环境：小米 14、HyperOS 3.0、Android 16、KernelSU-Next。

| 事项 | 结论 |
|---|---|
| root 进程在 Doze 下联网 | 可以。`force-idle` 后 uid 0 能连服务器（按 IP），app uid 被断网 |
| root（app_process）以其他包名发通知 | 可以。`enqueueNotificationWithTag(pkg=目标, opPkg="android")`，记录在目标 uid 下，重要性 HIGH，HyperOS 未折叠 |
| 点击跳转 | `PendingIntent.getActivity(目标包 Context, ACTION_VIEW + scheme + setPackage)`：creatorPkg=目标包、creatorUid=0，点击直接打开目标页面（实测 bilibili://video/170001） |
| 目标应用无 POST_NOTIFICATIONS | 通知被系统静默丢弃（知乎实测）→ 发之前必须先检查 |
| app_process 里用 Paint 画文字 | 崩溃（Typeface 未初始化）。图标只用 `BitmapFactory` 解码或直接写像素 |
| 射频活跃事件 | netd 给蜂窝接口装了 `IDLETIMER --timeout 10 --label <netId> --send_nl_msg`；内核发 `SUBSYSTEM=xt_idletimer`、`STATE=active/inactive`、`INTERFACE=<label>` 的 uevent。待机下的频率待实测 |
| 手机→服务器 RTT | 联通 5G 约 210–257 ms |
| HyperOS 状态栏图标 | `StatusBarIconView.updateIconColor`：`opPkg == "android"` 的通知按原生规则染成单色轮廓（黑点/黑块）；`opPkg` 为应用自身时按 HyperOS 风格显示应用图标 |
| 以应用 uid 发通知 | `su <uid>` 运行 app_process，直接调 `INotificationManager`（`opPkg=pkg`）可发出，与应用自己发的通知无法区分；状态栏显示应用图标；PendingIntent 创建者为应用自身（v1.3 起采用） |

## 1. 总体结构

```
服务器（Docker；HTTPS：自签证书直连，或放在 nginx 后面）
  ├─ POST /api/send、/api/cancel、PUT /api/icons/{name} …（API token）
  ├─ GET  /ws  手机长连接（设备 token）
  └─ SQLite
            │  一条 wss 长连接：手机主动心跳，服务器除应答和下发消息外从不发包
            ▼
手机：root 模块 xpush（无 APK）
  ├─ xpushd     Rust 原生守护进程（root）：连接、心跳、收消息、确认、控制接口
  ├─ notifier   Java dex，由 xpushd 用 app_process 拉起并常驻：以目标包名发通知
  ├─ service.sh 开机（等用户解锁后）启动 + 崩溃重启
  └─ webroot/   模块网页 WebUI
```

## 2. 服务器

- Go，`CGO_ENABLED=0`；`github.com/coder/websocket`（关闭压缩）；`modernc.org/sqlite`。
- Docker 多阶段构建，`linux/amd64` 和 `linux/arm64`，镜像发布在 GHCR；数据卷 `./data:/data`，容器用户 65532。
- 配置 `/data/config.toml`（可省略，省略时全部取默认值；仓库只放 `config.example.toml`）：
  ```toml
  listen = ":8443"
  mode = "direct"                   # proxy：在反代后面，信任 X-Real-IP。环境变量 XPUSH_MODE 优先
  rate_limit_per_min = 120          # 每个 api token
  queue_limit = 1000                # 每台设备未确认消息上限，超出丢最旧的并记日志
  # 可选：首次导入的凭据（推荐在后台创建）
  # [[api_tokens]]  name、token（随机 32 字节 hex）
  # [[devices]]     id、token
  ```
- **只提供 HTTPS**（TLS 1.2+，Go 默认会话恢复，TCP keepalive 关闭）。证书和私钥为数据目录的 `tls.crt`、`tls.key`：两者都不存在时生成 ECDSA P-256 自签证书（有效期 100 年）；只有一个、无法解析或不匹配时拒绝启动，绝不覆盖。
- **pin**：叶子证书 SubjectPublicKeyInfo（DER）的 SHA-256，写作 `sha256//<base64>`，与 `curl --pinnedpubkey` 相同。`xpush-server show-pin` 输出它，启动日志和后台概览也会显示。
- **mode**：`direct`（默认）忽略 `X-Real-IP`；`proxy`（在持正式证书的反代后面，反代到 `https://127.0.0.1:<端口>`）信任单个 `X-Real-IP`。mode 不影响安装包。
- **安装包按访问地址**：签发安装包时，服务端对请求的 Host 做一次 TLS 握手（5 秒超时，结果按 Host 缓存 5 分钟）：系统根证书校验通过 → 不写 pin（正式证书续期可能换私钥，按 CA 校验更稳）；否则叶子证书公钥等于本服务 → 写 pin；都不是或协商不到 TLS 1.3 → 不签发安装包；连不上 → 按 Host 类型（IP 写、域名不写）并标记未确认。
- 数据库首次初始化时生成 `epoch`（随机 UUID），存在 meta 表；库重建后 epoch 改变，客户端据此重置 ack（见 §2.2）。
- 所有 `/api/*` 都要 `Authorization: Bearer <api_token>`（对出示的 token 取 SHA-256 后查有效凭据缓存，逐次校验期限，**不接受** URL 参数传 token）。`/healthz` 和后台静态资源可直接访问。
- 根路径的 GET 和 HEAD 返回 302，跳转到 `/admin/`。后台提供 token、设备、图标管理、送达统计和测试推送。管理员密码优先取配置中的 `admin_password_hash`，其次取 SQLite 的同名 `meta` 项。启动时校验所用哈希。
- 两处均无密码时，进程启动后的前 30 分钟允许通过 `POST /admin/api/setup` 首次设置；请求必须带上启动日志 `setup_token` 里的一次性初始化口令（只在内存中，重启后更换），错误计入登录限速。其他管理 API 在窗口内返回 503 `setup_required` 和截止时间（Unix 毫秒），窗口结束后返回 503 `setup_expired`。重启服务可重新开放设置窗口。
- 会话 Cookie 仅限 HTTPS，绝对有效期 30 天。数据库密码可在后台修改，校验旧密码时与登录共用限速。已启用两步验证时，首次设置接口只保存新密码，返回 `login_required`。其他首次设置和改密成功均签发新会话，改密同时注销全部旧会话。忘记密码时用 `reset-admin-password` 清除数据库密码及会话，重启后重新读取密码来源。
- 在“账号安全”页可开启两步验证。密码登录需再提供 6 位 TOTP 或一个离线保存的恢复码，启用时注销其他会话。恢复码只存规范化后的 SHA-256，用后删除。TOTP 存储最近接受的时间步，防止重放。
- 通行密钥登录不要求用户验证（userVerification 为 discouraged，只检查 UP 标志），安全密钥触碰即可，是否再验 PIN 或生物识别由设备决定；可独立于密码和验证码使用。RP ID 取访问域名，IP 入口和浏览器不信任的自签证书入口无法使用。删除通行密钥时注销它签发的会话。
- SQLite 版本 3 新增恢复码表和通行密钥表，会话增加登录方法和凭据 ID。服务启动时迁移旧库，旧会话按密码登录处理。运行 `reset-admin-2fa` 会立即清除两步验证、恢复码、所有通行密钥和所有后台会话，保留管理员密码。
- SQLite 版本 2 新增 `api_tokens`、`device_credentials`、`admin_sessions`。凭据和会话只存哈希，凭据另存六位前缀。启动时仅导入未见过的 API token，以及 ID 和哈希均未见过的设备。已作废记录保留。配置凭据可为空，后台修改立即更新鉴权缓存。
- SQLite 版本 6 起 `api_tokens` 另存完整 token（`secret` 列），后台可以再次查看：`POST /admin/api/tokens/{id}/reveal` 需管理会话，并像关闭两步验证那样再验一次管理员密码，开了两步验证还要验证码，错误计入登录限速，成功记日志 `admin_token_revealed`（客户端 IP 和 token ID，不记原文）。作废时清空 `secret`，已作废的返回 409 `revoked`。版本 6 之前建的 token 只有哈希，列表里 `viewable` 为 false，查看返回 409 `token_not_viewable`；配置里仍留着原文的，下次启动导入时补上。设备令牌和会话仍只存哈希。
- `history` 保存目标包名与发送 token ID，`queue` 也记录 token ID 以便补回历史；后台发送记 0。设备作废会清空其队列，重置和作废都会断开其连接。
- 模板包位于配置文件同目录的 `module.zip`（≤ 32 MiB），按文件修改时间重新读取；该文件不存在时使用镜像内置的 `/usr/local/share/xpush/module.zip`。`GET /admin/api/module` 需管理会话，返回模板版本、版本号、字节数及更新时间，无可用模板时返回 404 `no_module`。
- `GET /admin/api/update` 需管理会话，返回 `enabled`、`current`、`latest`、`newer`、`checked_at`、`error` 和 `releases`（比当前版本新的正式版，从新到旧最多 10 个，含版本号、发布页地址、发布时间和不超过 16 KiB 的说明）。服务端只在收到这个请求时查询 `api.github.com/repos/Pandaver/xpush/releases`，不定时查询；跳过草稿、预发布和非 `vX.Y.Z` 标签。成功缓存 6 小时，失败缓存 10 分钟，`refresh=1` 距上次查询满 60 秒才重查，并发请求共用一次查询。失败时 `error` 为 `network`、`rate_limited` 或 `bad_response`，并保留上次成功的结果。`update_check = false` 时只返回 `enabled` 和 `current`，不访问外网。
- 公开地址 `GET /module/update.json`、`/module/update.zip`、`/module/changelog.md` 不需要登录，供 root 管理器按 `updateJson` 检查更新，`module_update = false` 时返回 404。升级包是模板去掉 `preset.toml`，`module.prop` 删除原有的 `updateJson` 行，带 `update_json=1` 时追加指向请求主机的 `updateJson`。这些地址不对 `Host` 做 TLS 探测或任何外连，`Host` 格式不合格返回 400；升级包边打包边发送，除 `module.prop` 外的条目原样复制，不按主机缓存整包；`Content-Length` 由一次只计数的空跑得出。载入模板时要求条目名是规范的相对路径且不重名，`versionCode` 在 1 到 2147483647 之间；`module.prop` 中键名去掉空白后为 `updateJson` 的行一律删除。安装包同样删除原有的 `updateJson`，公共证书入口且 `module_update` 开启时写入，直连包不写；`packageOffer.update_json` 给出写入的地址，`GET /admin/api/module` 的 `public_update` 给出开关。模块包附带 `changelog.md`，内容是打包时 `CHANGELOG.md` 中本版本的一节。
- 新增或重置设备时，响应同时给出令牌和 `package`。有模板时包含相对下载地址、截止时间（Unix 毫秒）和模板版本，无模板时为 `null`。服务以链接的 SHA-256 为键，在内存中暂存该设备的令牌与地址，最多保留 1000 条。链接有效期 30 分钟，设备重置、作废或服务重启时失效。
- 手机直接 GET `/pkg/<link>` 即可下载。服务原样复制当前模板的条目，`module.prop` 除外：删除其中的 `updateJson` 行，公共证书入口且 `module_update` 开启时追加指向本服务器的 `updateJson`。再用权限 0600 的根目录 `preset.toml` 写入设备令牌与 WebSocket 地址（`wss://<签发请求的 Host>/ws`），按上面的访问地址判断决定是否再写入 `server_pin`。首次成功 GET 后，在原有效期内最多保留 2 分钟、允许再下载两次。HEAD 或模板不可用时的 503 均不消耗次数。

### 2.1 HTTP API

`POST /api/send`（JSON 或 form）：

| 字段 | 必填 | 说明 / 限制 |
|---|---|---|
| `to` | 是 | 目标包名（`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z0-9_]+)+$`） |
| `title` | 是 | ≤ 256 字符 |
| `body` | 否 | ≤ 4096 字符；有则用 BigTextStyle |
| `link` | 否 | ≤ 2048 字符。点击打开的 URI；不填、不安全或目标包处理不了时打开目标应用首页 |
| `icon` / `small_icon` | 否 | 图标名（须已上传）。小图标只取透明通道；不填用内置默认 |
| `channel` | 否 | 渠道名，默认 `推送`，≤ 40 字符 |
| `importance` | 否 | `high`（默认）/`default`/`low`，仅首次建渠道时生效 |
| `collapse_id` | 否 | ≤ 64 字符。相同值的新通知替换旧通知；服务器队列里同 (device, to, collapse_id) 未送达的旧消息直接删除 |
| `user_id` | 否 | Android 用户 id，默认 0（小米应用双开是 999） |
| `ttl` | 否 | 秒，默认 604800；过期未送达则丢弃 |
| `device` | 否 | 设备 id；不填发给所有设备 |

返回 `{"id":"<uuid>","seqs":{"mi14":12}}`。

- `POST /api/cancel` 有两种形式：
  - 按 id：`{"id":"<send 返回的 id>"}`，撤回那一条通知，返回 `{"id","devices":{"<设备>":"<结果>"}}`。每台设备分别判断：服务器还没开始把它写给手机 → 从队列删除，不发任何东西给手机（`removed`）；已经开始写给手机，不论是否已确认 → 排一条撤回指令（`recalled`）；原消息带 `collapse_id` 且之后有同一应用、同一 `collapse_id` 的新消息 → 不发撤回，免得删掉新通知（`replaced`）；从没送到过手机或手机报了错误 → 什么都不做（`not_delivered`）。“开始写给手机”以队列行上的已发出标记为准：服务端写出前先打标记，撤回的删除与打标记由 SQLite 写事务串行，二者只有一个成功。重复撤回返回相同结果，不重复发指令。超出 7 天历史保留期或令牌限定的应用不含该消息时返回 404 `unknown_id`。
  - 按 collapse_id：`{to, collapse_id, user_id?, device?}`，删除队列里同 (device, to, collapse_id) 未送达的消息，并作为一条 `op=cancel` 的消息进入同一队列，手机端撤回对应通知。
- `PUT /api/icons/{name}`：name 匹配 `^[a-zA-Z0-9._-]{1,64}$`；body 为 PNG，≤ 64 KiB，解析 PNG 头宽高 ≤ 512×512；存 sha256。
- `GET /api/devices`：在线、connected_since、最后心跳时间、最近 24h 心跳次数与平均间隔、待送达数，以及手机最近一次上报的 `client`（模块版本、机型、Android 版本、root 方案，没上报过为 `null`）。
- `GET /api/stats`：最近 24h 送达延迟（ack 时间 − 入库时间）p50/p95/max、发送数、送达数、手机端报告的失败原因计数。
- `GET /healthz`。
- 已确认的消息立即删除正文（只在统计表留 seq、时间、结果）。每小时清理过期消息和 7 天前的统计。

### 2.2 WebSocket 协议

`GET /ws`，请求头 `Authorization: Bearer <device_token>`。

JSON 文本帧。**服务器只在两种情况下发帧：下发消息、应答客户端请求；绝不主动发 ping 或保活帧。**

| 方向 | 帧 | 说明 |
|---|---|---|
| C→S | `{"t":"hello","v":1,"epoch":"<上次记住的，可空>","ack":N,"client":{…}}` | 连上后第一帧。`client` 可选：`version`、`brand`、`model`、`android`、`sdk`、`root`，守护进程启动时读一次，每次重连复用；服务端只做展示，内容不合法时忽略，不影响连接 |
| S→C | `{"t":"hello_ok","epoch":"<当前>"}` | 必回。若客户端 epoch 非空且与当前不同，服务器忽略这次的 ack；客户端收到不同的 epoch 时把本地 ack 置 0 并记住新 epoch |
| S→C | `{"t":"msg","seq":N,"ts":<ms>,"m":{…}}` | `m`：`op`（`post`/`cancel`）、`to`、`title`、`body`、`link`、`channel`、`importance`、`collapse_id`、`user_id`、`icon_sha`、`small_icon_sha`；按 id 撤回不带 `collapse_id` 的消息时，`cancel` 用 `ref` 给出原消息的 seq。hello_ok 之后按 seq 升序补发全部未确认消息，之后新消息立即下发 |
| C→S | `{"t":"ack","seq":N,"err":"<可选>"}` | 累计确认 ≤N；`err` 只说明 seq N 的处理结果（如 `notifications_disabled`），记入统计 |
| C→S | `{"t":"p"}` / S→C `{"t":"P"}` | 心跳 / 回应 |
| C→S | `{"t":"icon","sha":"<64hex>"}` | 请求图标 |
| S→C | `{"t":"icon","sha":"…","png":"<base64>"}` 或 `{"t":"icon","sha":"…","err":"not_found"}` | 图标应答 |

- 每台设备独立递增 seq；同一设备新连接到来时关闭旧连接（活跃连接表按连接 id 比较后再删除，避免旧连接退出时误删新连接）。
- 读超时 2 小时（只清理死连接）；写超时 10 s，失败即关连接，消息留在库里。
- 收到 ack 时记录送达延迟。

## 3. 手机守护进程 xpushd

- Rust，`aarch64-linux-android`（minSdk 31，即 Android 12），NDK 交叉编译（`tools/android-build/`）。tokio `current_thread`；rustls（TLS 1.3，会话缓存用于快速重连）：配置了 `server_pin` 时只比对服务器公钥的 SHA-256（不校验 CA、主机名和有效期，握手签名照常校验），否则按 webpki-roots 的公共 CA 校验；tokio-tungstenite。DNS 走 bionic `getaddrinfo`（netd）。
- 单实例：`flock(/data/adb/xpush/xpushd.lock)`。
- socket 选项：`TCP_NODELAY`、`TCP_USER_TIMEOUT=20000`，不开 `SO_KEEPALIVE`。

### 3.1 时间与唤醒

- 所有空闲时长、T、退避都用 `CLOCK_BOOTTIME`。tokio 的 `Instant`/`sleep` 是 MONOTONIC，深睡不走，**禁止**用于超过 30 s 的定时。
- 长定时（兜底心跳、重连退避、失败重试）用一个 `timerfd_create(CLOCK_BOOTTIME_ALARM)`（失败则退回 `CLOCK_BOOTTIME` 并告警），注册到 tokio（`AsyncFd`）。任何时刻最多一个长定时生效。
- 短等待（pong 10 s、图标 5 s、notifier 10 s、连接各步骤、兜底心跳收到 P 后判断射频是否已开的 1 s）用 tokio 定时器，期间持有 wakelock。
- wakelock：进程内引用计数的 guard；计数 0→1 时写 `/sys/power/wake_lock`（`xpushd <30 s 超时纳秒>`），1→0 时写 `wake_unlock`。
- **唤醒交接线程**：一个独立线程，用自己的 epoll（`EPOLLIN|EPOLLET|EPOLLWAKEUP`）监视 WS socket 和 timerfd；有事件时写一个 5 s 自动过期的 `xpushd_rx` wakelock 后继续 `epoll_wait`。这样内核唤醒到 tokio 处理之间不会重新入睡。
- 空闲时进程完全阻塞，除一个兜底 timerfd 外没有任何定时器。

### 3.2 网络识别

- 当前接口：连接建立后由 socket 本地地址经 `NETLINK_ROUTE`（RTM_GETADDR）找到接口名。类型：`rmnet*`/`ccmni*`/`seth_lte*`/`sipa_eth*`→mobile；464XLAT 的 `v4-<底层接口>` 按底层接口判断类型，并用底层接口的索引匹配，`wlan*`→wifi，其他→other（如 `tun*`）。
- 网络键：mobile → `mobile`；wifi → `wifi:<默认网关 MAC>`（网关从该接口的路由表取，Android 接口路由表 id = ifindex + 1000，MAC 从邻居表取；取不到就用 `wifi`）；other → 接口名。
- idletimer 标签有两套：Android 15 起多网络活动跟踪打开后是 netId（≥100）；Android 12–14 及未打开该开关的设备是传输类型，0 为蜂窝、1 为 Wi-Fi。两套编号不重叠，先按 netId 查，查不到时按 0/1 对应连接类型。netId 的映射如下：netId→接口：读 ip rule（RTM_GETRULE），找 fwmark 低 16 位 = netId 的规则对应的路由表，表 id − 1000 = ifindex。映射失败时：连接在 mobile 上则接受所有标签的事件，在 wifi 上则忽略蜂窝标签。

### 3.3 心跳

每个网络键一套状态，持久化保存。

参数：初始 T=240 s，下限 60 s，步长 = max(120 s, T/4)，上限 mobile 1680 s / wifi 1800 s / other 600 s。（v1.2：真机熄屏时网卡每 30–60 s 就被唤醒，旧规则下兜底永不触发、T 学不上去，故改为试探也可搭车完成。v1.3：真机所在的家庭 Wi‑Fi 回收空闲连接的时间不固定，有时空闲 34 分钟内就断，有时 52 分钟还活着；旧规则连续 2 次失败才减一个步长、24 h 后又试探，T 在宽松的时段学长，之后每次失败都让推送卡在死连接上几分钟，故改为失败一次就降到失败时的空闲以下，锁定 7 天。v1.4：v1.3 上线后，同一个网络的路由器每天凌晨重启一次、另有一次清空连接表，手机这边 Wi‑Fi、地址、网关都不变，只在下次心跳收到 RST，和空闲回收分不出来；每次都被当成证据，锁着又不能往上试，5 天里 T 从 29.7 分钟降到 2.9 分钟。故恢复连续两次才下调，并要求第二次失败发生在第一次失败后重连上的那条连接上；试探失败第一次只锁 1 天、再失败才锁 7 天。v1.5：wifi 上限由 3600 s 降到 1800 s。上面那个家庭 Wi‑Fi 空闲 42 分钟时好时断：T 学到 42 分钟后，三次里两次成功、一次断开，单次失败又会被之后的成功清掉，T 留在那里，断开的那次推送晚到 3 分钟。Wi‑Fi 发一次心跳几乎不费电，不值得为每天少十几次心跳冒这个险。）

- **兜底**：长定时设在 `最后一次收发 + T`。任何收发都推迟它。
- **搭车**：收到本连接所在接口的 `xt_idletimer STATE=active`，且空闲 ≥ max(60 s, 0.75·T) → 立刻发心跳。同一秒内的多个事件只处理一次。
- **成功的定义**：心跳发出后 10 s 内收到 P。搭车和兜底心跳成功都计数（上限 3）。
- **向上试探**：成功数 ≥ 3 且未锁定 → 试探目标 P = min(T+步长, 上限)；试探期间空闲未到 P 不发任何心跳，到 P 后第一个射频 active 事件就发（搭车试探），否则兜底定时器在空闲 = P 时发。试探成功则 T = P、成功数和试探失败数清零；失败且 15 s 内在同一网络重连成功，则 T 不变、试探失败数加一，该网络锁定试探：第一次 1 天，此后再失败 7 天。一次失败可能只是路由器重启、宽带重拨，第二天再试同一目标；连着失败说明目标确实超过了空闲回收时间，每天都试会天天有一段推送卡在死连接上。
- **向下调整**：非试探心跳（兜底或搭车）失败后立刻重连；若 15 s 内在同一网络重连成功，说明网络本身正常、连接在心跳发出时的空闲时长 I 之内就已经断了，记一次超时证据。原因可能是空闲回收，也可能是路由器重启、宽带重拨、运营商 NAT 重置这类一次性事件，手机分不出来：两者都只表现为下次心跳收到 RST，一次性事件时 Wi‑Fi、地址、网关往往都没变，手机深睡时也不和网关通信。区分靠重复：只有在第一次证据重连上的那条连接上，第一次心跳又失败并快速重连，才算连续两次。这次心跳至少等到第一次失败时的空闲（不超过 T）才发，搭车也一样：早于这个空闲发出的心跳就算成功，也说明不了那段空闲撑不撑得住，却会把证据冲掉，真实的空闲回收就永远降不下来。中间有一次心跳成功、连接因别的原因断开（断网、换网、服务器重启）、换了网络键、守护进程重启，都清零。连续两次时取 B = min(T, I)，I 用第二次的，T = max(下限, B − ⌈B/4⌉)，T 确实变小时锁定试探 1 天（不缩短已有更长的锁）；已在下限时不锁。心跳发出时的空闲比它的间隔（普通心跳为 T，试探为 P）多出 60 s 以上的，是闹钟晚到发出的，失败只说明晚到的空闲太长：普通心跳不算证据并清零，试探不计失败、不锁定。重连失败、换了网络或因网络变化主动断开的，试探和非试探都不算（是网络问题），只清零成功数和证据；等 P 时服务器正常关闭 WebSocket 或发来协议错误的帧，说明这条路还通，同样不算。连接没断、只是网络键变了（如 Wi‑Fi 网关 MAC 后来才查到），沿用这条连接的空闲计时，不从头算；正在等 P 的心跳保留它的 10 s 期限，收到 P 或超时只决定连接存活，不计入任何网络的学习。
- **规则版本**：state.json 记 `heartbeat_rules`。读到旧版本写的状态时清掉锁定、证据和试探失败数，学到的 T 和成功数保留（成功数是在同一个 T 上实际得到的），按新规则重新试探。
- 统计区分 `ping_piggyback`、`ping_backstop`、`ping_radio_on`、`ping_probe`。兜底心跳发出时射频可能已经开着，比如用户正在用手机，这时等不到搭车要的“空闲变活跃”，到 T 才发，但并没有单独唤醒射频。区分办法：射频空闲时，心跳本身会让本连接所在网络产生一次 `STATE=active`；射频已开时不会。兜底心跳发出时先记为 `ping_backstop`。从发出到收到 P 后再过 1 s（持 wakelock，让心跳或 P 引起的事件到齐），本网络只要出现一次射频活跃事件，就保持兜底并立即结束判断；一直没有，才改记为 `ping_radio_on`。改记的前提是事件监听正常，并且本次连接已经在当前网络上收到过射频事件，证明这个网络的事件看得见；VPN、没装 idletimer 规则的接口等情况一律算兜底。P 没按时收到、期间网络变化、事件通道溢出或内核丢了 uevent 的，也算兜底。只影响统计，不改变心跳的发送和 T 的学习。

### 3.4 连接与重连

- 连接各步骤超时：DNS 5 s、TCP 5 s、TLS+WS 握手 10 s，每条路径整体 ≤ 20 s，全程持 wakelock。
- 失败退避：5 s、15 s、60 s、300 s、900 s（封顶），用长定时。
- 默认网络/地址变化（`NETLINK_ROUTE`）：立即重试并把退避复位；若当前连接的本地地址已消失，先主动关闭。
- 跟随默认网络：地址还在不代表网络还是默认网络。有的系统在 Wi‑Fi 恢复后仍保留蜂窝数据连接，连接会一直留在蜂窝上，每次心跳都要唤醒蜂窝射频。每次网络变化时，用一个连到服务器地址、和当前连接打同样标记的 UDP 套接字问内核新连接会走哪个网络：只做路由选择，不发包，bionic 会像真实 TCP 连接一样经 netd 给它打默认网络的标记。默认网络没有这个地址族时，重新解析服务器地址再问；字面地址解析出来还是它自己，所以只有重连真能用上的地址才算数。结果不是当前连接所在的网络时，等 5 s，期间默认网络回到当前网络就取消，换成别的网络就重新计时；到期后再确认一次，仍然如此就主动断开，立即在默认网络上重连。这种断开不记作失败，也不影响原网络学到的心跳间隔；有心跳在等回应时，先等它有结果。查询失败时最多再试 3 次，之后等下一次网络变化。查询与收发消息并行，不阻塞连接。
- 绕过 VPN：连接前给套接字设 `SO_MARK` 的 protect 位（0x20000），和 `VpnService.protect` 的效果一样，netd 分配 netId 时保留这个位并选物理默认网络。VPN 的中转会多一跳，切换节点时连接会断，还看不出底下是哪个射频，搭车心跳因此失效。域名用 `android_getaddrinfofornetwork` 在物理默认网络上解析，避开 Clash 的 fake-ip。libandroid 只在解析用的子进程里 `dlopen`，常驻进程不加载。没有 VPN 时也打标记，之后开启的 VPN 不会把已有连接的流量拉进去；不过 Android 14 起开关不可绕过的 VPN 时，系统会按 uid 关掉已有 TCP 连接，xpushd 随即直连重连。直连失败时，如果系统给服务器地址选的路由和直连不同，比如全局 VPN，或者只有 VPN 能到的地址（Tailscale），立刻改走系统路由再试一次。判断比较的是实际路由而不是 netId：不可绕过的 VPN 不改套接字的 netId，靠 uid 规则把流量拉进去。401/403 不改走。一条路径以收到 hello_ok 算成功，每条路径各有 20 s 建连加 10 s hello 的预算，开始时各自续 wakelock。不能设 `SO_MARK` 时只走系统选的路由。副作用：开了“始终开启 VPN 并屏蔽无 VPN 连接”时，xpushd 仍会直连。
- 射频 active 事件也可触发提前重试，但仅当连续失败 < 3 次；之后只靠退避和网络变化。两次尝试间隔 ≥ 5 s。
- 握手返回 401/403：停止自动重连，status 显示 `auth_failed`，直到重启或重新加载配置。
- 连上后发 hello（带 epoch 和本地 ack），等 hello_ok（10 s）。

### 3.5 收到消息

1. 持 wakelock。`seq ≤ 本地 ack` → 直接 ack，不弹通知（去重）。按 seq 顺序逐条处理。
2. `allow_packages` 非空且 `to` 不在其中 → ack `err=not_allowed`。
3. 图标：校验 sha 为 64 位 hex；查缓存 `/data/adb/xpush/icons/<sha>.png`，没有则 WS 请求（5 s 超时，超时就不带图标发），下载后校验 sha256。缓存 LRU：≤ 200 个文件且 ≤ 10 MiB。
4. 交给 notifier（10 s 超时）。同一目标包相邻两次发送间隔 ≥ 200 ms（补发时避开系统限流）。
5. 结果：成功或确定性失败（`no_package`、`notifications_disabled`、`channel_disabled`、`not_allowed`、`bad_request`）→ ack（失败带 err）；临时失败（notifier 崩溃/超时/`temporary`）→ 重启 notifier 重试一次，仍失败则不 ack，用长定时 60 s 后重试，最多 5 次，之后 ack `err=gave_up`。
6. ack 后更新本地 ack 并持久化 state.json（临时文件 + fsync + rename）。

### 3.6 notifier 进程管理

- `/system/bin/app_process`，`CLASSPATH=<module_dir>/notifier.dex`，参数 `/system/bin xpush.Notifier`。若环境里缺 `BOOTCLASSPATH`/`DEX2OATBOOTCLASSPATH`/`SYSTEMSERVERCLASSPATH`，从 `/proc/1/environ` 补齐。
- 子进程设 `PR_SET_PDEATHSIG(SIGKILL)`；stderr 持续读出写入日志（防止管道写满死锁）；stdout 只解析结果行，无法解析的行写日志后丢弃。
- 常驻；退出后退避重启（1 s、5 s、30 s）。`oom_score_adj`：xpushd −1000，notifier −800。

### 3.7 控制接口、状态与文件

- 控制接口：抽象 Unix socket `@xpushd`，只接受 uid 0（`SO_PEERCRED`）。命令：`status` → 内存中的状态 JSON；`notify <json>` → 用常驻 notifier 发一条（走与正式消息相同的路径），返回结果。
- 命令行：`xpushd run [--config <path>]`；`xpushd status`、`xpushd notify '<json>'` 通过控制接口与运行中的进程通信，连不上时 `status` 输出 `{"running":false}`。
- 退出码：收到 SIGTERM/SIGINT 正常退出 → 0（service.sh 立即重启，除非存在 disable 文件）；其他错误 → 非 0（退避重启）。
- **状态只在内存里**，不再写 status.json（避免闪存写入和过期数据）。持久化只有 state.json（本地 ack、epoch、各网络心跳状态），变化时写。

| 路径 | 内容 |
|---|---|
| `/data/adb/modules/xpush/` | `bin/xpushd`、`notifier.dex`（0444）、`service.sh`、`action.sh`、`uninstall.sh`、`webroot/` |
| `/data/adb/xpush/config.toml` | 配置（0600，模块升级不覆盖） |
| `/data/adb/xpush/state.json` | 本地 ack、epoch、各网络 T/计数/锁定截止 |
| `/data/adb/xpush/icons/` | 图标缓存 |
| `/data/adb/xpush/xpushd.log`、`service.log` | 日志（1 MiB / 256 KiB 轮转） |

```toml
server = "wss://push.example.com/ws"
token = "<device token>"
# 可选
server_pin = "sha256//…"     # 服务器自签证书时由安装包写入
module_dir = "/data/adb/modules/xpush"
allow_packages = []          # 非空时只允许给这些包发通知
hb_initial = 240
hb_min = 60
hb_step = 120
hb_max_mobile = 1680
hb_max_wifi = 1800
log_level = "info"
```

## 4. notifier

> notifier 现在**每个目标 (pkg, user) 一个进程，以该应用 uid 运行**（由 xpushd fork + setuid 拉起，池上限 4，LRU），全部调用以应用身份进行（`opPkg=pkg`）；小图标默认用应用桌面图标资源。下文中以 root + `opPkg="android"` 代发的描述是早期方案，细节以代码为准。

- Java，`javac --release 11` + d8 → `notifier.dex`；只依赖 Android 框架，隐藏 API 反射调用（按名字 + **参数类型**精确匹配，失败时把候选签名写到 stderr）；JSON 用 `org.json`。
- 启动：保存原始 stdout 专用于协议输出（UTF-8，每行 flush），并把 `System.out` 重定向到 `System.err`；`Looper.prepareMainLooper()`、`ActivityThread.systemMain()`；stdin 读取放在后台线程，主线程 `Looper.loop()`。stdin EOF → 退出。
- 协议：
  - `{"op":"post","seq":N,"m":{…},"icon_path":"…","small_icon_path":"…"}` → `{"seq":N,"ok":true}` / `{"seq":N,"ok":false,"err":"…","msg":"…"}`
  - `{"op":"cancel","seq":N,"m":{"to","collapse_id" 或 "ref","user_id"}}`、`{"op":"ping"}`
  - err 取值：`no_package`、`notifications_disabled`、`channel_disabled`、`bad_request`、`temporary`。
- 发通知：
  - 上下文：系统 Context `createPackageContextAsUser(pkg, CONTEXT_IGNORE_SECURITY, UserHandle.of(user_id))`；uid 用 `getPackageUidAsUser`。按 (pkg, user) 缓存，附带 versionCode + lastUpdateTime，变化或出错时失效重建。
  - 检查：`areNotificationsEnabledForPackage(pkg, uid)` 为 false → `notifications_disabled`；目标渠道 importance 为 NONE → `channel_disabled`。
  - 渠道：id = `xpush_` + 渠道名 SHA-1 前 8 位 hex；`createNotificationChannelsForPackage` 每个 (pkg, user, 渠道) 只调一次（缓存失效后重调）。importance：high→HIGH，default→DEFAULT，low→LOW。
  - tag / id：有 collapse_id → tag `xpush:c:<collapse_id>`、id 0；否则 tag `xpush`、id `seq & 0x7fffffff`。撤回带 `ref` 时按同样的算法用 `ref` 算 id。
  - 发送：`enqueueNotificationWithTag(pkg, "android", tag, id, notification, user_id)`。
  - 点击（安全）：link 的 scheme 为 `file`/`content`/`intent`/`javascript`/`data`（不分大小写）时不用；否则 `Intent(ACTION_VIEW, uri).setPackage(pkg)` + `resolveActivity`，且解析到的 Activity **必须 exported 且无 permission**，否则回退到 `getLaunchIntentForPackage`；都没有就不设 contentIntent。`FLAG_ACTIVITY_NEW_TASK`，`PendingIntent.getActivity(目标包 Context, id 或 tag 哈希, intent, FLAG_IMMUTABLE|FLAG_UPDATE_CURRENT)`。
  - 内容：body 为空则不设正文和 BigTextStyle。`setAutoCancel(true)`、`setShowWhen(true)`。
  - 图标：`BitmapFactory` 先 `inJustDecodeBounds`，按 `inSampleSize` 缩到 ≤ 512 px 再解码；失败就忽略该图标。**禁止 Paint/Canvas 画文字**。默认小图标是直接写像素生成的白色实心圆。
  - Binder 失效（`DeadObjectException`）→ 重新获取服务重试一次，仍失败返回 `temporary`；连续多次则退出，由 xpushd 重启。

## 5. 模块

- `service.sh`：等 `sys.boot_completed=1` **且用户 0 已解锁**（`sys.user.0.ce_available=true`，待真机核实属性名）；token 未填只写日志；守护循环：退出码 0 立即重启，非 0 按 5 s→15 s→60 s→300 s 退避（正常运行 > 10 分钟后复位）；存在 `/data/adb/xpush/disable` 时不启动；`oom_score_adj=-1000`。
- `customize.sh`：`bin/xpushd` 0755、`notifier.dex` 0444、`/data/adb/xpush` 0700、`config.toml` 0600（不存在时从示例复制）。
- `action.sh`：向 xpushd 发 SIGTERM（立即重启），打印状态。
- `uninstall.sh`：停止守护循环和 xpushd；保留 `config.toml`，删除其余状态。
- WebUI：状态（在线、当前网络与 T、各网络 T、搭车/射频已开/兜底/试探心跳次数，以及不单独唤醒射频的心跳占比、重连、消息数、失败原因、最近错误）、配置编辑、测试通知、日志、重启。**所有用户输入都用 base64 传给 shell**，不拼接字符串。
- 打包：`tools/package-module.ps1` → `dist/xpush-<版本>.zip`。

## 6. FCM 接管

让服务器以设备的身份连上 Google 推送（FCM / MCS），把收到的消息经 XPush 转发回手机，由模块以 root 重新注入成 `com.google.android.c2dm.intent.RECEIVE` 广播，目标应用的 Firebase SDK 照常处理。解决国内 GMS 连不上 mtalk、FCM 收不到的问题。默认关闭，按设备开启。

- **凭据**：手机开启时，xpushd 读本机 GMS 的 checkin 凭据——android_id（`dumpsys` 的 GcmService DeviceID）和 security_token（`CheckinService.xml`）——通过 WebSocket 上报服务器。服务器用 `XPUSH_FCM_KEY`（32 字节，AES-256-GCM）加密后存库，AAD 绑定设备名与 android_id。密钥只走环境变量，不写配置文件、不入库；换密钥会导致已存凭据无法解密。
- **接收**：服务器 `internal/fcm` 是手写的 MCS 客户端（proto2 wire 自行编解码，不引第三方 protobuf）。以 `AuthService=ANDROID_ID`、`UseRMQ2` 登录 `mtalk.google.com:5228`，收 `DataMessageStanza`，用累计/选择确认（SelectiveAck）回执，心跳保活。每设备一条连接、一个 worker，断线退避重连；凭据失效（`auth_failed`）熔断，等设备重新上报。
- **过滤与转发**：`category`（目标包）命中系统包（android、gsf、gms.persistent）直接确认丢弃；GMS 自身（`com.google.android.gms`，如查找设备、登录确认）和其余应用一样按规则转发，手机把它注入 GMS 的内部接收器（`GmsIntentOperationService$PersistentInternalReceiver`，带 category）。GMS 收到后多半还要联网向 Google 取具体内容，国内要开着 VPN 才能成功；2026-12-10 真机实测开 VPN 时“查找设备→响铃”经此路径生效。其余默认转发。转发的消息以 `op=fcm` 入队，与普通推送（`op=post`）分开限额、分开去重（按 `persistent_id`）。高优先级消息入队后立即唤醒设备会话；普通（normal）优先级的入队但不唤醒，由设备下一次心跳 `p` 顺带唤醒投递循环一起送出，和 Android 在 Doze 下推迟 normal 消息的做法一致，不额外唤醒射频。按包规则在 `fcm_allow` 表：不转发（直接确认丢弃，计入 filtered）、按优先级（默认）、全部立即（normal 也立即唤醒）。
- **注入**：手机 xpushd 收到 `op=fcm` 消息，用 app_process 以 uid 0 拉起 `xpush.Injector`，向目标包的 `FirebaseInstanceIdReceiver`（或首个匹配的接收器）发 `c2dm` 广播。接收器是否可用只看系统查询的结果，不看 `ActivityInfo.enabled`：那是清单里的默认值，Instagram 等应用在清单里关着、运行时才打开。广播带 `BroadcastOptions` 的临时白名单（`setTemporaryAppAllowlist` 15 s、FGS_ALLOWED、REASON_PUSH_MESSAGING）加 `FLAG_RECEIVER_FOREGROUND`，解除 Doze 对被唤醒应用的网络与前台服务限制；root 满足接收器的 `c2dm.permission.SEND`。注入失败走 `op=fcm` 专用的短退避，不走普通推送的长退避。
- **屏蔽 GMS 自己的连接**：接管开着时 GMS 仍会自己登录 mtalk，每次登录都会把服务器那条连接挤掉（服务器几秒后重连），国内 GMS 还整天连了又断。xpushd 在接管健康时用 iptables 按 GMS 的 uid（每个用户一个）拒绝它连 mtalk：5228–5230 端口一律拒绝，443 只拒绝解析出的 mtalk 和 alt1–8-mtalk 地址（GMS 的备用入口），取守护进程启动以来各网络解析结果的并集，最多保留最近的 64 个（换网后 GMS 可能还拿着上一个网络的地址）。规则在自建链 `XPUSH_GMS`，OUTPUT 里按 uid 跳转；用 REJECT（tcp-reset），本机直接拒绝，不唤醒射频。判定在 `daemon/src/gms.rs`，原则是拿不准就放行：只有服务器在 hello_ok 里声明 `fcm_gms`（会转发 GMS 自身消息、会下发健康变化），且本次连接收到的 `fcm_status_res` 说接管开着、MCS 为 connected，或为 connecting/error 且 `mcs_down_ms` 小于 5 分钟，才新加规则；状态帧缺字段或出现未知状态都算不健康。断线或重连后尚未收到本次连接的状态帧时，只保留已在生效的规则，最多 10 分钟，不新加。设置关闭、接管暂停、凭据失效、服务器 MCS 断开超过 5 分钟、服务器不再声明 `fcm_gms`，都立即撤掉。只挡主用户（`/data/data` 的属主 uid）的 GMS，它持有设备的 MCS 连接，上传的也是它的凭据。规则只在本次连接已确认时新建或更新；新加的规则在应用期间连接断开或换了连接，就当作未确认、立即撤回，不进入宽限；已在生效的规则更新期间连接断开，照常进入宽限；宽限期内也不补建消失的规则。更新规则时原地增删、从不清空链：缺的规则先追加，多余、重复或不认识的再删除，端口规则一直留着，因为 GMS 正是在换网的那一刻重连。任一步失败就整体回滚；撤除时两族都试，确认 OUTPUT 里已没有跳到 `XPUSH_GMS` 的规则才算撤掉，否则状态记为撤除失败，等下一个事件再试，不忙等。iptables 调用带 `-w 5` 和 15 秒超时，改规则期间持短 wakelock。没有周期定时器：只在状态帧、连接变化、规则生效时的网络变化（一串地址、默认路由事件合并成一次）重新判断，射频开关和与默认网络无关的策略路由规则变动不触发；未确认期间挂一个一次性的到期时间。网络变化时更新规则，地址最多每 5 分钟尝试并行解析一次（不论成败），解析完再判断一次；规则数有增加时记一行日志。守护进程每次启动都先按“可能有残留”核对一遍内核规则。守护进程取得单实例锁后、读配置前先清掉残留规则，退出时清掉；监督脚本在守护进程退出后（包括被强杀）运行 `xpushd gms_clear`，卸载脚本也清。设置存在 `state.json` 的 `gms_block`（缺省为开），控制命令 `gms_block_on` / `gms_block_off` 等包含本次改动的那轮判断完成后再返回；`fcm_status` 回包附 `gms`：`block`、`applied`、`reason`、`pending`，以及读 GcmService 得到的 GMS 当前是否连着。服务器的 MCS 连接断开满 5 分钟、每个 worker 首次连上或断后恢复、凭据失效时，服务器把一帧 `fcm_status_res` 挂到这台设备上，随它下次心跳下发，不单独唤醒手机；管理员在后台暂停、恢复或清除接管时立即下发。同一会话的状态帧（控制回包和挂起的状态）由一把锁串行“取快照并发送”，手机不会在新状态之后收到旧快照。凭据读不出（如换了 `XPUSH_FCM_KEY`）按断线退避重试，照样计时通知；接管已暂停或凭据已清除则停止 worker 并通知手机。启动或重启 worker 时先把状态置为 connecting，控制回包不会借用上一代的 connected；被替换的 worker 晚到的状态写入按代次忽略。`gms_clear` 和退出时的同步清理同样以 OUTPUT 无跳转为准，失败时返回非零，监督脚本记入日志。注入 GMS 时只认它的 `PersistentInternalReceiver`，找不到就报 `no_receiver`；发给 GMS 的消息即使带通知字段也注入，不以 GMS 的名义弹通知。
- **能力协商**：hello 握手用 `caps:["fcm"]` 互相声明；只有双方都支持时服务器才下发 `op=fcm`、手机才上报凭据，旧服务端/旧模块不受影响。
- **数据库**（迁移版本 7）：`queue` 加 `op` 列；新增 `fcm_devices`（每设备凭据与开关）、`fcm_allow`（按包规则）、`fcm_stats`（按包按小时的收到/送达/失败/过滤计数，送达和失败在设备确认 `op=fcm` 消息时累加）、`fcm_persistent_ids`（去重）。FCM 消息也写入 `history`（`op=fcm`），概览统计、图表和最近推送只算 `op<>'fcm'` 的 API 推送，记录接口用 `source=api|fcm` 区分。
- **后台与设备端**：管理后台的设备列表显示每台设备的接管状态，设备详情 `#/devices/<id>` 里管理连接、按应用规则、暂停、恢复和清除凭据；概览的“设备与 FCM”卡汇总状态和 24 小时代收量。接管只能在手机模块网页开启：首页的 FCM 卡片显示状态，点开的面板里开启、暂停、恢复、重新同步凭据，并列出服务器回报的按应用 24 小时统计。服务器在 hello_ok 之后紧接着下发一次 `fcm_status_res`，仍在握手这次往返里，不是空闲时主动发包；状态帧带按应用统计，最多 60 个应用，另给 24 小时总数，整帧超过 64 KiB 时去掉按应用明细。手机发的 FCM 控制帧带 `id`，服务器的 `fcm_status_res` 原样带回，并在 hello_ok 的 caps 里声明 `fcm_id`；守护进程据此认领自己那次操作的结果，最近几条带 id 的回包都留着，不会被后到的帧盖掉；同一时间只处理一个改变接管状态的命令。“重新同步凭据”发的 `fcm_creds` 带 `refresh:true`，只在接管仍开启时接受，否则回 `not_enabled`；“恢复接管”带 `resume:true`，只在服务器还留着凭据时接受，被清除后回 `no_creds`。两者都不会在后台清除凭据后把接管重新开起来，只有带隐私确认的首次开启能新建凭据。跳过不支持 FCM 的会话时，服务器把该行的下发标记清零，之后被更高序号的确认带过时记为 `fcm_unsupported`。`xpushd status` 附带缓存的接管状态，`fcm_*` 控制命令最多等 3 秒服务器回包再返回。

## 7. 验收标准

1. 亮屏 3 s 内、深度 Doze 下 10 s 内弹出通知；以目标应用名义显示；标题/正文/图标正确；点击直接打开 link。
2. 目标应用被 NoActive 冻结时，通知照常显示，点击能正常打开。
3. 断网 10 分钟后恢复：消息全部补发、不重复、同一包不触发系统限流。
4. 杀掉 xpushd 或 notifier 后 10 s 内恢复；重启手机解锁后自动连上。
5. `force-idle` 下按域名能解析并连接；真实灭屏静置 30 分钟后下行延迟 ≤ 10 s。
6. 待机 24 h：兜底心跳（不含射频已开时发的）占全部心跳 < 20%；Battery Historian 中 xpushd、notifier 无异常唤醒。
7. 服务器从不主动发包；Wi-Fi 下连接能空闲 ≥ 30 分钟不被中间设备断开。

## 8. 暂不做

- API 推送的 `priority=normal`：v1 不做，API 推送一律立即下发。FCM 代收的普通优先级消息已经按这种方式处理（见第 6 节）：入队不唤醒，随下次心跳下发。它不和累计确认冲突，因为投递循环始终从最小的未发序号往后发，任何一次唤醒都会把排在前面的消息一起发出，不会出现后面的先确认、前面的被一起确认掉。
- 端到端加密。v1：消息确认后服务器立即删除正文。
