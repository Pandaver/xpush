# nginx 反代配置（push.example.com，宝塔）

容器只监听 `127.0.0.1:18900`，TLS 在 nginx 终结。

在宝塔里新建站点 `push.example.com`、申请证书后，把下面两段加进站点配置（`server { … }` 内）：

```nginx
    # TLS 会话复用：手机重连时少一次完整握手
    ssl_session_cache   shared:xpush:10m;
    ssl_session_timeout 1d;
    ssl_session_tickets on;

    # 手机长连接：超时必须远大于最长心跳间隔（60 分钟），否则 nginx 会断开空闲连接，
    # 手机只能频繁心跳，耗电成倍增加
    location = /ws {
        proxy_pass http://127.0.0.1:18900;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_read_timeout 7200s;
        proxy_send_timeout 7200s;
        proxy_buffering off;
    }

    location /api/ {
        proxy_pass http://127.0.0.1:18900;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        client_max_body_size 128k;
    }

    location = /healthz { proxy_pass http://127.0.0.1:18900; }
```

注意：
- 如果 `ssl_session_cache` 在 http 块里已有同名配置会冲突，删掉这里那一行即可。
- 宝塔的“反向代理”功能生成的配置默认 `proxy_read_timeout` 较短，不要用它，按上面手写。
- 不要给这个站点套 CDN（多数 CDN 的 WebSocket 空闲超时远小于 60 分钟）。
- 配好后可以这样验证连通（应返回 401）：`curl -i https://push.example.com/ws`
