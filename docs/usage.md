# XPush 使用说明

## 发消息

使用管理员为调用方创建的 API token。请在创建时保存完整值。

```bash
curl -H "Authorization: Bearer <API_TOKEN>" -H 'Content-Type: application/json' \
  -d '{"to":"tv.danmaku.bili","title":"标题","body":"正文","link":"bilibili://video/170001"}' \
  https://push.example.com/api/send
```

常用字段（完整列表见 `docs/design.md` §2.1）：

| 字段 | 说明 |
|---|---|
| `to` | 以哪个应用的名义显示（包名），必填 |
| `title` / `body` | 标题 / 正文 |
| `link` | 点击打开的地址（应用的 scheme 或 https）；不填或无效时打开应用首页 |
| `collapse_id` | 相同值的新通知替换旧通知，也用于撤回 |
| `channel` / `importance` | 通知类别名（默认“推送”）/ `high`、`default`、`low` |
| `icon` / `small_icon` | 先上传的图标名；小图标不填时用应用自己的图标 |
| `ttl` | 手机离线时最多保留多久（秒，默认 7 天） |

也支持表单格式：`curl -H "Authorization: Bearer <API_TOKEN>" -d to=tv.danmaku.bili -d title=你好 https://push.example.com/api/send`

撤回：`POST /api/cancel`，`{"to":"…","collapse_id":"…"}`。
上传图标：`curl -X PUT -H "Authorization: Bearer <API_TOKEN>" --data-binary @logo.png https://push.example.com/api/icons/<名字>`（PNG ≤ 64 KiB、≤ 512×512）。
查看状态：`GET /api/devices`、`GET /api/stats`（送达数、延迟、失败原因）。

## 管理后台

打开 `https://push.example.com/` 会自动进入管理后台。首次部署后，在服务启动的 30 分钟内设置管理员密码，随后即可管理设备。若窗口已过，执行 `docker compose restart xpush` 后再打开页面。已有密码时直接登录。

网页设置的密码可在后台修改，修改后其他会话需重新登录。忘记密码时，执行 `docker compose exec xpush xpush-server reset-admin-password`，再重启服务。配置文件中的 `admin_password_hash` 优先级更高，使用它时请在配置文件中改密；要恢复网页设置，请在重置后、重启前删除该项。[开启管理后台](../server/README.md#开启管理后台)

- 在 Token 页为调用方创建凭据，按需填写允许的包名和过期时间。设置包名限制后，仅允许发送和撤回指定包的推送。
- 在设备页添加设备，用目标手机扫码或打开下载链接，保存 ZIP，然后在 KernelSU 或 Magisk 管理器中选择从本地安装。包内已写入服务器地址和该设备的令牌。没有可用模板时，可复制这次显示的 token，手动填写手机的 `/data/adb/xpush/config.toml`。
- 下载链接在 30 分钟后或服务重启时失效。重置设备会断开连接、作废旧链接并换发令牌，请在手机上更新配置。作废设备还会清除待送达队列。
- 在图标页上传和删除 PNG，在概览查看最近消息的状态和送达统计，在测试推送页发送或撤回消息。

## 手机端

- 状态、配置、测试通知、日志：KernelSU-Next 管理器 → 模块 → XPush → WebUI。
- 命令行（root）：`/data/adb/modules/xpush/bin/xpushd status`。
- 文件：配置 `/data/adb/xpush/config.toml`，日志 `/data/adb/xpush/xpushd.log`、`service.log`。
- 临时停用：`touch /data/adb/xpush/disable` 后在管理器里点“执行”（或重启）；删除该文件恢复。
- 目标应用必须开着通知权限，否则消息会被记为 `notifications_disabled`。
- 每个目标应用首次收到消息时要启动一个通知进程（约 1–1.5 秒），之后常驻，送达约 0.3 秒；最多同时常驻 4 个应用。

## 服务端

- 部署目录 `/opt/xpush/server`，`docker compose up -d --build` 更新；日志 `docker compose logs -f`。
- nginx（宝塔）要求见 `docs/nginx.md`，关键是 `/ws` 的 `proxy_read_timeout 7200s`。
- 管理后台的设备和 API token 修改即时生效。
