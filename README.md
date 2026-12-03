# sing-box-monitor

用一个网页查看多台 sing-box 节点的在线状态、近期来源 IP 和目标地址。Hub 跑在 Docker 容器里，节点上的 Agent 作为 systemd 服务运行。Agent 从本机 sing-box gRPC 采集数据，通过 HTTPS 主动上报。

## 运行 Hub

创建 `.env`，填写随机管理员密码和 Agent 能访问的 Hub 地址。公网地址应使用 HTTPS。

```dotenv
MONITOR_PUBLIC_URL=https://monitor.example.com
MONITOR_ADMIN_PASSWORD=replace-with-a-long-random-password
```

```sh
docker run -d --name sing-box-monitor --restart unless-stopped \
  --env-file .env \
  -p 127.0.0.1:8080:8080 \
  -v sing-box-monitor-data:/data \
  ghcr.io/haoqianwei/sing-box-monitor:v0.1.0
```

将 HTTPS 入口转发到 Hub 的容器端口 `8080`。示例中的端口映射供主机上的反向代理访问。如果代理也跑在 Docker 中，可以让它通过共享网络访问 Hub。登录页面使用 `.env` 中的管理员密码。

| 环境变量 | 配置 |
| --- | --- |
| `MONITOR_PUBLIC_URL` | 对外 URL。Hub 用它生成安装命令，仅在本地调试时接受回环 HTTP 地址。 |
| `MONITOR_ADMIN_PASSWORD` | 管理员密码，至少 12 字节。也可使用 `MONITOR_ADMIN_PASSWORD_FILE` 指向容器里可读的密码文件。 |
| `MONITOR_LISTEN` | 容器监听地址，默认 `:8080`。 |
| `MONITOR_DATA_DIR` | SQLite 数据目录，默认为 `/data`。使用命名卷可跨容器重建保留数据。若绑定宿主机目录，给容器用户 `65532:65532` 授予写权限。 |
| `MONITOR_ASSET_DIR` | Agent 发布文件目录，Docker 镜像默认使用 `/opt/agent-assets`，已经包含 Linux amd64 和 arm64 的二进制及校验值。 |

镜像内置健康检查。HTTP 健康检查路径是 `/healthz`。对某个版本重新部署时继续使用原来的数据卷。若 GHCR 镜像包是私有的，拉取端需要有读取权限。

## 添加和移除 Agent

1. 在 Hub 的「Agent 管理」页输入节点名，复制安装命令到目标 Linux 主机执行。节点需要 systemd，支持 `LoadCredential`，并运行由 systemd 管理、使用 `-D` 和 `-C` 的 sing-box 1.14.x。
2. 安装命令下载当前 Hub 镜像内的对应架构二进制并校验 SHA-256。程序在本机启用回环 gRPC API、注册 Agent 并启动 systemd 服务。首次启用 API 需要重启 sing-box，注册成功并收到首批上报后，Hub 会显示节点状态。
3. 在「连接监控」查看过去 24 小时或 7 天的记录。可以按节点、来源 IP 或目标地址筛选。最近出现时间和连接次数按连接开始时间计算。目标域名使用 sing-box 能识别到的值。
4. 点「卸载」并把新生成的命令在对应节点执行。Hub 收到回执后立即删除该节点、凭据、状态及全部连接历史。如果节点无法访问，可在 Hub 强制移除并删除数据。

Agent 通过限量内存队列补发短时中断期间采集的记录。队列溢出或 Agent 与 sing-box 同时重启时，未上报的连接可能丢失。服务在线与 gRPC 采集状态独立显示。

## 本地开发

安装与 `go.mod` 匹配的 Go 工具链，再运行测试和静态检查。

```sh
go test ./...
go vet ./...
```

构建包含 Agent 下载包的本地镜像。

```sh
docker build -t sing-box-monitor:local .
```

推送 `v*` 版本标签后，GitHub Actions 先执行测试和容器冒烟检查，再构建并发布同标签的 GHCR 镜像。镜像支持 `linux/amd64` 和 `linux/arm64`。

## 许可证

本项目以 GPL-3.0-or-later 发布。sing-box gRPC 客户端由 [SagerNet/sing-box v1.14.4 的协议定义](https://github.com/SagerNet/sing-box/blob/v1.14.4/daemon/started_service.proto) 生成，上游版权声明见 [NOTICE](internal/singbox/proto/NOTICE)。
