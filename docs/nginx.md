# nginx 反代配置（push.example.com，宝塔）

容器只监听 `127.0.0.1:18900`，TLS 在 nginx 终结。

可以直接用宝塔“反向代理”建站（目标 `http://127.0.0.1:18900`，它会自动带上 WebSocket 升级头），然后：
1. 在“SSL”里申请并开启证书；
2. 在站点“配置文件”里把 `proxy_send_timeout` 和 `proxy_read_timeout` 从默认的 600s 改成 7200s（**必须**）；
3. 可选：加上下面的 TLS 会话复用三行。

**宝塔反代建站后请核对管理路径的两个请求头。** `Host` 应保留外部域名，否则浏览器登录可能返回 403。`X-Real-IP` 应由 nginx 覆盖为 `$remote_addr`，否则按 IP 的登录限速会失效或把多个用户计入同一地址。保持后端端口仅在回环地址发布。

下面是手写配置时的完整参考（`server { … }` 内）：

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

    location = / { proxy_pass http://127.0.0.1:18900; }

    location ^~ /pkg/ {
        access_log off;
        proxy_pass http://127.0.0.1:18900;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_cache off;
        proxy_buffering off;
    }

    location = /admin {
        proxy_pass http://127.0.0.1:18900;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        client_max_body_size 128k;
    }

    location ^~ /admin/ {
        proxy_pass http://127.0.0.1:18900;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        client_max_body_size 128k;
    }

    location = /healthz { proxy_pass http://127.0.0.1:18900; }
```

注意：
- 如果 `ssl_session_cache` 在 http 块里已有同名配置会冲突，删掉这里那一行即可。
- 宝塔“反向代理”生成的配置默认 `proxy_read_timeout 600s`，必须改成 7200s；之后若在界面里重新保存反代设置，要再检查一遍。
- 如果站点开了宝塔防火墙（WAF），其防 CC 规则可能误拦长连接或频繁发送，出问题先对该站点关闭 WAF。
- 不要给这个站点套 CDN（多数 CDN 的 WebSocket 空闲超时远小于 60 分钟）。
- 配好后可以这样验证连通（应返回 401）：`curl -i https://push.example.com/ws`
