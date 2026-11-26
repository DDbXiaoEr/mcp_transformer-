# AGENTS.md

[English](./AGENTS.en.md)

## 项目概述

`mcptransformer` 是一个 Go 程序，把多个 stdio / SSE / Streamable HTTP 的 MCP 上游桥接为 Streamable HTTP 服务。依赖 `github.com/mark3labs/mcp-go` 与 `gopkg.in/yaml.v3`。

## 构建与验证

```bash
make            # 构建 build/mcptransformer 与 build/listfiles，并复制 config.yaml 到 build/
make vet        # go vet
make test       # go test ./...
make clean
```

修改代码后必须运行 `go build ./...` 或 `make` 确认编译通过，并运行 `go vet ./...`。

## 探索约束

- 项目结构已固化在 `PROJECT_STRUCTURE.md`。开始改动前先读该文件与本文档定位目标文件，**不要每次都全量探索仓库**（避免反复 glob/grep 整个项目）。
- 仅当目录结构、文件职责或依赖发生变化时，才需要重新探索并同步更新 `PROJECT_STRUCTURE.md`。

## 目录约定

- `cmd/mcptransformer/` — 桥接服务主程序，按职责拆分为多个同包文件（均为 `package main`）：
  - `main.go` — 入口：加载/校验配置、挂载业务与管理 mux、优雅退出。
  - `config.go` — 配置结构体、加载与校验、传输类型规范化、默认路径/端口常量。
  - `proxy.go` — 上游客户端封装（stdio/SSE/StreamableHTTP 分派、断线检测 + 指数退避重连、共享 HTTP 连接池）与转发方法。
  - `runtime.go` — 单上游的完整可替换单元：proxy + StreamableHTTPServer handler，及能力枚举注册。
  - `managed.go` — `managedServer` 生命周期封装（start/reload/stop/status）。
  - `admin.go` — `manager` 与 status/control 管理 HTTP API、JSON 助手。
- `cmd/listfiles/main.go` — 测试用 stdio MCP 服务器，暴露 `list_files` 工具列出目录文件。
- `config.yaml` — 示例配置，每条 `servers` 项对应一个 HTTP `endpoint`。
- 二进制与配置输出到 `build/`，已被 `.gitignore` 忽略。
- 默认配置路径：工作目录下的 `config.yaml`（`--config` 可覆盖）。

## 关键实现要点

- 上游连接：按 `ServerConfig.Transport` 分派后统一 `Initialize(...)`：
  `stdio`→`client.NewStdioMCPClient(command, envList, args...)`；
  `sse`→`client.NewSSEMCPClient(url, client.WithHeaders(headers), client.WithHTTPClient(shared))`；
  `streamablehttp`→`client.NewStreamableHttpClient(url, transport.WithHTTPHeaders(headers), transport.WithHTTPBasicClient(shared))`。
  所有 HTTP 上游共享一个 `http.Client`（`newSharedHTTPClient`，调优过的连接池），复用 keep-alive 连接。
- 断线检测：stdio 依赖 stderr EOF；SSE/StreamableHTTP 依赖 `OnConnectionLost`（仅 SSE 支持）与周期性 `Ping`（每 30s，超时 5s），失败后指数退避重连。
- 能力枚举：`ListTools` / `ListResources` / `ListResourceTemplates` / `ListPrompts`，把返回的 `mcp.Tool`/`Resource`/`ResourceTemplate`/`Prompt` 直接注册到 `server.NewMCPServer`（类型同源，无需重建 schema）。
- 转发 handler：tool→`CallTool`，resource/template→`ReadResource`，prompt→`GetPrompt`。
- HTTP 暴露：`server.NewStreamableHTTPServer(s, server.WithEndpointPath(endpoint))`，挂到共享 `http.ServeMux`。
- 管理 API：`managedServer`（可替换 `runtime`）实现 `http.Handler`，由 `manager` 提供
  `GET /__admin/status`（状态）与 `POST /__admin/control`（`reload`/`stop`/`start`），路径可在
  `admin.statusPath`/`admin.controlPath` 配置（默认 `/__admin/status`、`/__admin/control`）。
  管理端口 `admin.listen` 默认 `:8081`，业务端口 `listen` 默认 `:8080`；两者相同时自动合并挂载。
  上游“重新加载”即 `reload`：重建上游连接（stdio 子进程或 HTTP 客户端）并重新枚举能力后原子替换 handler。
  状态接口额外返回 `restarts`（自动重连成功 + 手动 reload / stop 后再 start；首次启动不计）。
- 协议版本：每个 endpoint 可配置 `protocolVersion`（`ServerConfig.ProtocolVersion`）来固定对外服务的 MCP 协议版本；实现方式是通过 `server.WithHooks` 的 `AddAfterInitialize` 钩子覆盖 `result.ProtocolVersion`。未配置时保持 mcp-go 默认的客户端版本协商。
- 资源/模板/提示词枚举失败时仅记录告警并跳过（上游可能不支持），不会导致整条 server 失败；tools 枚举失败则跳过该 server。

## 测试 stdio 服务器

`cmd/listfiles` 是一个最小 stdio MCP 服务器，用于端到端验证桥接。用法：

```bash
./build/listfiles /some/dir
```

通过 `config.yaml` 配置后，用 curl 对其 endpoint 做 `initialize` → `tools/list` → `tools/call list_files` 即可验证转发链路。
