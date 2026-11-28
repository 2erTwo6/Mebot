# 私聊 Agent 工作流（v0.2）

这份文档描述 2026-11 重做后的私聊设计：去掉"对话"层、前台补齐读写与交付能力、后台只保留
bash / read_image / ask 三个工具。

## 目标

- 用户只跟前台说话；后台在独立上下文干活，拿不到聊天历史，也没有 QQ 发送能力。
- 前台能看文件、能交付文件、能撤回任务，不再只会派活。
- 复杂度优先：没有排队状态、没有 git 快照、没有持久化问答状态。

## 数据模型

只有会话一层：

- `sessions`：一个群或一个私聊 owner，一条历史。
- `messages`：直接归属 `session_id`，不再有 `conversation_id`。
- `tasks`：`session_id`、标题、任务提示词、状态、结果、错误、产物、时间。
- `agent_runs`：每次 worker/restore 的完整 transcript，用于审计和"撤回已完成任务"时恢复上下文。

旧库由 `002_session_only.sql` 直接清空重建；私人自用，不做迁移。

## 任务状态机

```
dispatch ──▶ running ──┬── worker 正常结束 ──▶ finished
                       └── revoke ──▶ (恢复流程) ──▶ revoked
```

- 没有 `queued`：5 个槽位（`agent.max_parallel_tasks`）满时 `dispatch` 直接报忙。
- 没有单独的"成功/失败"状态：失败写在 `error`，最终报告写在 `result`。
- 重启时残留的 `running` 任务被标记为 `finished`，`error` 记录中断原因。

## 前台工具

| 工具 | 作用 |
|---|---|
| `ls` / `tree` / `cat` | 看文件；`cat` 拒绝二进制，单次最多 64KB |
| `bash` | 只读沙箱：`systemd-run` + `ProtectSystem=strict` + `ProtectHome=read-only`，可联网，不能写本地文件 |
| `send_file` | 复制到 outbox，再走 OneBot `upload_private_file` |
| `dispatch` | 建任务并启动 worker；参数是标题 + 自由格式任务提示词 |
| `view_tasks` | 不传 task_id 时列出最近任务；传 task_id 可看该任务最近 20 次 bash 描述，limit=-1 看全部 |
| `interject` | 给运行中的任务传话；`cancel: true` 时走撤回恢复流程并把任务标为 `revoked` |
| `answer_task` | 把答案交给卡在 `ask` 的 worker |

## 后台工具

| 工具 | 说明 |
|---|---|
| `bash` | 一次性执行，`timeout_seconds` 和 `description` 必填，上限 600 |
| `read_image` | 读取本地图片；工具结果只放文本占位，图片作为下一条 user 消息注入 |
| `ask` | 向前台提问；内存阻塞等待，`agent.ask_timeout` 超时后返回"等待超时" |

模型返回的 `reasoning_content` 会随 assistant 消息原样回传，保证工具循环内推理模型的上下文连续；它也会写进 agent_runs 的 transcript，撤回恢复时可以续用。

发送给 QQ 的文本会先洗掉 Markdown 标识（标题、加粗、列表、代码围栏、链接等），但数据库里保存的仍是原始 Markdown，后续上下文照常带格式。

私聊还会把每一轮前台回复的思维内容写进 `messages.reasoning`，之后每一轮请求都把历史里 assistant 的 `reasoning_content` 一起带上（群聊不存也不回传）。历史不做 token 裁剪，也不会按 100 条截断；上下文有多长就发多长。

worker 系统提示要求最终报告给出产物绝对路径；运行结束后 `collectArtifacts` 再把工作区文件列表
补进通知里。

## 四条流程

### API 请求体

请求只带 `model`、`messages` 和 `tools`，不发送 `max_tokens`、`temperature`、`top_p`、`tool_choice` 等任何采样或上限参数；token 上限完全由服务端模型决定。

### 失败处理

模型报错或返回空内容时，直接把你收到的错误原文发给用户（前缀“出错了：”），不再有“我在，但这次没生成回复”这类兜底话术。

### 忙碌与停止

前台一轮生成期间，新的私聊消息不会入库也不会触发模型，直接回复“正在处理之前的任务，请等待，可输入/stop立刻停止，请在我处理完成后再次发送。”。`/stop` 会立即取消当前这一轮（LLM 请求与正在执行的工具），固定回复“已停止”，并把已发生的工具调用、被打断的工具响应以及“用户刚刚打断了你的操作”提示留在下一轮上下文里。任何 `/` 开头的未知命令只回复“指令不存在”，不进入上下文。

### 触发规则

私聊只有带可见文字的消息才唤醒前台。纯图片/纯文件入库后回一句固定的“我已收到你发送过来的图片/文件，请问需要我做什么？”，不调用模型；纯表情不回复。文字 + 图片的混合消息按文字处理，正常触发。

### 派活 / 完成

1. 前台调 `dispatch(title, prompt)`。
2. Manager 检查槽位，写 `tasks`（running），启动 goroutine。
3. worker 上下文只有「系统提示 + 任务提示词」，工具循环不限轮数（`agent.max_steps: 0`），只受任务超时约束。
4. 结束时写 `result` / `error` / `artifacts` / transcript，槽位释放。
5. 给前台发 `[系统通知] [任务结束] ...`，前台决定回复或 `send_file`。

### 询问

1. worker 调 `ask(question)`，注册 pending ask，给前台发 `[任务询问]`。
2. worker 在内存里阻塞，占一个槽位（A1 方案，简单优先）。
3. 前台可自己 `answer_task`，也可以把问题转述给用户；用户回复后前台再 `answer_task`。
4. 答案作为工具结果返回给 worker；超时返回"等待超时"；撤回时返回"succeeded/revoked"信号。

### 撤回

1. 运行中：`RevokeTask` 只置标记；若 worker 正在跑工具，等它结束；若卡在 `ask`，立即用撤回信号唤醒。
2. 循环在工具边界停下，为未执行的 tool_call 补上"未执行"结果，保证消息结构合法。
3. 注入撤回指令，走 `agent.revoke_steps` 步恢复循环（独立 10 分钟预算）。
4. 已结束的任务：从 `agent_runs` 最新 transcript 恢复上下文，再执行同样的恢复循环。
5. 最终状态 `revoked`，结果照常以通知发给前台。

### 文件交付

1. `send_file` 检查大小（`agent.max_file_bytes`，默认 20MB）。
2. 复制到 `agent.outbox`（宿主机路径），文件名冲突时加后缀。
3. 调 OneBot `upload_private_file`，路径是 `file://<agent.outbox_mount>/<name>`。
4. SnowLuma 容器必须把 outbox 挂到 `agent.outbox_mount`（本部署是 `/outbox`）。

## 提示词

- 前台：岗位说明 + 派活提示词模板（软约束）+ 运行中任务/待回答询问摘要 + 当前时间。
- 后台：工作目录、三个工具、恢复与报告要求、任务标题。
- 通知：`[任务结束]`、`[任务询问]`、`[任务已撤回]` 三种，作为 user 消息追加在历史之后。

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
  revoke_steps: 0      # 0 = 不限
  frontdesk_bash_timeout: 120s
  max_output_bytes: 32768
  max_file_bytes: 20971520
```

## 已知取舍

- `ask` 阻塞占槽位；5 个并发里有一个在等人回答时，实际可派活数量会减少。
- 任务、恢复、前台轮次都没有总时长上限；只有前台单次 LLM 请求 300 秒、后台不设限、bash 和 ask 仍有时间限制。
- 撤回不保证还原工作区外的副作用（装包、网络请求、家目录改动），只靠模型尽力恢复。
- 前台只读沙箱能读整机，包括 `mebot.env` 里的密钥；这是 owner-only 场景下的取舍。
- 没有排队；忙时用户会收到"后台任务已满"。
