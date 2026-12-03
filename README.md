# sing-box-monitor

在一个网页查看多台 sing-box 节点的在线状态、近期来源 IP 和目标地址。每台节点的 Agent 通过 HTTPS 向 Hub 上报。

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

重建容器时沿用挂载到 `/data` 的命名卷，即可保留节点和连接记录。健康检查路径是 `/healthz`。

## 接入 Agent

Hub 镜像和 Agent 均支持 Linux `amd64`、`arm64`。节点需运行 sing-box 1.14.x，以 `-C` 加载单个配置目录，并使用支持 `LoadCredential` 的 systemd 管理服务。

1. 在 Hub 的「Agent 管理」页输入节点名，点「生成安装命令」。
2. 在目标节点执行命令。首次启用本机 API 会重启 sing-box。
3. 节点显示「在线」后，在「连接监控」按节点、来源 IP 或目标地址查询最近 24 小时或 7 天的连接。记录按连接建立时间统计，保留 7 天。

Agent 会补发短时断网期间采集的记录。队列溢出或 Agent 与 sing-box 同时重启时，尚未上报的连接可能丢失。

## 卸载 Agent

在「Agent 管理」点「生成卸载命令」，在对应节点执行。Hub 收到卸载回执后，会立即撤销该节点的凭据并删除全部连接记录。节点无法访问时，可在后台点「强制移除」，清空 Hub 上的节点数据。

## 许可证

本项目以 GPL-3.0-or-later 发布。sing-box gRPC 客户端由 [SagerNet/sing-box v1.14.4 的协议定义](https://github.com/SagerNet/sing-box/blob/v1.14.4/daemon/started_service.proto) 生成，上游版权声明见 [NOTICE](internal/singbox/proto/NOTICE)。
