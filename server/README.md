# XPush 服务端

服务端把推送写入 SQLite，通过设备主动建立的 WebSocket 下发。HTTP 成功响应表示消息已经入库。要确认手机是否处理成功，请查看送达统计或对应 seq 的 ack 日志。

服务端**只提供 HTTPS**。快速部署见 [根目录 README](../README.md#快速开始)，本文是配置和运维细节。

## 部署

```sh
mkdir -p /opt/xpush && cd /opt/xpush
curl -fsSLO https://raw.githubusercontent.com/Pandaver/xpush/main/deploy/docker-compose.yml
sudo install -d -o 65532 -g 65532 -m 0700 data
docker compose up -d
```

容器以 UID/GID 65532 运行，绑定挂载的 `data/` 必须归它所有，否则启动时报错（按提示执行 `sudo chown -R 65532:65532 data`）。`data/` 里保存数据库、证书私钥和配置，请整个目录备份。

Compose 读取同目录 `.env` 中的三个变量：

| 变量 | 默认 | 用途 |
|---|---|---|
| `XPUSH_LISTEN` | `8443` | 宿主机发布地址，写法同 Compose 的端口映射左半部分，例如 `443`、`127.0.0.1:18900` |
| `XPUSH_MODE` | 空 | `direct` 或 `proxy`，非空时覆盖配置文件的 `mode` |
| `XPUSH_FCM_KEY` | 空 | FCM 接管的主密钥，32 字节，hex 或 base64；为空时不启用 FCM 接管，见下文“FCM 接管” |

更新：`docker compose pull && docker compose up -d`。从源码构建用 `server/docker-compose.yml`（`docker compose -f server/docker-compose.yml up -d --build`，同样读取上面三个变量）。

> 宿主机有 IPv6、而 Docker 网桥没有启用 IPv6 时，IPv6 客户端的连接经 docker-proxy 转发，服务端看到的来源地址都是网桥网关。这会让登录限速把所有 IPv6 访问者算作同一个地址。需要准确的来源地址时，为 Docker 启用 IPv6，或只开放 IPv4。

## 配置

配置文件可以省略。主程序按 `-config`、环境变量 `XPUSH_CONFIG`、`/data/config.toml` 的顺序确定配置路径；文件不存在时全部使用默认值。数据库 `xpush.db`、证书 `tls.crt`/`tls.key` 和模块模板 `module.zip` 都在配置文件所在目录。需要修改时，从 [`config.example.toml`](config.example.toml) 复制为 `data/config.toml`（属主 65532，权限 0600），改完重启服务。

| 配置项 | 默认值 | 用途 |
|---|---|---|
| `listen` | `:8443` | 容器内 HTTPS 监听地址 |
| `mode` | `direct` | 是否在反代后面：`proxy` 时信任反代传来的 `X-Real-IP`；`direct` 时忽略它 |
| `rate_limit_per_min` | `120` | 每个 API token 在任意连续 60 秒内允许的请求数，超额返回 429 |
| `queue_limit` | `1000` | 每台设备未确认队列的上限，超出时丢弃最旧的 seq |
| `admin_password_hash` | 无 | 可选，由配置文件管理管理员密码，见下文 |
| `update_check` | `true` | 打开后台时向 GitHub 查询新版本，见下文“检查更新” |
| `module_update` | `true` | 允许手机在 root 管理器里检查和下载模块更新，见下文“升级包与自动检查更新” |
| `[[api_tokens]]`、`[[devices]]` | 无 | 可选，启动时导入的凭据。推荐直接在后台创建 |

**`mode`** 只决定客户端地址怎么取（用于登录限速和日志）。`direct` 下服务直接暴露在公网，任何人都能伪造 `X-Real-IP`，所以只看 TCP 连接的对端地址；放在 nginx 后面时设为 `proxy`，信任 nginx 用 `$remote_addr` 覆盖后的 `X-Real-IP`。反代配置见 [nginx 反代](../docs/nginx.md)。

**安装包与访问地址**：后台生成安装包时，服务端会用你打开后台的地址，也就是手机将要连接的地址，实际握手一次：出示的是本服务的自签证书，就在包里写入公钥指纹；是公共 CA 签发的有效证书，比如 nginx 上的正式证书，就不写，手机按 CA 校验。所以从哪个地址打开后台，生成的安装包就连哪个地址。

- 少数网络不支持回环访问，服务器连不回自己的地址时，按地址类型判断：IP 地址写指纹，域名不写，后台会注明“未能确认证书”。
- 这个地址出示的证书既不是本服务的、也不是有效的公共证书，或者不支持手机要求的 TLS 1.3 时，不生成安装包，后台会说明原因；仍可手动配置。

## 证书与公钥指纹

首次启动时，若数据目录里 `tls.crt` 和 `tls.key` 都不存在，服务生成一张 ECDSA P-256 自签证书（有效期 100 年）。之后每次启动都复用这对文件；只有其中一个、无法解析或二者不匹配时拒绝启动，不会覆盖。

手机按**公钥指纹**（pin）校验服务器，即证书公钥 SubjectPublicKeyInfo 的 SHA-256，写作 `sha256//<base64>`，与 `curl --pinnedpubkey` 的格式相同。查看方式：

```sh
docker compose exec xpush xpush-server show-pin
docker compose logs xpush | grep listening     # 日志里的 pin 和 cert_sha256
```

`cert_sha256` 是整张证书的指纹，格式与浏览器证书详情一致，第一次在浏览器里确认证书时可以对照。

- **不要丢失或更换 `tls.key`**。pin 写在每台手机的配置里，换了私钥，所有直连的手机都会拒绝连接，需要重新安装安装包或手动修改 `server_pin`。
- 也可以换成自己的证书，比如有域名时不经过 nginx、直接用正式证书：把证书链和私钥以 PEM 格式放到 `tls.crt`、`tls.key`，重启服务。之后从这个域名生成的安装包按公共 CA 校验、不写公钥指纹，证书续期换了私钥也不影响手机。

## 开启管理后台

首次部署后，在服务启动的 **30 分钟内**打开 `https://<服务器地址>/`，会自动跳转到 `/admin/`。设置页需要填写**初始化口令**，它只在启动日志里：

```sh
docker compose logs xpush | grep setup_token
```

口令防止服务暴露在公网时被别人抢先设置密码，只保存在内存中，每次重启都会更换。首次设置管理员密码后会自动登录。若重置密码前已开启两步验证，设置完成后需用新密码和验证码登录。密码至少 10 个 Unicode 码点，UTF-8 编码最多 1024 字节。错过窗口时，在 Compose 目录执行 `docker compose restart xpush`，然后用新口令重新设置。

用 IP 直连时浏览器会提示证书不受信任，确认 `cert_sha256` 与浏览器显示的证书指纹一致后继续访问即可。

网页设置的密码以 PBKDF2 哈希保存在数据库中，服务重启后继续生效。在后台修改密码需要输入当前密码。修改成功后，当前浏览器取得新会话，其他会话全部失效。

忘记密码时，在 Compose 目录依次执行以下命令，然后在新的 30 分钟窗口内打开后台。重置命令可在服务运行时执行，会清除数据库中的管理员密码和所有管理会话；服务在重启时重新读取密码来源。

```sh
docker compose exec xpush xpush-server reset-admin-password
docker compose restart xpush
```

**使用配置文件管理密码**。配置中的 `admin_password_hash` 优先于数据库密码。启用此项后，密码只能通过配置文件修改。若要在重置后使用网页设置，请在重启前删除该项。要生成配置所需的哈希，在 Compose 目录用 Bash 执行以下命令，输入至少 10 个字符的密码。

```bash
IFS= read -rsp '管理员密码: ' P; echo; printf '%s\n' "$P" | docker compose exec -T xpush xpush-server hash-password; unset P
```

容器未运行时，将管道中的 `docker compose exec -T xpush xpush-server hash-password` 换成 `docker compose run --rm -T xpush hash-password`。把输出放进 `data/config.toml` 顶部的 `admin_password_hash = '…'`，放在任何 `[[...]]` 段之前，然后运行 `docker compose restart xpush`。更换密码哈希并重启后，旧会话失效。

升级时停服备份整个数据目录，再用新版镜像启动。服务会自动把 SQLite 库迁移到当前版本，并在每次启动时导入配置中尚未入库的凭据。数据库保存 API token 的原文，方便在后台再次查看，所以备份的数据目录要和配置文件一样妥善保管。升级前在后台创建的令牌只有哈希，看不到；仍写在配置里的会在启动时补上。设备令牌只保存 SHA-256 和供辨认的前六位。已有记录保留后台设置和作废状态。设备重置后，旧配置不会覆盖新凭据。在后台确认导入后，建议从配置中删除 `[[api_tokens]]` 和 `[[devices]]` 明文段。此后在后台创建、修改和作废凭据均即时生效。回退旧服务须恢复升级前的数据库备份。从 0.3.x 升级的注意事项见 [CHANGELOG](../CHANGELOG.md)。

### 检查更新

打开后台时，服务端向 GitHub 查询 `Pandaver/xpush` 的发布记录。有新版本时，概览顶部出现提示，可以查看各个新版本的更新说明和升级命令，最多列出最近 10 个。服务器卡片的“检查”按钮可以重新查询，距上次查询不到 1 分钟时返回上次的结果。服务端只在后台页面打开时查询，页面一直开着时每小时问一次，不会自己定时访问外网。成功的结果缓存 6 小时，失败的缓存 10 分钟。

- 服务器要经代理访问外网时，在 Compose 文件的 `environment` 里设置 `HTTPS_PROXY`。
- GitHub 对不登录的查询按 IP 限制每小时 60 次。和别人共用出口 IP 时，可能提示查询次数受限，过一阵会自动恢复。
- 不需要这个功能，或不想让 GitHub 看到服务器 IP 时，在 `data/config.toml` 写 `update_check = false` 后重启服务。服务端从此不再访问 GitHub，后台也不显示检查结果。

后台只提示，不会自己升级。升级按上文停服备份数据目录，再拉取新镜像启动。

### 两步验证和通行密钥

在后台“账号安全”页开启两步验证。用验证器 App 扫码并输入当前的 6 位验证码，将返回的 10 个一次性恢复码离线保存。丢了手机时，可用密码加一个恢复码登录。重新生成恢复码后，旧码立即失效。

使用域名和浏览器信任的正式 HTTPS 证书访问后台时，可以添加通行密钥，例如通过 nginx 反代的入口。用通行密钥登录时不要求输入 PIN，安全密钥碰一下即可；手机、电脑系统自带的通行密钥是否再验证指纹、人脸或锁屏密码由系统决定。IP 直连入口支持密码和两步验证。

如果恢复码也丢了，在服务器的 Compose 目录执行以下命令。命令立即关闭两步验证、删除全部通行密钥并注销所有后台登录。怀疑有人动过后台时，请修改管理员密码，再执行此命令并重新登记自己的验证器和通行密钥。

```sh
docker compose exec xpush xpush-server reset-admin-2fa
```

## FCM 接管

FCM 接管让服务器以手机的身份连上 Google 推送，把收到的消息经 XPush 转回手机，再由模块交给目标应用。用法见[使用说明](../docs/usage.md#fcm-接管)，实现见[设计文档](../docs/design.md#6-fcm-接管)。

- **启用**：在 `.env` 写 `XPUSH_FCM_KEY`，例如 `echo "XPUSH_FCM_KEY=$(openssl rand -hex 32)" >> .env`，然后 `docker compose up -d`。也可以用 `XPUSH_FCM_KEY_FILE` 指向一个保存密钥的文件。密钥只从环境变量读取，不写进配置文件和数据库。
- **保管**：各手机的 Google 设备凭据用这个密钥加密后存进数据库。密钥要和 `data/` 一起备份；丢了或换了，已存的凭据就解不开，要到每台手机上重新开启接管。
- **网络**：服务器要能直接连上 `mtalk.google.com` 的 5228 端口，不经 `HTTPS_PROXY`。国内的服务器连不上，要用海外的服务器。
- **开启与管理**：接管只能在手机的模块网页里开启。开启后，后台设备详情里可以看连接状态和按应用的统计，暂停、恢复接管，清除凭据，按应用设置转发方式。
- **日志**：连接的断开原因和时长、每条代收的应用、优先级和序号都记在服务日志里，可以 `docker compose logs xpush | grep fcm` 查看。

## 设备安装包

镜像内置与自身版本配套的模块包（`/usr/local/share/xpush/module.zip`），开箱即可生成安装包。要换成别的版本，把模块包放到数据目录的 `module.zip`（宿主机 `data/module.zip`，容器用户 65532 需要读取权限），它存在时优先使用，且无效时不会回退到内置包。模板最大 32 MiB，根目录的 `module.prop` 须包含 `id=xpush`、`version` 和 1 到 2147483647 之间的整数 `versionCode`，条目名须是规范的相对路径，不能有 `./`、`..` 或重名。替换文件后服务自动读取，无需重启。

后台添加设备或重置令牌时，会同时返回设备令牌和一个 30 分钟有效的一次性下载链接。下载的 ZIP 已写入该设备的令牌和 WebSocket 地址，直连时还有服务器公钥指纹，规则见上文“安装包与访问地址”。首次下载成功后，浏览器可在 2 分钟内再下载两次，且仍受原截止时间限制。设备重置、作废或服务重启都会使原链接失效。链接和下载的 ZIP 都应只交给对应设备的持有人。没有可用模板时，仍可复制令牌手动配置。

直连时，请用 Chrome、Firefox 等浏览器打开下载链接；微信等应用的内置浏览器可能无法从自签证书的网站下载文件。

### 升级包与自动检查更新

升级包是不含令牌的模块包，所有手机共用，装上后保留手机上原来的服务器地址和令牌，升级已经在用的手机不必重置令牌。在后台设备页点“下载升级包”，或点设备卡片上的“可升级到 vX.Y.Z”，用手机扫码或打开链接下载，在 root 管理器里从本地安装，重启手机生效。

从域名和正式证书的入口打开后台时，生成的安装包和下载的升级包会在 `module.prop` 里写入 `updateJson`。此后手机打开 KernelSU、Magisk 或 APatch 管理器的模块列表，管理器就向服务器检查 XPush 的更新；服务器换了新版本的模块包，比如升级了镜像或替换了 `data/module.zip`，模块卡片上就会出现“更新”，点一下即可下载安装，重启手机生效。检查由管理器在打开时进行，手机上的 XPush 不做定时检查，不增加耗电。

- 用自签证书的入口，比如 IP 直连，root 管理器不认，所以从这类入口生成的包不写 `updateJson`。这些手机继续用升级包手动升级。
- 经 nginx 反代时，要把 `/module/` 转发到服务端，见 [nginx 反代](../docs/nginx.md)。
- 已经装着旧版本的手机，`module.prop` 里没有这一行，要先手动装一次升级包或新的安装包，之后才会自动检查。

下面几个地址不需要登录：

| 地址 | 内容 |
|---|---|
| `/module/update.json` | 模块版本号、`versionCode`、升级包地址和更新说明地址，供 root 管理器检查更新 |
| `/module/update.zip` | 升级包。带 `?update_json=1` 时写入指向本服务器的 `updateJson` |
| `/module/changelog.md` | 模块包附带的本版本更新说明 |

它们只提供开源的模块包，不含令牌和密钥，但别人能由此看出这台服务器运行 XPush 及模块版本。不需要时在 `data/config.toml` 写 `module_update = false` 后重启服务：这几个地址返回 404，新生成的安装包不再写 `updateJson`，后台也不显示“下载升级包”。这时升级已在用的手机，可以从 GitHub Releases 下载对应版本的模块包手动安装，它同样不含令牌、保留手机上的配置；点“生成安装包”则会更换令牌。

## HTTP 调用

下面的 Bash 示例在 Compose 目录执行，`curl` 被包装为自动带上 `-k --pinnedpubkey`：自签证书没有 CA 可校验，`-k` 跳过 CA 校验，pin 保证连的是这台服务器。`API_TOKEN` 使用 API 凭据。`/ws` 使用设备凭据，两者均通过 `Authorization: Bearer` 请求头传递。`GET /healthz` 免鉴权。

```sh
BASE=https://127.0.0.1:8443        # 即 XPUSH_LISTEN 的发布地址，反代部署为 https://127.0.0.1:18900
PIN=$(docker compose exec -T xpush xpush-server show-pin)
curl() { command curl -k --pinnedpubkey "$PIN" "$@"; }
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
  -url wss://127.0.0.1:8443/ws -pin "$(docker compose exec -T xpush xpush-server show-pin)" -ping 60s
```

客户端也接受 `-token "$XPUSH_DEVICE_TOKEN"`。`-pin` 只按公钥指纹校验服务器；调试时也可以用 `-insecure` 完全不校验，两者不能同时使用。同一设备的新客户端连接会替换现有连接，联调时可配置单独的设备 ID 和 token。

## 本地验证

在工作树根目录的 PowerShell 执行以下命令。

```powershell
docker run --rm -e CGO_ENABLED=0 -v "${PWD}/server:/src" -w /src golang:1.27.4 go test ./...
docker compose -f server/docker-compose.yml config --quiet
```
