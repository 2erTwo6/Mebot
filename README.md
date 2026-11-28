# Mebot

Mebot 是一个面向个人自用的 QQ Bot 框架：**私聊是生产力 Agent，群聊是统一上下文的活跃群友**。

- Go + SQLite 单进程，纯 Go 依赖（无 CGO）。
- 协议端只接 OneBot v11，推荐用 [SnowLuma](https://github.com/SnowLuma/SnowLuma) 反向 WebSocket 接入。
- 只做 QQ；不做 WebUI、插件市场、多平台、TTS/RAG/MCP。
- 群聊所有消息进入同一个对话；私聊保留 AstrBot 式的多对话。
- 图片后台 VLM 转述 + pHash/dHash 去重；未完成转述时按多模态原图或文本占位符回退。
- 私聊 frontdesk / worker 隔离：frontdesk 只派活和交付，worker 在独立上下文执行。

---

## 快速开始

### 1. 准备 Go

需要 Go 1.27.4+（以 `go.mod` 为准）。如果系统没有 Go，可以把官方工具链解压到仓库内：

```bash
mkdir -p .toolchain
curl -L https://go.dev/dl/go1.27.4.linux-amd64.tar.gz -o /tmp/go.tgz
tar -C .toolchain -xzf /tmp/go.tgz
export PATH="$PWD/.toolchain/go/bin:$PATH"
```

国内网络可把 `go.dev` 换成可用镜像，并设置 `GOPROXY=https://goproxy.cn,direct`。

### 2. 配置

```bash
cp mebot.example.yaml mebot.yaml
export ONEBOT_TOKEN='换成一个随机 token'
export LLM_BASE_URL='https://your-openai-compatible-endpoint/v1'
export LLM_API_KEY='sk-...'
export LLM_MODEL='your-chat-model'
```

修改 `mebot.yaml` 里的 `owner_qq` 和 `groups.allow`（先只放测试群）。

模型要求：

- `llm.group` 走 OpenAI-compatible `/chat/completions`；如果希望机器人能看未完成转述的图片，设置 `supports_vision: true` 并使用多模态模型。
- 私有 worker 需要支持 tool calling 的模型；frontdesk 也建议用支持 tool calling 的模型。
- `image.caption.enabled: true` 时还必须配置 `llm.vlm`，否则启动会报错。

### 3. 接入 SnowLuma

SnowLuma 的 OneBot 网络配置中新增一个 **WebSocket 客户端（反向 WS）**：

- URL：`ws://127.0.0.1:6700/onebot/v11/ws`
- Access Token：与 `onebot.access_token` 一致
- Role：`Universal`
- Message Format：`array`（Mebot 不支持 CQ 字符串格式）
- `reportSelfMessage` 保持默认 `false`；Mebot 自己记录发送结果，不依赖自身回显。

Mebot 是 WS 服务端，SnowLuma 连入。这样 Mebot 重启后 SnowLuma 会自动重连。

### 4. 运行

```bash
./scripts/build.sh
./bin/mebot -config mebot.yaml
```

没有 `make` 也可以直接：

```bash
export PATH="$PWD/.toolchain/go/bin:$PATH"
go build -o bin/mebot ./cmd/mebot
./bin/mebot -config mebot.yaml
```

健康检查：`curl http://127.0.0.1:6700/healthz`。

---

## 使用

### 群聊

- 群里所有非命令消息都会入库，带 QQ 号、群昵称和内容；机器人自己的回复也在同一对话。
- 默认触发：@ 机器人、回复机器人的消息、唤醒前缀、关键词。
- 一个群只有一个对话，不能 `/new`；只能 `/clear` 清空。
- 生成时取消息快照：只基于触发时（实际开始生成时）已经入库的消息；生成期间的新消息不会进入这次请求。
- 图片转述未完成时：
  - 群模型支持视觉：直接把原图发给模型；
  - 不支持视觉：使用 `[图片: 转述处理中]` 占位；
  - 已完成的转述优先使用文本描述，节省 token。
- 主动接话默认关闭；可在 `groups.proactive` 打开空闲概率触发，或配置每天固定时刻的 `schedules`，模型可输出 `<silent/>` 保持沉默。

群命令（仅 `owner_qq`）：

```text
/clear   清空本群对话
/sid     查看群号与会话 id
/status  运行状态
/help    帮助
```

### 私聊

只允许 `owner_qq`。私聊支持多对话：

```text
/new [标题]       新建并切换对话
/list             列出对话
/switch <序号|id> 切换对话
/clear            清空当前对话
/del <序号|id>    删除对话
/cancel [任务id]  取消任务；省略则取消全部活动任务
/tasks            查看任务
/status           运行状态
/help             帮助
```

私聊由两个角色组成：

1. **Frontdesk**：面向用户的调度 Agent。只理解需求、回答简单问题、调用 `dispatch_task` 派活、把结果汇报给用户。不会自己执行 shell/文件操作。
2. **Worker**：每个任务一个全新上下文，在 `data/workspace/<task_id>/` 下使用 `run_shell`、`read_file`、`write_file`、`list_dir`、`web_fetch`。它不能直接给用户发 QQ。

worker 结束后，结果会回到 frontdesk，由 frontdesk 用自己的人设交付；如果 frontdesk 交付失败，会降级直接发送结果。

任务状态：`queued → running → succeeded / failed / cancelled / interrupted`。Mebot 重启时未完成任务标记为 `interrupted`，不会自动续跑。

---

## 架构

```text
SnowLuma ──反向 WS──▶ internal/onebot（事件 / action RPC）
                              │
                              ▼
                    单 goroutine ingest（保序）
                     ├─ ACL / 命令
                     ├─ 会话、对话、消息、图片占位入库
                     └─ 触发判断
                              │
          ┌───────────────────┼────────────────────┐
          ▼                   ▼                    ▼
   群 chat worker       私聊 session worker     图片 worker
   （每群串行）         （每会话串行）          （下载→哈希→去重→VLM）
          │                   │
          ▼                   ▼
   group LLM           frontdesk LLM
          │                   ├─ dispatch_task ─▶ worker 池
          │                   └─ 交付 ◀───────────┘
          ▼
       OneBot 发送并入库
```

目录：

| 目录 | 职责 |
|---|---|
| `cmd/mebot` | 启动、配置、信号、HTTP |
| `internal/config` | YAML、`${ENV}` 展开、校验 |
| `internal/onebot` | 反向 WS、事件解析、action RPC |
| `internal/store` | SQLite schema、迁移、所有 SQL |
| `internal/model` | 领域类型 |
| `internal/media` | 下载、缩放、去重、VLM 转述 |
| `internal/imagehash` | pHash / dHash |
| `internal/llm` | OpenAI-compatible 客户端、tool calling |
| `internal/prompt` | 群/私聊上下文、图片回退、token 预算 |
| `internal/reply` | 群触发、每群串行 worker |
| `internal/agent` | frontdesk / worker / 任务 / 工具 |
| `internal/app` | 组装、事件循环、命令、主动触发 |

### 数据

- `data/mebot.db`：SQLite（WAL）。
- `data/media/images/<年>/<月>/`：原图与 1568px 视觉副本。
- `data/workspace/<task_id>/`：worker 工作区。

`/clear` 只删除对话消息，不清理图片去重缓存与媒体文件。

群会话由 partial unique index 强制唯一；私聊可以创建多个对话并用 `active_conversation_id` 切换。

### 图片去重

1. 下载后计算 sha256、pHash、dHash。
2. 完全相同 bytes 直接复用。
3. 否则在最近 `image.dedup.window` 的 canonical 图片中找候选；`pHash 距离 <= phash_distance` 且 `dHash 距离 <= dhash_distance` 视为近似重复。
4. 重复图片的 `canonical_id` 指向首图，prompt 通过 canonical 的 caption 解析，不会重复调用 VLM。
5. VLM 失败重试 `image.caption.retries` 次；全部失败后标记 `failed`，后续同图再次出现可以重新入队。

### 并发与一致性

- 单 ingest goroutine 保证消息入库顺序。
- 每群一个串行 worker；触发合并，`/clear` 与生成按队列串行。
- 每个私聊会话一个串行 worker；用户消息、命令、任务完成交付有序。
- SQLite 单写连接 + WAL + busy_timeout。
- 群回复只有在发送成功后才入库，避免发送失败污染后续上下文。
- 重启时：图片任务恢复到待处理；未完成任务标记 interrupted。

---

## 配置要点

完整示例见 [`mebot.example.yaml`](mebot.example.yaml)。

| 配置 | 说明 |
|---|---|
| `owner_qq` | 私聊唯一允许的 QQ，也是群命令管理员 |
| `groups.allow` | 群白名单；空列表 + `allow_all: false` 表示不处理任何群 |
| `groups.triggers` | @、回复、前缀、关键词 |
| `groups.context` | 群 prompt 的 token / 消息数预算 |
| `groups.proactive` | 主动接话；默认关闭 |
| `llm.group` | 群聊模型 |
| `llm.vlm` | 图片转述模型；仅 `image.caption.enabled: true` 时需要 |
| `llm.private.*` | frontdesk / worker 模型；缺省继承 `llm.group` 的 base_url/api_key |
| `image.dedup` | pHash/dHash 阈值与候选窗口 |
| `agent.*` | worker 并发、步数、超时、工作区 |

所有 `${VAR}` 必须存在；缺失会启动失败。API key、OneBot token 不会写入日志（debug 级别也不打印 prompt 内容）。

---

## 开发

```bash
go vet ./...
go test ./...
go test -race ./...   # 需要 C 编译器；当前仓库不强依赖
./scripts/build.sh
```

测试使用 `httptest` 模拟 OneBot / LLM / 图片服务器，不需要真实 QQ 或模型：

- `internal/store`：群对话唯一、快照、幂等、私聊多对话。
- `internal/imagehash`：同图/近似图/不同图距离。
- `internal/media`：近似图只调用一次 VLM、VLM 失败回退。
- `internal/onebot`：反向 WS 鉴权、事件接收、action echo。
- `internal/reply`：触发、prompt、发送、回复入库。
- `internal/agent`：frontdesk 派活 → worker → 交付，worker 上下文隔离。
- `internal/app`：真实 WS → 群消息入库 → @ 触发 → 发送的端到端流程。

---

## 限制与安全

- Mebot 停机期间的消息不会回填。
- v1 只发送文本；worker 产物以工作区路径告知，不自动上传 QQ 文件。
- 群聊不开放工具；只有私聊 worker 有 shell/文件/网页能力。
- `run_shell` 不是安全沙箱：它限制工作目录，但 shell 本身仍可访问系统文件。只允许 owner 私聊使用，并建议在独立用户/容器中运行。
- 私聊仅 owner；群白名单默认拒绝。
- 配置修改后需要重启，不支持热加载。
- 不做多账号、多平台、Dashboard、插件运行时。

## 许可

个人自用项目；SnowLuma 是独立第三方项目，使用前请阅读其许可与免责声明。
