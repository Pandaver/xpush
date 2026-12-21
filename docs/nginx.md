# nginx 反代

有域名、想让 nginx 持正式证书（例如 Let's Encrypt）对外时使用反代模式。只有公网 IP 时不需要 nginx，见 [README](../README.md#快速开始)。

服务端始终只提供 HTTPS。反代模式下容器只发布到宿主机回环地址，nginx 反代到 `https://127.0.0.1:18900`；nginx 默认不校验上游证书，所以服务端的自签证书不影响反代。

## 1. 服务端

在 Compose 目录的 `.env` 里写：

```sh
XPUSH_LISTEN=127.0.0.1:18900
XPUSH_MODE=proxy
```

然后 `docker compose up -d`。`XPUSH_MODE=proxy` 让服务端信任 nginx 传来的 `X-Real-IP`，登录限速和下载日志按真实客户端地址计算；不设时这个请求头会被忽略，因为服务直接暴露在公网时任何人都能伪造它。

从域名打开后台生成的安装包不写公钥指纹，手机按公共 CA 校验 nginx 的证书。服务端生成安装包前会经这个域名握手一次确认证书有效，并要求支持 TLS 1.3（手机只支持 1.3），不满足时后台会提示。

> 也可以同时对外开放容器端口（`XPUSH_LISTEN=18900`）作为 IP 直连入口：从 `https://<IP>:18900` 打开后台生成的安装包走直连、带公钥指纹，从域名打开的走 nginx。这种情况下 `mode` 保持 `direct`，否则直连访问者可以伪造 `X-Real-IP`。

## 2. nginx

**关键：`/ws` 的 `proxy_read_timeout` 和 `proxy_send_timeout` 必须远大于手机最长 30 分钟的心跳间隔**，否则 nginx 会断开空闲连接，手机只能频繁心跳，耗电成倍增加。

在已配置好 443 和证书的站点 `server { … }` 里加：

```nginx
    # TLS 会话复用：手机重连时少一次完整握手
    ssl_session_cache   shared:xpush:10m;
    ssl_session_timeout 1d;
    ssl_session_tickets on;

    location = /ws {
        proxy_pass https://127.0.0.1:18900;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_read_timeout 7200s;
        proxy_send_timeout 7200s;
        proxy_buffering off;
    }

    location /api/ {
        proxy_pass https://127.0.0.1:18900;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        client_max_body_size 128k;
    }

    location ^~ /pkg/ {
        access_log off;
        proxy_pass https://127.0.0.1:18900;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_cache off;
        proxy_buffering off;
    }

    location ^~ /module/ {
        proxy_pass https://127.0.0.1:18900;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_buffering off;
    }

    location = /admin {
        proxy_pass https://127.0.0.1:18900;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        client_max_body_size 128k;
    }

    location ^~ /admin/ {
        proxy_pass https://127.0.0.1:18900;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        client_max_body_size 128k;
    }

    location = / { proxy_pass https://127.0.0.1:18900; }
    location = /healthz { proxy_pass https://127.0.0.1:18900; }
```

要求：

- `Host` 必须原样保留浏览器访问时的主机名和端口，所以用 `$http_host`；`$host` 会丢掉非 443 的端口号。后台按它校验 `Origin`，安装包里的服务器地址也取自它；不对时浏览器登录会返回 403。
- `X-Real-IP` 必须由 nginx 用 `$remote_addr` 覆盖，不能透传客户端发来的值。
- `/module/` 是 root 管理器检查和下载模块更新的地址，不转发的话手机不能在管理器里自动检查更新，后台的升级包也下载不了。
- 如果 `ssl_session_cache` 在 http 块里已有同名配置会冲突，删掉这里那一行。
- 用 Caddy、Traefik 等其他反代时，要关闭对上游证书的校验，它们默认会校验，而服务端是自签证书，并让 `/ws` 走 HTTP/1.1。
- 不要给这个站点套 CDN：多数 CDN 的 WebSocket 空闲超时远小于 30 分钟。站点的 WAF / 防 CC 规则可能误拦长连接，出问题先对该站点关闭。

配好后验证，应返回 401：

```sh
curl -i https://push.example.com/ws
```

## 宝塔面板

可以直接用“反向代理”建站，目标 URL 填 `https://127.0.0.1:18900`，它会自动带上 WebSocket 升级头，然后：

1. 在“SSL”里申请并开启证书；
2. 在站点“配置文件”里把 `proxy_read_timeout`、`proxy_send_timeout` 从默认的 600s 改成 7200s，**必须改**。之后若在界面里重新保存反代设置，要再检查一遍；
3. 核对 `Host` 和 `X-Real-IP` 两个请求头符合上面的要求。

## 从 v0.3 升级

v0.4.0 起服务端只提供 HTTPS，容器内端口从 8080 改为 8443。升级时：

1. 把 nginx 里所有 `proxy_pass http://127.0.0.1:18900` 改成 `https://`；
2. `.env` 写上 `XPUSH_LISTEN=127.0.0.1:18900` 和 `XPUSH_MODE=proxy`；
3. 如果 `data/config.toml` 里写了 `listen = ":8080"`，删掉这一行或改成 `:8443`；
4. `docker compose up -d`，`nginx -t && nginx -s reload`。

已安装的手机不需要改动。
