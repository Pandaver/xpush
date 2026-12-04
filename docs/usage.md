# XPush 使用说明

## 发消息

接口 token 在服务器 `/opt/xpush/server/data/config.toml` 的 `[[api_tokens]]` 里（不要外传）。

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
- 新增设备：在 config.toml 加一段 `[[devices]]`（`openssl rand -hex 32` 生成 token），重启容器，再把 token 写进那台手机的 `/data/adb/xpush/config.toml`。
