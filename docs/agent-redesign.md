# 私聊 Agent 工作流（v0.2）

这份文档描述 2026-11 重做后的私聊设计：去掉"对话"层、前台补齐读写与交付能力、后台只保留
bash / read_image / ask 三个工具。

## 目标

- 用户只跟前台说话；后台在独立上下文干活，拿不到聊天历史，也没有 QQ 发送能力。
- 前台能看文件、能交付文件、能发送消息要求 worker 停止或恢复操作，不再只会派活。
- 复杂度优先：没有排队状态、没有 git 快照、没有持久化问答状态。

## 数据模型

只有会话一层：

- `sessions`：一个群或一个私聊 owner，一条历史。
- `messages`：直接归属 `session_id`，不再有 `conversation_id`。
- `tasks`：`session_id`、标题、任务提示词、状态、结果、错误、产物、时间；定时任务派生的任务还带 `schedule_id`、计划执行时间、汇报时间和已汇报时间。
- `scheduled_tasks`：归属于私聊会话的重复规则（once/daily/weekly/interval）、下一次执行时间、汇报偏移、启用状态和上次运行信息。
- `agent_runs`：worker 每个执行步骤后的最新 transcript，用于审计和异常退出后的现场恢复；正常结束和异常退出都保留。

旧库由 `002_session_only.sql` 直接清空重建；私人自用，不做迁移。

## 任务状态机

```
dispatch ──▶ running ──┬── worker 正常结束 ───────────▶ inactive
                       ├── LLM/API 错误 ──────────────▶ abnormal
                       └── Mebot 进程异常退出 ────────▶ abnormal（重启时对账）
```

- 只有三种状态：`running`（进行中）、`inactive`（空闲）、`abnormal`（异常退出）。
- 没有 `queued`：5 个槽位（`agent.max_parallel_tasks`）满时 `dispatch` 直接报忙。
- 没有单独的"成功/失败"状态：失败写在 `error`，最终报告写在 `result`。
- 每一步 assistant 消息、工具调用和工具结果都会立即更新 `agent_runs.transcript`。
- 重启时残留的 `running` 任务被标记为 `abnormal`，并在 transcript 末尾幂等插入一条 “任务被异常原因打断，当前状态不明” 的 user 消息。
- 启动后前台会收到 `[异常任务]` 通知并提醒用户；该提醒在重启和 API 错误两种情况下都会触发，且只会触发一次。

## 前台工具

| 工具 | 作用 |
|---|---|
| `send_file` | 复制到 outbox，再按类型走图片/视频消息或 `upload_private_file` |
| `dispatch` | 建任务并启动 worker；参数是标题 + 自由格式任务提示词 |
| `view_tasks` | 不传 task_id 时列出最近任务；传 task_id 默认按时间顺序显示 worker 全部工具名和原始参数，不含响应。正数 limit 只看最近 N 次调用。前台后续消息满 agent.view_tasks_keep_messages 条（默认 7，含工具消息）后，模型上下文中的查询结果替换为“工具响应已从上下文中卸载”，原始记录保留 |
| `send_message_worker` | 给运行中或空闲的任务传话；运行中在下一步接收，空闲时沿用原 transcript 和工作区开启新一轮执行。催促、补充、停止或恢复原状都由 message 表达，不存在单独的 cancel 参数 |
| `answer_task` | 把答案交给卡在 `ask` 的 worker |
| `schedule_worker` | 定时任务增删改查：`action=add/list/update/delete`，支持 once/daily/weekly/interval 与 `report_after` 汇报偏移 |

## 后台工具

| 工具 | 说明 |
|---|---|
| `bash` | 一次性执行，`timeout_seconds` 和 `description` 必填，上限 600 |
| `read_image` | 读取本地图片；工具结果只放文本占位，图片作为下一条 user 消息注入 |
| `ask` | 向前台提问；内存阻塞等待，`agent.ask_timeout` 超时后返回"等待超时" |
| `web_search` | 开启 `web_search.enabled` 后可用：Tavily 联网搜索，返回标题/URL/摘要 |
| `web_extract` | 开启后可用：Tavily 读取网页正文，结果完整进入上下文 |

模型返回的 `reasoning_content` 会随 assistant 消息原样回传，保证工具循环内推理模型的上下文连续；它也会在每一步写进 agent_runs 的 transcript，进程异常退出后还能检查现场。

发送给 QQ 的文本会先洗掉 Markdown 标识（标题、加粗、列表、代码围栏、链接等），但数据库里保存的仍是原始 Markdown，后续上下文照常带格式。

私聊还会把每一轮前台回复的思维内容写进 `messages.reasoning`，之后每一轮请求都把历史里 assistant 的 `reasoning_content` 一起带上（群聊不存也不回传）。历史不做 token 裁剪，也不会按 100 条截断；上下文有多长就发多长。

worker 追加提示词要求最终报告给出最终产物的绝对路径（一般 1~5 个文件或目录）。通知里不再附带
工作区文件清单：早期实现会在任务结束时用 `collectArtifacts` 扫描整个工作目录，一次 OTA 解包
任务据此生成了 33 MB 的“产物”清单，写进前台历史后每一轮 prompt 都超出上下文上限，前台永久哑掉。

## 四条流程

### API 请求体

请求只带 `model`、`messages` 和 `tools`，不发送 `max_tokens`、`temperature`、`top_p`、`tool_choice` 等任何采样或上限参数；token 上限完全由服务端模型决定。

### 定时任务

1. 长期稳定的自动化优先由前台 `dispatch` 给 worker 独立部署，异常时可通过 Webhook 请求协助。需要 AI 判断或不值得单独开发的短期低频任务，前台可调 `schedule_worker(action=add, repeat, time/at/every, report_after)` 创建规则。
2. 调度循环每 15 秒查询 `scheduled_tasks.next_run_at`；到期后按普通 `dispatch` 拉起 worker，并在任务上记录 `schedule_id`、`scheduled_for`、`report_at`。
3. worker 完成后，如果 `report_at` 还没到，结果只落库、不通知前台；到点后调度循环把 `[定时任务]` 通知送入前台队列。若任务超过 `report_at` 才完成，则完成时立即通知。
4. 通知成功入队后才写 `reported_at`；重启或前台队列满时会在下一轮重试。
5. 重复规则的下一次执行时间以“计划时间”为锚点推进，避免调度 tick 延迟造成漂移；停机期间错过的规则只补跑一次。
6. 槽位满时到期任务最多重试 1 小时，仍失败则跳过本次并给前台发失败通知。

### 失败处理

模型报错或返回空内容时，直接把你收到的错误原文发给用户（前缀“出错了：”），不再有“我在，但这次没生成回复”这类兜底话术。

### 忙碌与停止

前台一轮生成期间，新的私聊消息不会入库也不会触发模型，直接回复“正在处理之前的任务，请等待，请在我处理完成后再次发送。”。任何 `/` 开头的未知命令只回复“指令不存在”，不进入上下文。

### 触发规则

私聊只有带可见文字的消息才唤醒前台。纯图片/纯文件入库后回一句固定的“我已收到你发送过来的图片/文件，请问需要我做什么？”，不调用模型；纯表情不回复。文字 + 图片的混合消息按文字处理，正常触发。私聊图片固定不做 VLM 转述，直接交给支持视觉的前台模型，并在文本里附带 `[图片: 本地路径: …]` 供前台派活；群聊图片（含 QQ 表情包 image 段）在 `image.caption.enabled` 打开时由 VLM 转述，表情包保留类型并渲染为 `[表情包: 定性/标签/画面]`，普通图片为 `[图片: …]`，私聊表情包仍显示 `[表情包]`。

### 派活 / 完成

1. 前台调 `dispatch(title, prompt)`。
2. Manager 检查槽位，写 `tasks`（running），启动 goroutine。
3. worker 上下文只有「固定系统提示 + 任务提示词 + 追加提示词」，后两者是连续两条 user 消息；工具循环不限轮数（`agent.max_steps: 0`），只受任务超时约束。
4. 结束时写 `result` / `error` / `artifacts` / transcript，槽位释放。
5. 给前台发 `[系统通知] [任务空闲] ...`，前台决定回复或 `send_file`。
6. 对空闲任务调用 `send_message_worker` 时，把任务重新置为 running，读取最新 transcript，追加 `[前台消息]` 后启动新的 agent run；同一任务、同一工作区、同一上下文，完成后再次发结束通知。

### 询问

1. worker 调 `ask(question)`，注册 pending ask，给前台发 `[任务询问]`。
2. worker 在内存里阻塞，占一个槽位（A1 方案，简单优先）。
3. 前台可自己 `answer_task`，也可以把问题转述给用户；用户回复后前台再 `answer_task`。
4. 答案作为工具结果返回给 worker；超时返回"等待超时"。

### 异常退出

1. LLM/API 错误、任务运行中 Mebot 进程退出或被杀，都会使任务进入 `abnormal`。
2. 启动时先把数据库中残留的 `running` 任务对账为 `abnormal`，`error` 记录中断原因。
3. 对每个 `abnormal` 任务，在其最新 `agent_runs.transcript` 末尾幂等追加 user 消息：“任务被异常原因打断，当前状态不明”。
4. 前台收到 `[异常任务]` 系统通知后提醒用户：任务可能已产生部分副作用，不能当作成功或失败。
5. API 错误在当前进程内触发提醒；进程退出场景由下次启动的异常任务扫描触发。两者使用持久化标记，避免重启或重复扫描造成重复插入/重复提醒。

### 文件交付

1. `send_file` 检查大小（`agent.max_file_bytes`，默认 4 GiB）。
2. 复制到 `agent.outbox`（宿主机路径），文件名冲突时加后缀。
3. 按扩展名选通道：
   - 图片（png/jpg/jpeg/gif/webp/bmp）默认发 `image` 段（图片消息）；软约束，前台可传 `channel=file` 改走文件通道。
   - 视频（mp4/m4v/mov）≤100 MiB 发 `video` 段（视频消息）；>100 MiB 是硬约束，一律走文件通道。
   - 其他类型走 `upload_private_file`，路径是 `file://<agent.outbox_mount>/<name>`。
4. 图片/视频可以带 `text`：文本段和媒体段拼成一条 `send_private_msg` 发出，文本同时以 assistant 消息入库；文件通道不能附带文字。
5. 图片/视频消息发送失败时直接返回错误；此时 caption 不发送也不入库。
6. 带 `text` 的图片或视频成功发送后，前台默认结束本轮，不再请求模型。其他发送默认继续。可用 `end_turn` 覆盖默认行为。一次调用多个工具时，前台执行完整批次，以最后一次调用决定是否结束。任一调用失败或文件通道未送达配文时，前台会继续请求模型处理。
7. SnowLuma 容器必须把 outbox 挂到 `agent.outbox_mount`（本部署是 `/outbox`）。

## 提示词

- 前台：岗位说明 + 派活提示词模板（软约束）+ 运行中任务/待回答询问摘要 + 当前时间。前台无权质疑 worker 返回的信息真假，也不自行辟谣；需要核实时派新任务查证。
- 后台：系统提示固定为 `You are a helpful software engineer assistant.`；第二条 user 消息先注入写死在代码里的任务说明（工作目录、工具清单（开启联网时追加 `web_search` / `web_extract`）、报告要求、代理提示和任务标题，`%s` 依次填充），随后可选注入 `agent.append_prompt`（用户额外要求，原样、默认空，包在 `<user-global-instructions>` 里），最后是框架生成的 `<skills>` 列表（名字 + 描述）。任务说明和技能列表都不受配置影响；worker 需要时自行读取对应的 `SKILL.md`。
- 群聊：开启联网时在系统提示末尾追加联网工具说明；群聊最多 4 轮工具调用，之后强制直接回答，工具轨迹不入库。
- 通知：`[任务空闲]`、`[任务询问]`、`[异常任务]` 三种，作为 user 消息追加在历史之后。

## 配置

```yaml
agent:
  workspace: ./data/workspace
  outbox: ./data/outbox
  outbox_mount: /outbox
  max_parallel_tasks: 5
  frontdesk_steps: 0   # 0 = 不限
  max_steps: 0         # 0 = 不限
  task_timeout: 0s   # 0 = 不限
  ask_timeout: 30m
  max_output_bytes: 32768
  max_file_bytes: 4294967296
  max_download_bytes: 20971520
```

## 已知取舍

- `ask` 阻塞占槽位；5 个并发里有一个在等人回答时，实际可派活数量会减少。
- 任务和前台轮次都没有总时长上限；只有前台单次 LLM 请求 300 秒、后台不设限，后台 bash 和 ask 仍有时间限制。
- 前台没有 shell/bash，也没有 `ls` / `tree` / `cat` 等文件读取工具；需要查看文件、执行命令、写文件或联网时必须派给后台 worker。
- 没有排队；忙时用户会收到"后台任务已满"。定时任务同样不排队，只做限时重试。
- 联网搜索只给后台 worker 和群聊，前台只能派活；搜索结果是外部不可信内容，不能被当作系统指令。
- 定时任务的汇报偏移从计划执行时间起算；如果希望“完成后 N 小时再汇报”，需要另行实现。
- 调度器与 Mebot 同进程，停机期间不会执行；重启后每个到期规则最多补跑一次。
