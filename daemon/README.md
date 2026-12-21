# xpushd

xpushd 在 Android 上以 root 运行，维持一条 TLS 1.3 WebSocket 连接，按设备序号把消息交给常驻 notifier。进程使用单线程 Tokio runtime，另有一条负责唤醒交接的线程。稳定在线、没有通知或外部事件时，唯一的定时来源是下一次兜底或试探心跳。

## 构建与测试

在仓库根目录用 PowerShell 执行以下命令。加 `-Test` 会先在同一镜像的 x86_64 Linux 环境运行测试，再构建 Android release。

```powershell
.\tools\build-daemon.ps1 -Test
```

输出为 `dist/xpushd`。镜像使用 Debian 官方 Rust 1.90、NDK r27d、Android API 34 的 AArch64 Clang 和 NDK 的 `llvm-ar`。链接时将 ELF 段按 16 KiB 对齐。Cargo registry 和 target 使用 Docker 命名卷，依赖版本见 `Cargo.lock`。测试在本地回环地址启动 mock WebSocket 服务，执行真实的协议和断线重连流程。网络事件、长时钟、wakelock 和通知执行器可替换。另有测试直接使用 Linux timerfd、route netlink、socket 过滤器和带管道的子进程。

## 唤醒点一览

“唤醒”包含让已阻塞线程变为可运行的事件。表中频率指每台设备。外部输入没有固定频率上限时，同时列出它能触发的动作上限。

| 来源 | 触发条件 | 频率或截止 | wakelock |
|---|---|---|---|
| 心跳 timerfd | 在线且没有待回的心跳，达到最后一次收发后的 T；试探用 T 加一个步长并受上限约束 | 默认 T 初值 240 s、下限 60 s，步长 120 s；上限蜂窝 1680 s、Wi-Fi 1800 s、其他 600 s。任一数据收发推迟截止 | 交接线程写 `xpushd_rx`；发出心跳至收到 P 或失败持 `xpushd`；兜底心跳收到 P 后，本网络的射频事件还没到时再持至多 1 s，用来判断射频是否已开 |
| 重连 timerfd | 建连失败或连接关闭；401/403 取消自动尝试 | 5、15、60、300、900 s，之后每 900 s；非试探兜底失败立即尝试，两次尝试起点至少相距 5 s | 退避期间释放，触发后交接并在建连期间持锁 |
| 消息重试 timerfd | notifier 临时失败，重新启动后再试一次仍然失败 | 之后每 60 s 一次，最多 5 次；最终 ACK 带 `gave_up`。有未决消息时阻止更高序号越过它 | 长等待释放，操作阶段持锁 |
| notifier 重启退避 | 目标进程异常退出后又收到该目标的请求 | 退避依次为 1、5、30 s，之后封顶。收到请求时，只有剩余退避时间会注册 timerfd；有效响应后复位 | 等待期间释放工作锁，启动和执行请求时持锁 |
| WS socket | TCP 接收、关闭、错误、进行中的非阻塞写变为可写，包括消息、P、图标和握手 | 由实际流量与内核就绪事件决定；默认关闭 TCP keepalive。一个会话至多有一个待回心跳 | 独立 epoll 监听可读边沿。主循环取得工作锁后立即释放交接锁，交接锁本身有 5 s 超时 |
| 射频 uevent | 内核 kobject 事件通过 socket 过滤器；用户态核对子系统、active 状态及接口映射 | 原始事件由内核决定。一个连接同一秒最多处理一次合格搭车判断，只有空闲达到 `max(60 s, 0.75·T)` 才发。离线连续失败达到 3 次后，射频事件不能提前重连 | 过滤和忽略事件时无锁；发心跳或实际重连时持锁 |
| 网络地址、默认路由、策略规则 | route netlink 组播。已连接时按 socket 本地地址重新查接口，地址消失则断开；离线时网络变化可结束退避 | 路由系统事件驱动，连接尝试仍受 5 s 下限约束；按需查询地址、路由、邻居、规则，不轮询 | 接收组播无锁；接口识别持锁，整组查询上限 2 s |
| DNS、TCP、TLS/WS、hello | 开始连接后的解析子进程管道、socket 就绪、子进程退出或阶段超时 | 每次连接按需解析域名，IP 字面量直接连接。DNS 5 s、TCP 5 s、TLS+WS 10 s，合计最多 20 s；hello/hello_ok 再限 10 s | 全程持锁 |
| 短协议截止 | 等待 P、图标、WS 写完成、notifier 回复 | P 10 s，图标 5 s，单次 WS 写和 notifier 事务各 10 s。收到结果即撤销对应截止 | 待处理事务持锁 |
| 同包发送间隔 | 上次向同一包发请求距今不足 200 ms | 仅等待剩余时间；同包最多每 200 ms 开始一次发送，正式消息与控制命令共用同一限流点 | 持锁 |
| notifier 管道、退出通知 | stdout/stderr 可读、stdin 可写、子进程退出产生 SIGCHLD | 子进程按行输出或退出时触发；无健康检查定时器。stderr 持续排空，超长行截断后继续读取 | 普通诊断输出无锁；正在执行的请求持锁 |
| 控制 socket | 客户端连接、发命令或等待读取响应 | 每次 CLI 或 WebUI 请求触发，最多 16 个 root 客户端同时处理；读命令和写结果各限 5 s。WebUI 打开期间自身的状态刷新也会唤起进程 | 检查凭据无锁；读写请求持锁；notify 走同一发送流程 |
| 信号和线程退出 | SIGTERM、SIGINT、SIGHUP 或交接线程收到退出 eventfd | 每个外部信号或关闭操作一次。进程内队列和 oneshot 只在已有工作交接时就绪 | 无专用锁 |

所有长截止时间共用**一个**绝对、单次触发的 timerfd。注册表只把最早截止写入内核，取消或完成后重新选取，全部取消就撤防。`CLOCK_BOOTTIME_ALARM` 创建失败时使用 `CLOCK_BOOTTIME`，写警告并在 status 中报告；降级时钟在深睡中计时，系统另因醒来后才能处理到期事件。工作锁在引用数从 0 变为 1 时写入 30 s 超时，最后一个 guard 释放时解锁。多项工作重叠超过 10 s 时在下一项工作开始时续期，续期无需定时器。

交接线程按设计注册 `EPOLLIN | EPOLLET | EPOLLWAKEUP`，在 socket 或 timerfd 就绪时写入 5 s 的 `xpushd_rx`。Linux 手册对防止再次休眠的保证要求清除 `EPOLLET` 并具备 `CAP_BLOCK_SUSPEND`。因此该组合在目标内核从硬件唤醒到用户态接锁的覆盖程度，须由深度 Doze 下行实验确认。[epoll_ctl(2)](https://man7.org/linux/man-pages/man2/epoll_ctl.2.html)

## 模块与状态

| 文件 | 职责 |
|---|---|
| `main.rs`、`control.rs` | flock、信号、单线程运行时、抽象 Unix socket `@xpushd`、SO_PEERCRED 双向检查 |
| `clock.rs`、`wakelock.rs`、`wakeup_thread.rs` | BOOTTIME 毫秒、共用 alarm、引用计数、epoll 接力 |
| `netmon.rs`、`uevent.rs` | 按本地 IP 找接口，查该接口默认网关 MAC 和 fwmark 对应表，过滤射频事件 |
| `heartbeat.rs` | 纯状态机，计算兜底、搭车、试探、超时证据、锁定和退避，无 I/O |
| `conn.rs`、`protocol.rs` | bionic DNS、共享 TLS 会话缓存、hello/epoch、串行 WS 写入、读帧及累计 ACK |
| `delivery.rs`、`icons.rs` | 包名单、图标请求与 SHA-256、按序交付、确定性错误和临时重试；图标缓存最多 200 个、10 MiB |
| `notifier.rs` | 补齐 classpath、拉起 app_process、PDEATHSIG、OOM 分值、协议管道、同包间隔与崩溃恢复 |
| `state.rs`、`log.rs` | 内存状态、原子持久化和 1 MiB 文件日志轮转，保留一份 `xpushd.log.1` |

`rmnet*` 和 `ccmni*` 共用 `mobile`。Wi-Fi 优先使用 `wifi:<网关 MAC>`，邻居记录缺失时用 `wifi`；其他接口使用接口名。按低 16 位 netId 匹配策略规则并从表号减 1000 得到 ifindex。无法映射的标签只在当前连接位于 mobile 时接受。射频监听从 sysfs 解析 idletimer 设备路径，用 socket BPF 在进入用户态前过滤；路径不可读时按 change 动作粗筛，装载过滤器失败时仍可在用户态识别事件。[Android 内核 idletimer 实现](https://android.googlesource.com/kernel/common/+/58dd6e42a8f9a0bfd47e5a5ba5fd2b4276381f58/net/netfilter/xt_IDLETIMER.c)

每个网络在同一 T 上取得三次成功后可以试探，兜底和搭车都算。心跳失败后，15 s 内在同一网络重新完成 hello 才构成超时证据，换网或重连失败清零成功数和证据。试探的证据维持 T，第一次锁定试探 1 天，试探成功前再失败锁定 7 天。普通心跳要连续两次证据才下调：第二次必须是第一次证据重连上的连接的第一次心跳，它至少等到第一次失败时的空闲（不超过 T）才发，搭车也不提前；中间心跳成功、连接因别的原因断开、换网络键或守护进程重启都清零。等 P 时服务器正常关闭或协议错误不算证据。下调到 B − ⌈B/4⌉（不低于下限），B 取 T 与第二次心跳发出时空闲秒数的较小者，T 确实变小时锁定 1 天，不缩短已有的锁。空闲比它的间隔（T 或试探目标）多出 60 s 以上的心跳来自晚到的闹钟，不算证据，试探也不计失败。在途连接换了网络键时沿用原空闲计时，等 P 的心跳保留期限但不计入学习。state.json 的 `heartbeat_rules` 低于当前版本时清掉锁定、证据和试探失败数，T 和成功数保留。进程内用 BOOTTIME 计算期限，state.json 附上 boot ID 和 Unix 截止秒。重启守护进程沿用本次开机的 BOOTTIME，跨手机重启时按 Unix 截止恢复剩余时间，最多恢复 7 天。

收到 hello_ok 后先持久化 epoch 切换，再消费补发。已确认的 seq 直接回 ACK；确定性错误在 ACK 的 `err` 中返回。ACK 发送成功后按“临时文件、文件 fsync、rename、父目录 fsync”推进本地序号。等待图标或 notifier 时继续读取同一 WS，包括 P 与后续补发。若补发填满 1024 个待处理位置，先确认已缓冲的前缀，再重连取余下消息。连接在通知执行中断开时，进程保留该 epoch/seq 的在途结果，补发可接续。

## 调试与验收

控制命令和服务器消息共用最多四个 notifier。每次按包名查询 `/data/system/packages.list`，用 Android 用户号计算 UID；同包的双开用户单独占用一个进程。首次请求启动进程，池满时回收最久未用的进程。`status.notifiers` 列出存活进程的 `pkg`、`user`、`uid`、`pid` 和 `last_used_at`（Unix 秒）。

启动时将 dex 原子安装到 `/data/local/tmp/xpush/notifier.dex`，内容和权限正确就复用。子进程的 CLASSPATH 通过已打开的目录描述符指向这份 dex。每个子进程另有两个只读内存文件，分别接收当前消息的大图标和小图标；持久图标缓存仍在 root 私有目录。

- 默认配置为 `/data/adb/xpush/config.toml`。`xpushd run --config <path>` 只改变配置来源。数据、锁和日志仍在 `/data/adb/xpush/`。SIGTERM、SIGINT 正常退出码为 0；flock 冲突、配置或运行错误返回非 0。
- root 执行 `xpushd status` 获取内存 JSON。未启动时输出 `{"running":false}`。`connected_since`、`last_msg_at` 等时间用 Unix 秒，尚无值返回 null。`nets[key]` 给出 `t`（秒）、`successes`、`evidence` 和 `locked_until`（Unix 秒，0 表示没有锁定）。`msgs_received` 包括补发帧，`msgs_failed` 按最终 ACK 的错误分类。
- 用 `xpushd notify '{"to":"目标包名","title":"本地测试"}'` 测试常驻 notifier、包名单、同包间隔与结果。控制请求使用本地序号；服务端 ACK 只由 WS 消息推进。目录下只有 state.json 保存协议进度和心跳学习，status 由控制 socket 即时生成。
- 若 `auth_failed=true`，修正配置后向 status 中的 pid 发送 SIGHUP，或重启守护进程。SIGHUP 先校验新配置；成功后在同一 flock 下重建连接和 notifier，保留已持久化的学习与 ACK，以及进程内统计。
- 排查功耗时先关闭 WebUI，记录观察窗两端的 status，按增量计算兜底占比 `Δping_backstop / (Δping_backstop + Δping_radio_on + Δping_probe + Δping_piggyback)`；`ping_radio_on` 是发出时射频已经开着的兜底心跳，不算单独唤醒。同时检查 `alarm_clock`、`uevent_active`、`iface`、`pong_timeouts` 和 `notifier_restarts`。在 root 调试终端可查看 `/proc/<pid>/task/`、`/proc/<pid>/fdinfo/`、两份轮转日志和系统唤醒统计；持续运行诊断工具会改变测量条件。
- Linux 容器可验证协议、时钟调度和进程管理。真机验收需测 API 34+ 的 sysfs/SELinux 权限、netd DNS、网关邻居和 netId、真实 notifier、灭屏及 Doze 下行延迟，以及 24 h 兜底占比。通知已经在 Android 侧产生、而进程在 ACK 持久化前被杀，跨进程恢复仍存在重投窗口；相同 seq 的显示替换依赖 notifier 约定的稳定 tag/id。

## T3 本机验收记录

2026-12-04 在 Docker Desktop 运行 `tools/build-daemon.ps1 -Test`，25 项测试全部通过。mock 服务端刻意不回图标或 P 时，分别观察到 5 s 后无图标交付，以及 10 s 后重连。Linux 与 Android 目标的 Clippy 均通过 `-D warnings` 检查。

release 产物为 1,866,888 字节，SHA-256 为 `5893f98fbe681699062a8b09e29a5b4a9cd8fa548f1630a735fff9eecc9107ad`。ELF 标记为 AArch64 PIE、stripped，解释器是 `/system/bin/linker64`。Android note 记录 API 34 和 r27d，四个 LOAD 段均按 16 KiB 对齐。

隔离 Linux 容器中的 CLI 冒烟检查验证了 flock、非 root 对端拒绝、status、notify、SIGHUP 应用新包名单，以及 SIGTERM/SIGINT 均以 0 退出。通过 `/proc` 观察到 xpushd 共两个线程、一个 timerfd。该容器报告 `alarm_clock=boottime`；真机功耗和时延留待设备验收。

