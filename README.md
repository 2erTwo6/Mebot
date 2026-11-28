# Mebot

Mebot 是一个面向个人自用的 QQ Bot 框架：**私聊是生产力 Agent，群聊是统一上下文的活跃群友**。

- Go + SQLite 单进程，纯 Go 依赖（无 CGO）。
- 协议端只接 OneBot v11，推荐用 [SnowLuma](https://github.com/SnowLuma/SnowLuma) 反向 WebSocket 接入。
- 只做 QQ；不做 WebUI、插件市场、多平台、TTS/RAG/MCP。
- 群聊和私聊都只有一个会话、一条历史；不再有"对话"这一层。
- 图片后台 VLM 转述 + pHash/dHash 去重；未完成转述时按多模态原图或文本占位符回退。
- 私聊 frontdesk / worker 隔离：frontdesk 读取文件、派活、交付；worker 在独立上下文执行并可在需要时反问。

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
- 一个群一条历史，只能 `/clear` 清空。
- 生成时取消息快照：只基于触发时（实际开始生成时）已经入库的消息；生成期间的新消息不会进入这次请求。
- 图片转述未完成时：
  - 群模型支持视觉：直接把原图发给模型；
  - 不支持视觉：使用 `[图片: 转述处理中]` 占位；
  - 已完成的转述优先使用文本描述，节省 token。
- 主动接话默认关闭；可在 `groups.proactive` 打开空闲概率触发，或配置每天固定时刻的 `schedules`，模型可输出 `<silent/>` 保持沉默。

群命令（仅 `owner_qq`）：

```text
/clear   清空本群历史
/sid     查看群号与会话 id
/status  运行状态
/help    帮助
```

### 私聊

只允许 `owner_qq`。私聊是一个会话、一条连续历史，不再有"对话"概念。如果前台正在处理一轮回复，此时再发消息会直接收到“正在处理之前的任务…”并等待，不会入库；`/stop` 可以立即中断这一轮，固定回复“已停止”，并保留被打断的工具调用上下文。任何 `/` 开头的未知命令只会得到“指令不存在”，不会触发模型或进入上下文。

纯图片、纯文件会入库并收到固定回复（“我已收到你发送过来的图片/文件，请问需要我做什么？”），不会唤醒模型；带文字的消息（包括文字+图片）才会触发模型回复。

```text
/clear            清空私聊历史
/cancel [任务id]  撤回任务；省略则撤回全部运行中的任务
/tasks            查看任务
/status           运行状态
/help             帮助
```

私聊由两个角色组成：

1. **Frontdesk**：唯一和用户对话的 Agent。工具是 `ls`、`tree`、`cat`、`bash`（只读沙箱）、`send_file`、`dispatch`、`view_tasks`、`interject`、`answer_task`。它自己不做实际工作，只理解需求、查看文件、派活、传话和交付。
2. **Worker**：每个任务一个全新上下文，工作目录是 `data/workspace/<task_id>/`。工具只有三个：
   - `bash`：一次性执行，必须传超时（上限 600 秒）和一句话描述，描述会作为进度记录给前台查看；
   - `read_image`：把本地图片作为视觉输入加载；
   - `ask`：需要确认时向前台提问。

任务状态只有三种：`running`（运行中）、`finished`（结束，成功或失败）、`revoked`（已撤回）。

几个行为约定：

- 同时最多 5 个 worker 槽位（`agent.max_parallel_tasks`）；满了 `dispatch` 直接报忙，不排队。
- worker 结束、提问、撤回完成，都会以 `[系统通知]` 回到 frontdesk；frontdesk 再决定回复或 `send_file`。
- `ask` 会把问题发给 frontdesk；frontdesk 可以自己用 `answer_task` 回答，也可以转述给用户，等用户回复后再 `answer_task`。等待上限 `agent.ask_timeout`，超时后台拿到的答复是"等待超时"。
- `interject`：给运行中的任务传话，可以催促、补充要求、改变方向；传 `cancel: true` 会走撤回恢复流程，任务最终标记为“已撤回”。`/cancel` 命令仍然保留。
- 交付文件：`send_file` 把文件复制到 `agent.outbox`，再通过 OneBot `upload_private_file` 以 `file://<outbox_mount>/<name>` 发给 SnowLuma。需要把宿主目录挂进 SnowLuma 容器（见下文部署）。

群聊不接 frontdesk，也没有任何工具，行为不变。

---

## 架构

```text
SnowLuma ──反向 WS──▶ internal/onebot（事件 / action RPC）
                              │
                              ▼
                    单 goroutine ingest（保序）
                     ├─ ACL / 命令
                     ├─ 会话、消息、图片占位入库
                     └─ 触发判断
                              │
          ┌───────────────────┼────────────────────┐
          ▼                   ▼                    ▼
   群 chat worker       私聊 session worker     图片 worker
   （每群串行）         （每会话串行）          （下载→哈希→去重→VLM）
          │                   │
          ▼                   ▼
   group LLM           frontdesk LLM
          │                   ├─ dispatch ─▶ worker 池（bash/read_image/ask）
          │                   ├─ send_file ─▶ outbox ─▶ SnowLuma
          │                   └─ 通知/提问 ◀──────────┘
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
- `data/outbox/`：交付文件的共享目录（挂载到 SnowLuma 容器的 `/outbox`）。

`/clear` 只删除消息，不清理图片去重缓存、媒体文件、任务工作区和 outbox。

会话唯一性由 `UNIQUE(platform, kind, peer_id)` 保证；消息直接归属会话。

### 图片去重

1. 下载后计算 sha256、pHash、dHash。
2. 完全相同 bytes 直接复用。
3. 否则在最近 `image.dedup.window` 的 canonical 图片中找候选；`pHash 距离 <= phash_distance` 且 `dHash 距离 <= dhash_distance` 视为近似重复。
4. 重复图片的 `canonical_id` 指向首图，prompt 通过 canonical 的 caption 解析，不会重复调用 VLM。
5. VLM 失败重试 `image.caption.retries` 次；全部失败后标记 `failed`，后续同图再次出现可以重新入队。

### 并发与一致性

- 单 ingest goroutine 保证消息入库顺序。
- 每群一个串行 worker；触发合并，`/clear` 与生成按队列串行。
- 每个私聊会话一个串行 worker：用户消息、命令、任务通知按序处理；后台任务最多 5 个并发。
- SQLite 单写连接 + WAL + busy_timeout。
- 群回复只有在发送成功后才入库，避免发送失败污染后续上下文。
- 重启时：图片任务恢复到待处理；未完成任务标记为 `finished` 并记录中断原因（不会续跑，也不会自动汇报）。

---

## 配置要点

完整示例见 [`mebot.example.yaml`](mebot.example.yaml)。

| 配置 | 说明 |
|---|---|
| `owner_qq` | 私聊唯一允许的 QQ，也是群命令管理员 |
| `bot_name` | 机器人名字，写入群聊系统提示 |
| `persona` | 追加到群聊系统提示末尾的人设/口吻文本；留空使用默认群友语气 |
| `groups.allow` | 群白名单；空列表 + `allow_all: false` 表示不处理任何群 |
| `groups.triggers` | @、回复、前缀、关键词 |
| `groups.context` | 群 prompt 的 token / 消息数预算 |
| `groups.proactive` | 主动接话；默认关闭 |
| `llm.group` | 群聊模型 |
| `llm.vlm` | 图片转述模型；仅 `image.caption.enabled: true` 时需要 |
| `llm.private.*` | frontdesk / worker 模型；缺省继承 `llm.group` 的 base_url/api_key |
| `image.dedup` | pHash/dHash 阈值与候选窗口 |
| `agent.*` | worker 并发（5）、工具循环轮数（默认不限）、超时、工作区、outbox 与文件大小上限 |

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

- `internal/store`：会话唯一、消息快照/幂等、任务状态排序。
- `internal/imagehash`：同图/近似图/不同图距离。
- `internal/media`：近似图只调用一次 VLM、VLM 失败回退。
- `internal/onebot`：反向 WS 鉴权、事件接收、action echo。
- `internal/reply`：触发、prompt、发送、回复入库。
- `internal/agent`：frontdesk 派活 → worker → 通知/交付，以及满槽报忙。
- `internal/app`：真实 WS → 群消息入库 → @ 触发 → 发送的端到端流程。

---

## 限制与安全

- Mebot 停机期间的消息不会回填。
- frontdesk 的 `bash` 用 `systemd-run` 做只读沙箱（`ProtectSystem=strict` + `ProtectHome=read-only`），不能写本地文件，但保留联网能力；因此它能读整机文件（含配置里的 API key），自用场景请知悉。
- worker 的 `bash` 不是安全沙箱：它限制工作目录，但 shell 本身仍可访问系统文件。只允许 owner 私聊使用。
- 文件交付依赖 SnowLuma 容器挂载 outbox；base64 回退没有实现，未挂载时会直接报错。
- 私聊仅 owner；群白名单默认拒绝。
- 配置修改后需要重启，不支持热加载。
- 不做多账号、多平台、Dashboard、插件运行时。

## 许可

个人自用项目；SnowLuma 是独立第三方项目，使用前请阅读其许可与免责声明。
