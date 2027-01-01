# sing-box-monitor

在一个网页查看多台 sing-box 和 Caddy NaiveProxy 节点的在线状态、流量趋势和来源、目标、用户排行。每台节点的 Agent 通过 HTTPS 向 Hub 上报。

## 运行 Hub

创建 `.env`，填入浏览器和 Agent 都能访问的 HTTPS 地址，以及至少 12 字节的管理员密码。

```dotenv
MONITOR_PUBLIC_URL=https://monitor.example.com
MONITOR_ADMIN_PASSWORD=replace-with-a-long-random-password
```

```sh
docker run -d --name sing-box-monitor --restart unless-stopped \
  --env-file .env \
  -p 127.0.0.1:8080:8080 \
  -v sing-box-monitor-data:/data \
  ghcr.io/haoqianwei/sing-box-monitor:latest
```

镜像的 `latest` 指向最新稳定版。需要固定版本时，可改用 `v0.1.0` 这样的版本标签。

将 HTTPS 请求转发到容器端口 `8080`。示例将端口绑定到宿主机回环地址，供宿主机上的反向代理访问。首次打开 Hub 时，使用 `.env` 中的密码登录。

首次使用本版 Hub 请使用新数据卷，旧版数据库不支持自动迁移。此后重建容器时沿用挂载到 `/data` 的命名卷，即可保留节点和连接记录。健康检查路径是 `/healthz`。

## 接入 Agent

Hub 镜像和 Agent 均支持 Linux `amd64`、`arm64`。节点需使用支持 `LoadCredential` 的 systemd。每台服务器只需在 Hub「Agent 管理」添加一个节点。复制生成的完整命令到节点执行，令牌 30 分钟内有效。普通用户执行时脚本会调用 `sudo`。

```sh
curl -fsSL https://monitor.example.com/install.sh | sh -s -- --server https://monitor.example.com --token TOKEN
```

安装时自动检测并保存以下采集来源。两者同时存在时，`sing-box-monitor.service` 将两路流量汇总到同一节点。排错用 `journalctl -u sing-box-monitor.service`。

- **sing-box** 需运行 `sing-box.service`，使用 1.14.x 和 `-C` 加载单个配置目录。首次启用本机 API 会重启 sing-box。
- **Caddy NaiveProxy** 需在处理 CONNECT 的站点启用 JSON 访问日志，每行一个对象。Agent 以动态用户读取 `/run/caddy-log/access.log`，不修改 Caddy 配置。建议目录权限 0755、文件权限 0644，所有本机用户都能读取来源 IP、目标、URI 和未脱敏的头字段。

Agent 只从 Caddy 日志统计安装后开始、返回 200 的 HTTP/2 CONNECT。来源取自 `request.remote_ip`，用户取自 `user_id`，上传和下载分别取自 `bytes_read` 和 `size`，可能包含 Naive 填充。流量计入隧道关闭的小时，UoT 显示隧道目标。Agent 不上传请求头。重启后会重读当前日志并由 Hub 去重，轮转或系统重启可能丢失未采集的记录。

## 流量统计

在「连接监控」点击来源 IP 查看访问目标，再点击目标查看连接明细。搜索支持部分匹配，以 `=` 开头可精确匹配目标主机。

- 趋势和排行统计所选时段内新增的字节数，默认展示今天零点至今的数据。近 24 小时包括当前小时，近 7 天包括今天，按 UTC+8 划分日期。连接明细显示整条连接的累计流量，结束后显示时长。
- 节点状态每 15 秒刷新。所有已启用的采集来源正常上报时显示「在线」。活跃连接数只计 sing-box，单独使用 Caddy 时显示「—」。
- Agent 跳过 `captive.apple.com`、`cp.cloudflare.com`和 `www.gstatic.com` 所有端口的连接，包括普通 HTTPS 访问。连接事件通常不含 URL 路径。sing-box 的用户列取自入站用户标识，未提供时显示「未标识」。
- Hub 按小时清理 7 天前的流量。最近 7 天仍有采样的长连接保留累计值，后续只统计增量。重试和重连按累计值去重，断线期间或首次快照中无法逐小时还原的流量归入采样小时。

更新 Agent 时，用相应架构的程序替换节点上的 `/usr/local/lib/sing-box-monitor/sing-box-monitor`，保留执行权限并执行 `systemctl restart sing-box-monitor.service`。

Agent 会补发短时断网期间采集的记录。队列溢出或 Agent 与 sing-box 同时重启时，尚未上报的连接可能丢失。

## 来源 IP 查询

Hub 收到上报或展示来源排行时，会自动将公网来源 IP 发给第三方查询归属地和运营商，无需打开管理页面。查询依次尝试 ipwho.is、api.ip.sb 和 ip9.com.cn。中国大陆的运营商信息无法识别时，也会向 ip9.com.cn 补查。查询请求不包含访问目标或入站用户名。内网、回环等特殊地址在本地识别。

查询结果在 Hub 缓存 7 天，超过 30 天未更新的缓存记录会被清理。查询或写入失败后，同一 IP 等待 10 分钟才可再次查询。

## 卸载 Agent

在「Agent 管理」点「生成卸载命令」，在对应节点执行。Hub 收到卸载回执后，会立即撤销该节点的凭据并删除全部连接记录。节点无法访问时，可在后台点「强制移除」，清空 Hub 上的节点数据。

## 许可证

本项目以 GPL-3.0-or-later 发布。sing-box gRPC 客户端由 [SagerNet/sing-box v1.14.4 的协议定义](https://github.com/SagerNet/sing-box/blob/v1.14.4/daemon/started_service.proto) 生成，上游版权声明见 [NOTICE](internal/singbox/proto/NOTICE)。
