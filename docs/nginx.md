# nginx 反代配置（push.example.com）

容器只监听 `127.0.0.1:18900`。TLS 在 nginx 终结。

```nginx
server {
    listen 443 ssl;
    http2 off;                 # WebSocket 走 HTTP/1.1
    server_name push.example.com;

    ssl_certificate     /path/to/fullchain.pem;
    ssl_certificate_key /path/to/privkey.pem;
    ssl_protocols TLSv1.2 TLSv1.3;
    # 重连时复用 TLS 会话，少一个往返、少一次握手计算
    ssl_session_cache   shared:xpush:10m;
    ssl_session_timeout 1d;
    ssl_session_tickets on;

    # 手机长连接：超时必须远大于心跳间隔（最长 60 分钟），否则 nginx 会主动断开空闲连接，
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
}
```

检查要点：
- 不要在 `/ws` 上开 `proxy_buffering`，不要有任何会主动发包的保活配置。
- 如果前面还有 CDN，CDN 的 WebSocket 空闲超时同样必须 ≥ 60 分钟（多数 CDN 做不到，建议不用 CDN）。
