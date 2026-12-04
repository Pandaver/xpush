# XPush 服务端

服务端把推送写入 SQLite，通过设备主动建立的 WebSocket 下发。HTTP 成功响应表示消息已经入库。要确认手机是否处理成功，请查看送达统计或对应 seq 的 ack 日志。

## 配置和启动

在 Linux 主机进入 `server/`。首次部署时创建数据目录，从模板复制配置。容器使用 UID/GID 65532，需要对绑定挂载的目录有写权限。

```sh
sudo install -d -o 65532 -g 65532 -m 0700 data
sudo install -o 65532 -g 65532 -m 0600 config.example.toml data/config.toml
openssl rand -hex 32
openssl rand -hex 32
sudoedit data/config.toml
```

如需从配置导入凭据，把生成的两个值分别填入 `[[api_tokens]]` 和 `[[devices]]`。每个 token 使用独立的 32 字节随机数，编码为 64 位十六进制。也可以删除示例中的两段表，在管理后台创建凭据。API 名称和设备 ID 各自唯一，token 在整份配置中唯一。

| 配置项 | 默认值 | 用途 |
|---|---|---|
| `listen` | `:8080` | 容器内 HTTP 监听地址 |
| `rate_limit_per_min` | `120` | 每个 API token 在任意连续 60 秒内允许的请求数，超额返回 429 |
| `queue_limit` | `1000` | 每台设备未确认队列的上限，超出时丢弃最旧的 seq |

主程序按 `-config`、环境变量 `XPUSH_CONFIG`、`/data/config.toml` 的顺序选择配置文件。数据库 `xpush.db` 位于配置文件所在目录。修改配置后重启服务。

```sh
docker compose up -d --build
curl -fsS http://127.0.0.1:18900/healthz
docker compose logs -f xpush
```

镜像可在 linux/arm64 和 linux/amd64 上构建。Compose 仅将 HTTP 发布到宿主机回环地址的 18900 端口。公网客户端使用 TLS 域名，反代的 WebSocket 空闲超时需要覆盖手机的最长心跳间隔。[Nginx 配置](../docs/nginx.md)

## 开启管理后台

首次部署后，在服务启动的 **30 分钟内**打开 `https://<域名>/`，会自动跳转到 `/admin/`。设置管理员密码后会自动登录。密码至少 10 个 Unicode 码点，UTF-8 编码最多 1024 字节。错过窗口时，在 Compose 目录执行 `docker compose restart xpush`，然后重新打开页面。

网页设置的密码以 PBKDF2 哈希保存在数据库中，服务重启后继续生效。在后台修改密码需要输入当前密码。修改成功后，当前浏览器取得新会话，其他会话全部失效。

忘记密码时，在 Compose 目录依次执行以下命令，然后在新的 30 分钟窗口内打开后台。重置命令可在服务运行时执行，会清除数据库中的管理员密码和所有管理会话；服务在重启时重新读取密码来源。

```sh
docker compose exec xpush xpush-server reset-admin-password
docker compose restart xpush
```

**使用配置文件管理密码（可选）**。配置中的 `admin_password_hash` 优先于数据库密码。启用此项后，密码只能通过配置文件修改。若要在重置后使用网页设置，请在重启前删除该项。要生成配置所需的哈希，在 Compose 目录用 Bash 执行以下命令，输入至少 10 个字符的密码。

```bash
IFS= read -rsp '管理员密码: ' P; echo; printf '%s\n' "$P" | docker compose exec -T xpush xpush-server hash-password; unset P
```

容器未运行时，将管道中的 `docker compose exec -T xpush xpush-server hash-password` 换成 `docker compose run --rm -T xpush hash-password`。把输出放进 `data/config.toml` 顶部的 `admin_password_hash = '…'`，放在任何 `[[...]]` 段之前，然后运行 `docker compose restart xpush`。更换密码哈希并重启后，旧会话失效。

升级时停服备份整个数据目录，再用新版镜像启动。服务会将旧 SQLite 库迁至版本 2，并在每次启动时导入配置中尚未入库的凭据。数据库只保存 token 的 SHA-256 和供辨认的前六位。已有记录保留后台设置和作废状态。设备重置后，旧配置不会覆盖新凭据。在后台确认导入后，建议从配置中删除 `[[api_tokens]]` 和 `[[devices]]` 明文段。此后在后台创建、修改和作废凭据均即时生效。回退旧服务须恢复升级前的数据库备份。

## 设备安装包

把支持 `preset.toml` 的通用模块包放在配置文件同目录的 `module.zip`。默认挂载位置是宿主机 `data/module.zip`、容器内 `/data/module.zip`，容器用户 65532 需要读取权限。模板最大 32 MiB，根目录的 `module.prop` 须包含 `id=xpush`、`version` 和整数 `versionCode`。更新模块时，用新文件替换旧文件，服务会自动读取，无需重启。

后台添加设备或重置令牌时，会同时返回设备令牌和一个 30 分钟有效的一次性下载链接。下载的 ZIP 已写入该设备的令牌和 WebSocket 地址。首次下载成功后，浏览器可在 2 分钟内再下载两次，且仍受原截止时间限制。设备重置、作废或服务重启都会使原链接失效。链接和下载的 ZIP 都应只交给对应设备的持有人。没有可用模板时，仍可复制令牌手动配置。

## HTTP 调用

下面的 Bash 示例在宿主机执行。`API_TOKEN` 使用 API 凭据。`/ws` 使用设备凭据，两者均通过 `Authorization: Bearer` 请求头传递。`GET /healthz` 免鉴权。

```sh
BASE=http://127.0.0.1:18900
read -rsp 'API token> ' API_TOKEN; echo
AUTH="Authorization: Bearer $API_TOKEN"

curl -fsS -X PUT "$BASE/api/icons/build" -H "$AUTH" \
  -H 'Content-Type: image/png' --data-binary @build.png

curl -fsS "$BASE/api/send" -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"device":"mi14","to":"com.example.app","title":"构建完成","body":"版本 42 已就绪","icon":"build","collapse_id":"build-status","ttl":3600}'

curl -fsS "$BASE/api/send" -H "$AUTH" --data-urlencode 'to=com.example.app' \
  --data-urlencode 'title=收到新的推送' --data-urlencode 'channel=推送'

curl -fsS "$BASE/api/cancel" -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"device":"mi14","to":"com.example.app","collapse_id":"build-status"}'

curl -fsS "$BASE/api/devices" -H "$AUTH"
curl -fsS "$BASE/api/stats" -H "$AUTH"
```

- `send` 必填 `to` 和 `title`。字符上限按 Unicode 码点计，标题 256、正文 4096、链接 2048、渠道名 40、合并 ID 64。默认渠道为“推送”，`importance` 可选 `high`（默认）、`default` 或 `low`。`user_id` 默认 0。`link` 由手机按目标应用和 URI 安全规则解析。
- `ttl` 单位为秒，默认 604800。取 0 表示立即过期。省略 `device` 时，在一个事务中向全部有效设备入队。响应包含请求 UUID 和各设备的 seq，例如 `{"id":"<uuid>","seqs":{"mi14":12}}`。
- `cancel` 必填 `to` 和 `collapse_id`，可指定 `user_id` 和 `device`。撤回与通知共用队列和序号。合并键为设备、包名和非空 `collapse_id`，与 `user_id` 无关。
- 图标名由 1 至 64 个 ASCII 字母、数字、点、下划线或连字符组成。上传完整 PNG，最大 64 KiB，宽高各不超过 512 像素。响应 `sha` 为图标原始字节的 SHA-256。`icon` 和 `small_icon` 填已上传的名称。入队时固定 SHA，替换同名图标后仍可按旧 SHA 取图。

## 确认、统计和日志

`hello_ok` 始终携带当前数据库的 epoch。重连时，服务端采纳同 epoch 或空 epoch 的累计 ack。客户端带来的非空 epoch 与数据库不同时，服务端忽略这次 ack，从当前队列的第一条开始补发。设备序号跨服务重启保留，丢弃、过期和合并都可能产生间隔。一个设备同时只有一条活跃连接。

两小时读超时用于回收死连接，写超时为 10 秒。WebSocket 关闭压缩。服务端仅下发队列消息或响应设备请求，空闲时不发送探测帧，TCP 监听器也关闭 keepalive。

| 接口或日志 | 读数 |
|---|---|
| `/api/devices` | `devices` 按 ID 升序列出有效设备及名称。`connected_since` 和 `last_heartbeat` 是 Unix 毫秒。`pending` 为尚未过期的未确认条数。`heartbeats_24h` 为近 24 小时心跳数，`avg_interval_ms` 为该窗口内心跳与同一连接上前一次心跳的平均间隔。无样本时返回 `null`。 |
| `/api/stats` | 最近 24 小时内，`sent` 按每个目标设备的入库条数计，`delivered` 按成功 ack 条数计。`failures` 按手机上报原因分组。`latency_ms` 对成功 ack 计算从入库到确认的 p50、p95 和最大值，百分位采用最近秩，无样本时为 `null`。 |
| JSON 日志 | stdout 输出连接 ID、断开原因和持续时长、入库、下发、确认及丢弃原因。`heartbeat.since_activity_ms` 是本次心跳距上一次收发的空闲时长，`interval_ms` 是同连接的心跳间隔。消息标题和正文不进入服务端日志。 |

`ack.err` 仅归于该帧的 seq。累计确认和正文删除在同一事务完成，统计表保留设备、序号、时间、结果、目标包名和发送 token ID。服务启动时及之后每小时清理过期队列、失效会话和超过 7 天的统计。下发前也检查过期时间。

## 模拟手机

测试客户端会打印收到的消息、发累计 ack、按 `-ping` 的间隔发 `p`、自动请求消息引用的图标并校验 SHA。`-icon <sha>` 可单独测试取图，`-ping 0` 可观察空闲连接。客户端退出时保留在服务器中的未确认消息会在下次连接后重发。测试重连可以显式传入 `-epoch` 和 `-ack`。

```sh
read -rsp 'Device token> ' XPUSH_DEVICE_TOKEN; echo
export XPUSH_DEVICE_TOKEN
docker compose exec -e XPUSH_DEVICE_TOKEN xpush xpush-client \
  -url ws://127.0.0.1:8080/ws -ping 60s
```

客户端也接受 `-token "$XPUSH_DEVICE_TOKEN"`。同一设备的新客户端连接会替换现有连接，联调时可配置单独的设备 ID 和 token。

## 本地验证

在工作树根目录的 PowerShell 执行以下命令。

```powershell
docker run --rm -e CGO_ENABLED=0 -v "${PWD}/server:/src" -w /src golang:1.27.4 go test ./...
docker compose -f server/docker-compose.yml config --quiet
```
