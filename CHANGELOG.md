# 更新记录

版本号同时用于服务端镜像（`ghcr.io/pandaver/xpush:<版本>`）和手机模块（`xpush-v<版本>.zip`）。

## [0.4.0] - 2026-12-04

首个公开版本。

### 新增
- **公网 IP 直连部署**：服务端只提供 HTTPS，首次启动自动生成自签证书（`data/tls.crt`、`data/tls.key`）。直连时后台生成的安装包写入服务器公钥指纹（`server_pin`），手机只认这台服务器的公钥，不依赖 CA。
- 安装包按访问地址决定连接方式：服务端对打开后台用的地址握手一次，自签证书写入公钥指纹，公共证书不写；同一台服务器可以同时提供 IP 直连和域名反代两个入口。
- `mode = "direct" | "proxy"`（或环境变量 `XPUSH_MODE`）：`proxy` 时信任 nginx 传来的 `X-Real-IP`。
- 首次设置管理员密码需要输入启动日志里的一次性**初始化口令**，防止服务暴露在公网时被别人抢先设置。
- `xpush-server show-pin` 输出公钥指纹；后台概览页显示运行模式、公钥指纹和证书指纹；curl 示例自动带上 `--pinnedpubkey`。
- 镜像内置配套的模块包，`data/module.zip` 不存在时使用内置模板，后台开箱即可生成安装包。
- 手机端支持 `server_pin`，WebUI 可编辑并显示证书校验方式。
- 管理后台加上 GitHub 链接。
- GitHub Actions：CI 检查；打标签后自动发布模块包到 Releases、双架构（amd64、arm64）镜像到 GHCR。

### 变更
- 容器内监听端口从 8080 改为 **8443**（HTTPS），不再提供明文 HTTP。
- 配置文件可以省略，缺省时全部使用默认值，凭据在后台创建。
- 安装包里的服务器地址一律为 `wss://`；后台只接受 HTTPS 的 `Origin`。

### 从 0.3.x 升级
- **用 nginx 反代的部署**：nginx 的 `proxy_pass` 全部改成 `https://127.0.0.1:18900`；Compose 目录的 `.env` 写 `XPUSH_LISTEN=127.0.0.1:18900` 和 `XPUSH_MODE=proxy`；`data/config.toml` 里如果有 `listen = ":8080"`，删掉或改为 `:8443`。详见 [nginx 反代](docs/nginx.md#从-v03-升级)。
- 已安装的手机无需改动；模块升级到 v0.4.0 后才支持 `server_pin`。
