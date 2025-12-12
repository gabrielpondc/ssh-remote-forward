# SSH 端口暴露（本地转发）

一个用 Go 编写的后端服务，读取 `config.json` 的 SSH 连接与端口转发配置，启动一个简洁的 Web 前端用于一键启动/停止本地转发（等价于 `ssh -L`）。

## 快速开始

1. 安装依赖并构建

   ```bash
   go build ./cmd/server
   ```

2. 编辑配置

   修改根目录下的 `config.json`，示例：

   ```json
   {
     "listen_addr": ":8080",
     "servers": [
       {
         "name": "example",
         "host": "your.ssh.host",
         "port": 22,
         "user": "youruser",
         "password": "",
         "private_key_path": "~/.ssh/id_rsa",
         "passphrase": "",
         "known_hosts_path": "",
         "forwards": [
           { "local_port": 13306, "remote_host": "127.0.0.1", "remote_port": 3306, "enabled": false },
           { "local_port": 18080, "remote_host": "127.0.0.1", "remote_port": 8080, "enabled": false }
         ]
       }
     ]
   }
   ```

   字段说明：
   - `listen_addr`: Web 服务监听地址，默认 `:8080`。
   - `servers[*].name`: 服务器名称（用于在 UI 中显示、接口识别）。
   - `servers[*].host` / `port` / `user`: SSH 基本连接信息。
   - 认证方式：
     - 密码：设置 `password`；
     - 密钥：设置 `private_key_path`（可选 `passphrase`）。
   - `known_hosts_path`: 可选，设置后进行主机密钥校验；不设置则默认接受任意主机密钥（不够安全）。
   - `forwards[*]`: 本地转发配置（等价 `-L local:remote`）：
     - `local_port`: 本地监听端口；
     - `remote_host` / `remote_port`: 远端目标地址；
     - `enabled`: true 时服务启动后自动开启该转发。

3. 运行

   ```bash
   ./server
   ```

4. 打开前端

   浏览器访问 `http://localhost:8080/`，在页面中对每条转发进行「启动 / 停止」操作。

## API 简述

- `GET /api/status`：返回所有服务与转发的当前状态。
- `POST /api/start`：启动指定转发，Body：`{"server":"<name>","local_port":<port>}`。
- `POST /api/stop`：停止指定转发，Body：同上。

## 其他说明

- 每条转发独立建立一个 SSH 连接，简单可靠，避免复用导致的复杂度。
- 默认本地监听 `127.0.0.1:<local_port>`，仅本机可访问。
- 若端口占用或 SSH 连接失败，前端会提示具体错误。
- 修改 `config.json` 后需要重启服务以生效（暂不支持热加载）。

