# XPush 使用说明

## 发消息

使用管理员为调用方创建的 API token。忘了的话，可以在后台令牌页点“查看”找回完整值。旧版本在后台创建的令牌只存了哈希，找不回，需要新建一个换上。下面的 `$XPUSH` 代表服务器地址：直连部署是 `https://<服务器IP>:8443`，反代部署是 `https://<域名>`。

```bash
curl -H "Authorization: Bearer <API_TOKEN>" -H 'Content-Type: application/json' \
  -d '{"to":"tv.danmaku.bili","title":"标题","body":"正文","link":"bilibili://video/170001"}' \
  "$XPUSH/api/send"
```

**直连部署**：所有 curl 命令都加上 `-k --pinnedpubkey 'sha256//<公钥指纹>'`。`-k` 跳过 CA 校验，`--pinnedpubkey` 保证连的确实是你的服务器，两者要一起用。指纹在后台概览页可以复制，也可以在服务器的 Compose 目录运行 `docker compose exec xpush xpush-server show-pin`。用其他语言的 HTTP 库时同理：关闭 CA 校验的同时务必自行比对公钥指纹，或者把服务器的 `tls.crt` 设为唯一信任的证书。

常用字段如下，完整列表见 [设计文档](design.md) §2.1。

| 字段 | 说明 |
|---|---|
| `to` | 以哪个应用的名义显示（包名），必填 |
| `title` / `body` | 标题 / 正文 |
| `link` | 点击打开的地址（应用的 scheme 或 https）；不填或无效时打开应用首页 |
| `collapse_id` | 相同值的新通知替换旧通知，也用于撤回 |
| `channel` / `importance` | 通知类别名（默认“推送”）/ `high`、`default`、`low` |
| `icon` / `small_icon` | 先上传的图标名；小图标不填时用应用自己的图标 |
| `ttl` | 手机离线时最多保留多久（秒，默认 7 天） |

也支持表单格式：`curl -H "Authorization: Bearer <API_TOKEN>" -d to=tv.danmaku.bili -d title=你好 "$XPUSH/api/send"`

撤回：`POST /api/cancel`，两种写法：

- 按发送时返回的 `id`：`{"id":"…"}`。还没送到手机的直接从服务器删除，手机不会收到；已经送到的，手机会撤掉这条通知，离线的话上线后撤掉。返回每台设备的结果：`removed` 已从服务器删除，`recalled` 已向手机发撤回，`replaced` 已被同一 `collapse_id` 的新通知替换，`not_delivered` 没有送达过。发送后 7 天内都可以撤回。
- 按 `collapse_id`：`{"to":"…","collapse_id":"…"}`，撤回这个应用下该 `collapse_id` 的通知。

管理后台的“记录”页里也可以直接撤回。
上传图标：`curl -X PUT -H "Authorization: Bearer <API_TOKEN>" --data-binary @logo.png "$XPUSH/api/icons/<名字>"`（PNG ≤ 64 KiB、≤ 512×512）。
查看状态：`GET /api/devices`、`GET /api/stats`（送达数、延迟、失败原因）。设备列表里的 `client` 是手机连接时上报的模块版本、品牌、型号、Android 版本和 root 方案；0.9.0 之前的手机不上报，这一项为 `null`。

## 管理后台

打开服务器地址（如 `https://<服务器IP>:8443/`）会自动进入管理后台。直连部署的证书是服务器自己生成的，浏览器第一次会提示不安全，确认地址无误后选择继续访问。首次部署后，在服务启动的 30 分钟内设置管理员密码，随后即可管理设备。若窗口已过，执行 `docker compose restart xpush` 后再打开页面。已有密码时直接登录。

网页设置的密码可在后台修改，修改后其他会话需重新登录。忘记密码时，执行 `docker compose exec xpush xpush-server reset-admin-password`，再重启服务。配置文件中的 `admin_password_hash` 优先级更高，使用它时请在配置文件中改密；要恢复网页设置，请在重置后、重启前删除该项。[开启管理后台](../server/README.md#开启管理后台)

在“账号安全”页可开启验证器两步验证，或在使用域名和正式证书的入口登记通行密钥。请离线保存一次性恢复码，以便丢失手机后登录。[两步验证和通行密钥](../server/README.md#两步验证和通行密钥)

- 在 Token 页为调用方创建凭据，按需填写允许的包名和过期时间。设置包名限制后，仅允许发送和撤回指定包的推送。
- 设备页的每台手机显示模块版本、机型和 Android 版本，版本比服务器上的模块包旧时会提示“可升级到”，点它下载升级包装上即可，不会更换令牌。服务器关掉了公开更新地址时这个提示不能点，可以从 GitHub Releases 下载模块包手动安装，同样不会更换令牌。点“记录”可以查看这台设备的推送记录。
- 在设备页添加设备，用目标手机扫码或打开下载链接，保存 ZIP，然后在 root 管理器中选择从本地安装。包内已写入服务器地址、该设备的令牌，直连部署时还有服务器公钥指纹。没有可用模板时，可复制这次显示的 token，手动填写手机的 `/data/adb/xpush/config.toml`（直连部署还要填后台显示的 `server_pin`）。
- 下载链接在 30 分钟后或服务重启时失效。重置设备会断开连接、作废旧链接并换发令牌，请在手机上更新配置。作废设备还会清除待送达队列。
- 在图标页上传和删除 PNG，在概览查看送达统计和最新几条消息，在测试推送页发送或撤回消息。
- 在记录页分页查看保留期内的全部推送，按设备、状态、应用筛选，失败原因和撤回结果都在这里，可以直接撤回。记录保留 7 天。
- 有新版本时，概览顶部会提示，可以查看各个新版本的更新说明和升级命令。关掉提示后，同一个版本不再提示。详见[检查更新](../server/README.md#检查更新)。
- 从域名和正式证书的入口生成的安装包，装好后手机能在 root 管理器里检查更新，有新版本时在模块卡片上点“更新”即可。用自签证书连接的手机，比如 IP 直连，不能自动检查，用升级包手动升级。详见[升级包与自动检查更新](../server/README.md#升级包与自动检查更新)。
- 外观默认跟随系统的深浅色。宽屏在侧栏底部、窄屏在顶栏可以改成浅色或深色，选择保存在当前浏览器。

## 手机端

- 状态、配置、测试通知、日志：root 管理器 → 模块 → XPush → WebUI。Magisk 用 KsuWebUIStandalone、MMRL 或 WebUI X 打开。
- WebUI 默认跟随系统的深色模式，直接读取系统设置，不受管理器自身主题的影响；右上角的按钮可以固定为浅色或深色。
- 命令行，需要 root：`/data/adb/modules/xpush/bin/xpushd status`。
- 文件：配置 `/data/adb/xpush/config.toml`，日志 `/data/adb/xpush/xpushd.log`、`service.log`。
- 临时停用：`touch /data/adb/xpush/disable` 后在管理器里点“执行”或重启手机；删除该文件恢复。
- 目标应用必须开着通知权限，否则消息会被记为 `notifications_disabled`。
- 每个目标应用首次收到消息时要启动一个通知进程（约 1–1.5 秒），之后常驻，送达约 0.3 秒；最多同时常驻 4 个应用。

## 服务端

- 更新：在 Compose 目录 `docker compose pull && docker compose up -d`；日志 `docker compose logs -f`。部署与运维见 [服务端说明](../server/README.md)。
- 使用 nginx 反代时，关键是 `/ws` 的 `proxy_read_timeout 7200s`，见 [nginx 反代](nginx.md)。
- 管理后台的设备和 API token 修改即时生效。

## FCM 接管

国内常连不上 Google 的推送服务器，很多应用的 FCM 推送收不到或很滞后。开启 FCM 接管后，由 XPush 服务器以手机的身份连上 FCM，把消息转发回手机，再由模块重新注入给目标应用，相当于用服务器稳定的网络替手机收 FCM。

- **服务端开启**：设置环境变量 `XPUSH_FCM_KEY`（32 字节，hex 或 base64；可用 `openssl rand -hex 32` 生成）后重启服务。该密钥用于加密存储各设备的 Google 凭据，请妥善保管、不要更换。没配置时后台「FCM 接管」页会提示未启用。
- **设备开启**：在手机 root 管理器 → 模块 → XPush → WebUI → 配置里打开「接管 FCM」。模块会把本机的 Google 凭据上报服务器，由服务器建立 FCM 连接，页面上能看到连接状态。
- **管理**：后台**设备页**的每台设备卡片显示 FCM 接管状态；展开卡片里的「FCM 接管管理」可看连接详情和最近 24 小时按应用的转发量，并重连、停用（保留凭据）、删除（清除凭据和规则）、按应用调规则：默认转发所有非系统应用的消息，只过滤明确标为普通（normal）优先级的；可以“停止转发”把某个应用加入黑名单，或“全部优先级”连普通优先级也转发（更费电）。
- **注意**：接管需要手机能读取本机 GMS 凭据（已登录 Google 账号、装有 GMS）。只转发应用的消息，系统级（gms、gsf）不转发。被接管的应用必须开着通知权限，注入的推送才会显示。
