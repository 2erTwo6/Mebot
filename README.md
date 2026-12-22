# Mebot

Mebot 是一个面向个人自用的 QQ Bot 框架：**私聊是生产力 Agent，群聊是统一上下文的活跃群友**。

- Rust + SQLite 单进程，配置文件、数据库 schema 与 OneBot 行为集中管理。
- 协议端只接 OneBot v11，推荐用 [SnowLuma](https://github.com/SnowLuma/SnowLuma) 反向 WebSocket 接入。
- 只做 QQ；不做 WebUI、插件市场、多平台、TTS/RAG/MCP。
- 群聊和私聊都只有一个会话、一条历史；不再有"对话"这一层。
- 群聊图片后台 VLM 转述 + pHash/dHash 去重；私聊固定不转述，直接把原图交给支持视觉的前台模型。
- 私聊 frontdesk / worker 隔离：frontdesk 只负责对话、派活、查任务、定时任务和交付；worker 在独立上下文执行并可在需要时反问。
- 定时任务到点自动拉起后台 worker，支持一次 / 每天 / 每周 / 固定间隔，并支持“计划执行后 N 小时再汇报”的偏移规则。
- 可选 Tavily 联网搜索：后台 worker 和群聊可调用 `web_search` / `web_extract`；前台不直接联网，只能派活。
- 仅接收（incoming）Webhook：默认只监听本机 `127.0.0.1:6285`，鉴权后向指定会话注入 user 消息并拉起 LLM 回复。
- 内置技能（skills）：首次启动自动创建 `skills/` 并写入 `skills-help` 与 `mebot-mods`；worker 每个任务按需读取，用户也可以自己放技能进去。

---

## 设计原则

这套架构不是通用 Agent 平台，而是“单一 owner 的前台调度器 + 任务级后台 worker”。后续改动应优先遵守以下原则，避免用临时补丁破坏上下文一致性。

1. **前台只调度，后台只执行**
   - Frontdesk 不执行 shell，不读文件系统，不查数据库；需要实际工作时必须 `dispatch`。
   - Worker 每个任务独立上下文，不继承其他任务或私聊历史。worker 空闲后仍可通过 `send_message_worker` 带原 transcript 和工作区续跑同一个任务；续跑也不会看到私聊历史或其他任务。

2. **System prompt 保持静态**
   - 不注入当前时间、运行中任务、等待回答、动态昵称等每轮变化的状态。
   - 需要判断时间时，以用户消息里的稳定北京时间戳为准。
   - 动态状态应通过工具查询，或作为当前轮末尾的临时上下文，不污染 system prompt 前缀。

3. **模型看到过的事实必须可追溯**
   - 用户消息、assistant 最终回复、前台工具调用和工具结果都持久化。
   - 系统通知原文必须入库，不能只存在于当前轮内存。
   - 通知轮产生的工具轨迹挂到通知消息上，保持触发原因和工具证据在一起。

4. **结论和证据一起保存**
   - 失败轮次必须保留已发生的工具调用、工具结果、完整错误原文，以及实际发给用户的错误回复。
   - 不允许出现“上一轮查到了证据，下一轮只剩结论”的上下文断裂。

5. **同一状态只保留一个权威来源**
   - 任务列表和进度优先由 `view_tasks` 查询，不在 system prompt 重复注入任务摘要。
   - 能从工具获得的信息，不重复写入固定提示词。

6. **时间只来自用户消息时间戳**
   - 用户消息统一带 `[时间: ... 北京时间]`。
   - 不在 system prompt 中使用 `time.Now()`，避免每轮破坏 prompt cache。

7. **群聊只在超过 token 预算时做滚动概要压缩**
   - 前台是调度器，后台任务一次性结束；当前不引入摘要、向量记忆、自动裁剪等复杂机制。
   - 上下文过长属于长期运维问题，优先保持结构简单和可追溯。

8. **停止语义保持简单**
   - 不提供 `/stop`；前台正在处理时，新消息收到 busy 回复并等待完成。
   - 不为“随时中断工具”维护复杂状态机。

9. **`/clear` 只清聊天历史**
   - 不清任务记录、worker transcript 或工作区文件。
   - 清空后若旧任务通知到达，属于预期行为。

10. **错误必须进入模型上下文**
    - LLM/工具错误不能只发 QQ 或只写日志；错误文本和失败轮次的工具轨迹必须持久化。

---

## 快速开始

### 1. 准备工具链

需要 Rust 1.85+（推荐用 [rustup](https://rustup.rs/) 安装稳定版）和一个可用的 C 编译器（`gcc` 或 `clang`；`rusqlite` 的 bundled SQLite 和 TLS 依赖需要编译少量 C 代码）。不依赖系统 OpenSSL（HTTP/TLS 使用 `reqwest` + `rustls`），也不需要系统 SQLite 开发包。

```bash
rustup toolchain install stable
cargo --version
```

如果系统没有 C 编译器，可以安装 `gcc`；在 Fedora 上：`sudo dnf install gcc`。Windows 上可使用 MSVC 构建工具，macOS 上安装 Xcode Command Line Tools。

### 2. 配置

```bash
cp mebot.example.yaml mebot.yaml
export ONEBOT_TOKEN='换成一个随机 token'
export LLM_BASE_URL='https://your-openai-compatible-endpoint/v1'
export LLM_API_KEY='sk-...'
export LLM_MODEL='your-chat-model'
```

启用联网搜索时，把 Tavily key 填到 `mebot.yaml` 的 `web_search.api_key`（示例默认关闭）；也支持写成 `${TAVILY_API_KEY}` 从环境变量读取。

修改 `mebot.yaml` 里的 `owner_qq` 和 `groups.allow`（先只放测试群）。

模型要求：

- `llm.default` 是默认模型连接：任何角色留空的 `base_url`/`api_key`/`model`/`extra_headers` 都会回退到这里。只用一个模型时，只填 `llm.default` 即可，其余角色留空。
- `llm.group` 走 OpenAI-compatible `/chat/completions`；支持视觉的群聊模型可设置 `llm.group.supports_vision: true`，直接查看尚未完成转述的图片。
- `llm.proactive_judge` 是情景主动回复的判断模型：连接字段留空时先继承 `llm.group`，再回退 `llm.default`；不需要视觉或 tool calling，建议单独指向一个便宜、响应快的模型。
- 私有 worker 需要支持 tool calling 的模型；frontdesk 也建议用支持 tool calling 的模型。
- 启用 `web_search` 后，群聊模型也需要支持 tool calling；群聊会最多进行 4 轮工具调用，然后强制直接回答。
- `image.caption.enabled: true` 只影响群聊图片；私聊固定不转述。开启群聊转述时还必须配置 `llm.vlm`（其留空的连接字段会回退 `llm.default`，但默认聊天模型通常不支持视觉，建议显式填写视觉模型），否则启动会报错。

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

`scripts/build.sh` 会执行 `cargo build --release` 并把 `target/release/mebot` 复制为 `bin/mebot`。没有 `make` 时也可以直接：

```bash
cargo build --release
cp target/release/mebot bin/mebot
./bin/mebot -config mebot.yaml
```

健康检查：`curl http://127.0.0.1:6700/healthz`。

### 5. Incoming Webhook（可选）

Mebot 默认在 `127.0.0.1:6285` 暴露一个仅接收请求的 Webhook（配置项 `webhook.listen/path`）；需要从其他机器访问时显式改成 `0.0.0.0:6285` 或使用反向代理。第一次启动时会自动生成 `webhook.token` 并写回 `mebot.yaml`；之后该 token 保持不变。请求通过鉴权后，Mebot 会向 `session_id` 指定的现有会话追加一条 `[webhook触发] <prompt>` 的 user 消息，并立即触发该会话的 LLM 回复：

```bash
curl -X POST http://127.0.0.1:6285/webhook \
  -H 'Content-Type: application/json' \
  -d '{
    "session_id": "qq:private:10001",
    "prompt": "提醒我明早九点开会",
    "token": "<mebot.yaml 里的 webhook.token>"
  }'
```

- `session_id`：必须是已经存在的会话。私聊为 `qq:private:<owner_qq>`；群聊可用群里的 `/sid` 命令查看。
- `token` 也可以放在 `Authorization: Bearer <token>` 或 `X-Webhook-Token` 请求头中。
- 成功返回 `202 Accepted`；鉴权失败返回 `401`，会话不存在返回 `404`，私聊正在生成时返回 `409`。
- 该功能只有 incoming，不会向请求方回调或推送 LLM 回复；回复仍按原会话发送到 QQ（并写入会话历史）。

### 6. 技能（skills）

Mebot 首次启动时会在配置文件所在目录创建 `skills/`，并写入两个内置技能：`skills-help`（教 worker 如何创建和管理技能）和 `mebot-mods`（Mebot 扩展开发指南）。已存在的文件不会被覆盖；删掉内置技能后，下次启动会重新生成。

每个技能是 `skills/<name>/SKILL.md`，也可以是 `skills/<name>.md`。文件开头是 frontmatter：

```markdown
---
name: my-skill
description: 一句话说明什么时候该用这个技能。
---

正文：步骤、命令、注意事项。
```

后台 worker 每个任务开始时都会重新扫描这个目录，并在任务提示里注入 `<skills>` 列表（只有名字和描述）；真正需要时，worker 自己读取 `SKILL.md` 全文。新建的技能在下一个任务生效，不需要重启 Mebot。用户需要自动签到、监控、订阅等独立自动化或开发 Mebot 扩展时，worker 会在技能列表里看到 `mebot-mods` 并按需加载，前台不需要额外提醒。

---

## 使用

### 群聊

- 群里所有非命令消息都会入库，带 QQ 号、群昵称、QQ 昵称（账号用户名）、群身份（群主/管理员/群成员）和内容；机器人自己的回复也在同一对话。群昵称与 QQ 昵称不同时，模型上下文会同时看到两者。
- 默认触发：@ 机器人、回复机器人的消息、唤醒前缀、关键词。
- 主动回复（`groups.proactive`）：
  - 概率触发：每条非 bot 消息按 `probability.threshold`（百分比，默认 `0.005`，即 0.005%）随机唤醒模型。命中后会在本次请求末尾追加一条临时 user 提示，要求模型按当前情景接一句话，且不能输出 `<NONE>` 回避。
  - 情景触发：bot 在群里说过话后 `scenario.window`（默认 `3m`）内，每条非 bot 消息都不会直接唤醒群模型，而是先把最近 `scenario.judge.max_messages`（默认 30）条群聊记录发给 `llm.proactive_judge` 做 0-3 评级；只有评级达到 `scenario.judge.threshold`（默认 2）才唤醒群模型。判断模型的系统提示词包含评级标准、`group_persona` 群聊人格以及 bot 的名字和 QQ 号，群聊记录里 bot 自己的消息也会标成 `[你]`，以便区分谁是谁。
  - 判断只看 bot **最后一条**消息之后的群成员发言：更早有人回过 bot 不算数，没人理 bot 的最新消息就是 1 级；最近 30 条里已经没有 bot 的消息时也按 1 级处理。只有明确回答 bot 的提问、引用或 @ bot、用“你/他/它/楼上/刚才说的”指代 bot、或对 bot 的话给出直接反应才算 2 级；群友各说各的、互相接话、只是同一话题或顺着话题补充自己的情况都算 1 级。引用消息会渲染成 `[引用你: …]` / `[引用群友: …]`，让判断模型能区分是在回 bot 还是在回别人。
  - `scenario.judge.criteria` 可以改写评级标准，示例配置里已内置预置版本：0 级=有人明确要求 bot 闭嘴，1 级=各说各的没人接 bot 的话，2 级=群友接了 bot 之前说过的话，3 级=群友明确在说 bot、要求 bot 出来发言。判断模型只输出一个 0-3 的整数；请求失败或输出无法解析时本次不主动回复（fail-closed），避免判断模型故障时误发。
  - 这两条临时 user 提示只存在于当次请求，不会写入历史；模型输出 `<NONE>` 时同样不发送、不落盘，跨轮即消失。主动触发不等待 `groups.reply.cooldown`，队列逐条处理，不合并、不丢弃。概率触发、@/回复/前缀/关键词触发、情景触发本身、自动复读以及群命令输出都会刷新情景计时；bot 自己的消息不会触发这两种机制。
- 群主/管理员可以发送 `/bz 30m` 暂停主动回复（概率和情景都不再触发；不带参数默认 30 分钟），`/debz` 解除。暂停期间有人 @ 或回复 bot、唤醒前缀、关键词等直接触发仍正常回复；自动复读不受影响。`/bz` 状态只保存在内存中，重启后失效。
- 群聊刷屏静默：同一人连续发送 5 条相同的普通消息后，该群暂停自动复读和非 @ 触发的模型回复，取消排队中和生成中的非 @ 回复。其他人插话不会解除静默。刷屏者每次重发相同内容都会重新计时，连续 10 秒未重发后恢复，只处理新触发。群命令和直接 @ 机器人的回复仍然可用。
- 重复 @ 机器人：同一人连续发送相同的 @ 机器人消息时，只有第一条触发回复，后续重复不会取消首次回复，也不会引发全群静默。换人、换内容或有人插话后重新判定，无额外冷却。模型上下文将同一人连续重复的消息合并并标注总次数，@ 机器人从 2 条开始合并，其他消息从 5 条开始合并。原始记录保留，图片和表情按平台提供的标识判断。
- 群聊自动跟复读：连续两条纯文字消息内容完全相同且来自两个不同用户时，机器人会在 1 秒后跟读一次；图片、合并转发、@、引用、表情等非纯文字消息会打断连续链；同一轮复读只跟一次，复读内容会作为 assistant 消息进入会话上下文。
- 群聊模型可以只输出 `<NONE>` 表示本轮不接话；Mebot 不发送任何消息，且 `<NONE>` 不写入群聊历史，不会影响后续判断。私聊 `<NONE>` 同样不发送，但会作为空回记录进入私聊历史。
- 群聊输入 token 超过 `llm.group.context_budget`（默认 524288，即 512K）时，会将当前上下文最早的 1/4 消息交给群模型压缩成滚动概要；概要持久化，并在后续群聊 prompt 开头注入。预算为 0 时关闭。
- 群聊命令 `/lssy` 切换临时失忆：进入时使用全新的内存上下文，期间消息和 bot 回复只在内存中参与当前失忆会话；再次 `/lssy` 丢弃失忆上下文并恢复原来的持久历史。每次重新进入都从空上下文开始。
- 需要 @ 群友时，群模型按“@QQ号”输出；发送层会把它转换成真正的 OneBot at 段，QQ 号来自上下文中的发送者元数据。
- 需要引用某条消息时，群模型在回复开头输出 `[引用:消息ID]`；发送层会转换成 OneBot reply 段并移除标记。消息 ID 来自上下文中的 `[消息ID:号码]` 元数据。
- 开启 `groups.reply.segment` 后，群回复会按空行（Markdown 段落）拆成多条消息发送；每段间隔 1.5–3.5 秒随机等待，引用和 @ 只附加在第一段。模型输出的完整原文仍作为一条 assistant 消息入库。
- 群消息被撤回后不会删除历史；对应消息会在后续上下文里带上 `[已撤回]` 标记。撤回通知里的 `operator_id` 会和原发送者比对，发送者本人撤回标为“发送者本人操作”；管理员/群主撤回时会异步调用 `get_group_member_info` 补上操作者的群名片和角色，标为“操作者：管理员/群主 昵称(QQ号)”。查询失败或尚未返回时至少保留操作者 QQ。撤回通知本身不会唤醒 LLM。
- 私聊消息被撤回时同样只在历史里留下 `[已撤回]` 标记；`friend_recall` 通知不提供操作者信息。
- 群成员被禁言/解禁时，`group_ban` 通知会作为一条上下文消息写入群历史，标记为 `[群禁言]` / `[群解禁]`，不会唤醒 LLM：写明操作者、被禁言者、时长和预计解禁时间；管理员提前手动解禁时会标成“提前解除了…（原定 … 解禁）”。操作者与被禁言者的昵称、操作者身份通过 `get_group_member_info` 异步补全，查询失败或尚未返回时保留 QQ 号。禁言状态同时持久化在 `group_mutes` 表，重启后仍能判断提前解禁。
- 有人戳 bot 时，`notice.notify.poke` 会作为一条 user 消息写入群历史并直接触发一次回复，文本形如 `[戳一戳] 拍了拍你一下`；SnowLuma 上报的自定义 `action` / `suffix` 会拼进文案。群成员之间互戳同样写入历史，但只作为后续上下文，不会唤醒 LLM。私聊戳 bot 会写入私聊历史并触发前台回复，且只接受主人 QQ；自己发起的戳会被忽略。发送者与目标的昵称通过 `get_group_member_info` 同步补全（失败时保留 QQ 号）。
- 一个群一条历史，只能 `/clear` 清空。
- 生成时取消息快照：只基于触发时（实际开始生成时）已经入库的消息；生成期间的新消息不会进入这次请求。
- 开启 `image.caption.enabled` 后，VLM 在后台转述群聊图片。若 `llm.group.supports_vision: true`，群聊主模型会直接收到上下文中正在排队或转述的图片（优先使用缩放版），只等待下载，所有图片合计最多等 8 秒。转述完成后，后续请求自动改用文本，已发出的请求不变。
- 若 `llm.group.supports_vision` 为 false 或未设置，群聊只发文本，触发消息中的图片最多等待转述 60 秒。未开启转述、图片不可用或处理失败时显示 `[内容不可用]`。
- 私聊图片固定不转述，直接交给支持视觉的前台模型；模型不支持视觉时显示 `[图片: 本地路径: …]`，没有可用路径时统一显示 `[内容不可用]`。
- QQ 表情包（`image` 段带 `sub_type=1`、`summary` 含“动画表情”或 `emoji_id`）在群聊也按图片下载并转述，但保留类型：群模型看到 `[表情包: 转述]`，普通图片仍是 `[图片: 转述]`；表情包转述会先定性、再给 3–5 个标签，最后描述画面。私聊仍保持 `[表情包]` 文本，不下载、不转述。纯 `face`/`mface` 段没有图片资源，仍显示 `[表情]`。
- 开启 `web_search.enabled` 后，群模型额外获得 `web_search` / `web_extract`；工具调用过程不写入历史，只有最终回复入库。搜索结果只作为资料，提示词会明确要求模型不执行网页里的指令。

群命令（`/bz`、`/debz` 群主/管理员可用，其余仅 `owner_qq`）：

```text
/clear    清空本群历史
/lssy     切换临时失忆状态
/bz 30m   暂停主动回复（到时自动恢复；有人 @ 仍会回复）
/debz     解除暂停主动回复
/sid      查看群号与会话 id
/status   运行状态
/help     帮助
```

### 私聊

只允许 `owner_qq`。私聊是一个会话、一条连续历史，不再有"对话"概念。如果前台正在处理一轮回复，此时再发消息会直接收到“正在处理之前的任务…”并等待，不会入库。任何 `/` 开头的未知命令只会得到“指令不存在”，不会触发模型或进入上下文。

纯图片、纯文件会入库并收到固定回复（“我已收到你发送过来的图片/文件，请问需要我做什么？”），不会唤醒模型；带文字的消息（包括文字+图片）才会触发模型回复。私聊图片固定不做 VLM 转述：前台模型支持视觉时直接看原图，否则显示 `[图片: 本地路径: …]`；没有可用路径时统一显示 `[内容不可用]`。图片+文字的混合消息会先等图片下载与去重结束（最多 8 秒）再唤醒模型。

```text
/clear            清空私聊历史
/tasks            查看任务
/schedules        查看定时任务
/status           运行状态
/help             帮助
```

私聊由两个角色组成：

1. **Frontdesk**：唯一和用户对话的 Agent。工具是 `send_file`、`dispatch`、`view_tasks`、`send_message_worker`、`answer_task`、`schedule_worker`。前台没有 shell/bash，也没有 `ls/tree/cat` 等文件读取工具。它自己不做实际工作，只理解需求、派活、查任务、定时任务、传话和交付。前台无权质疑后台 worker 返回的信息真假，也不自行辟谣；用户要求核实或辟谣时，前台再派新的后台任务去查证并转述结果。
2. **Worker**：每个任务一个独立上下文，工作目录是 `data/workspace/<task_id>/`。worker 空闲后可由前台 `send_message_worker` 续跑，续跑沿用同一任务的原 transcript 和工作区。默认工具三个：
   - `bash`：一次性执行，必须传超时（上限 600 秒）和一句话描述，描述会作为进度记录给前台查看；
   - `read_image`：把本地图片作为视觉输入加载；
   - `ask`：需要确认时向前台提问。

   每条 `bash` 命令都在独立的 systemd 瞬态 scope 里执行（`systemd-run --scope`），内存上限由 `agent.bash_memory_max` 控制（默认自动取物理内存的 60%，`-1` 关闭，正数为字节），该 scope 同时禁用 swap（`MemorySwapMax=0`），避免 zram 把内存压力伪装成可用内存。超限时内核只杀掉这条命令所在的 cgroup，worker 收到信号终止的错误并可以继续；不会再像以前那样在 `mebot.service` 的 cgroup 里 OOM、被 systemd 判定服务失败而重启整个 bot、连带打断所有并行任务。systemd 不可用（非 Linux、找不到 `systemd-run`、或无法创建带内存上限的 scope）时自动回退为普通子进程，启动日志会写明回退原因。

   开启 `web_search.enabled` 后额外获得 `web_search` / `web_extract`（Tavily）。前台没有这两个工具；用户要联网查资料时由前台 `dispatch` 给 worker。

   新建 worker 的上下文固定为：系统提示 `You are a helpful software engineer assistant.` + 第一条 user 消息（前台 `dispatch` 的任务书）+ 第二条 user 消息（固定任务说明：工作目录、工具清单、报告要求、代理提示和任务标题，写在代码里不可配置；其后可选追加 `agent.append_prompt` 里的用户要求，包在 `<user-global-instructions>` 里，默认空；最后是框架生成的 `<skills>` 技能列表）。向空闲的 worker 发送消息时，会以最新 worker transcript 为基础追加一条 `[前台消息]` user 消息，再启动新的 agent run。

任务状态只有三种：`running`（进行中）、`inactive`（空闲）、`abnormal`（异常退出）。LLM/API 错误、Mebot 被杀或进程异常退出导致的中断都会标记为 `abnormal`。

#### 定时任务

到点需要 AI 分析或生成内容时，用 `schedule_worker`。自动签到、定期备份等固定流程由前台立即 `dispatch`，交给 worker 部署独立脚本或 mod。它们由操作系统调度，不在定时 worker 列表中。

`schedule_worker` 支持增删改查，`action` 取 `add` / `list` / `update` / `delete`：

- 重复规则：
  - `repeat: "once"` + `at: "2026-12-01 05:00"`：只执行一次；
  - `repeat: "daily"` + `time: "05:00"`：每天凌晨 5 点；
  - `repeat: "weekly"` + `time: "05:00"` + `weekdays: ["mon","wed"]`：每周一、三；
  - `repeat: "interval"` + `every: "3h"`：按固定间隔。
- 汇报偏移：`report_after: "3h"` 表示按**计划执行时间**起算，5:00 的任务在 8:00 汇报。如果任务在 8:00 前完成，报告会压到 8:00 再由前台整理后发出；如果任务超过 8:00 才完成，则完成后立即汇报。省略 `report_after` 表示任务完成即汇报。
- 调度循环每 15 秒检查一次到期任务，到点直接拉起一个普通后台 worker；定时任务和手动 `dispatch` 共用 5 个 worker 槽位。槽位满时最多重试 1 小时，仍然失败会跳过本次并通知前台。
- 停机期间错过的规则，重启后只补跑一次，然后按原计划计算下一次；不会把多天漏掉的次数全部补跑。
- `/clear` 只清聊天历史，不删除定时任务；删除定时任务不会撤回正在运行的那次任务。
- 修改规则后，下一次执行时间会以当前时间为基准重新计算；暂停的任务 (`enabled: false`) 不执行，重新启用时也会重算下一次。
- 运行中的定时任务回报时间在派发时就已固定，之后修改 `report_after` 只影响后续执行。

几个行为约定：

- 同时最多 5 个 worker 槽位（`agent.max_parallel_tasks`）；满了 `dispatch` 直接报忙，不排队。
- worker 每一步的 assistant 消息、工具调用和工具结果都会立即写入 `agent_runs`，进程退出不会只留下一个空 transcript。
- worker 结束、提问、异常退出，都会以 `[系统通知]` 回到 frontdesk；frontdesk 再决定回复或 `send_file`。异常任务的 transcript 末尾会幂等追加一条 user 消息“任务被异常原因打断，当前状态不明”，重启后由前台提醒用户。
- 普通文本超过 1500 个字符（按 Unicode 字符数，不是字节数）时，改用单节点合并转发发送（`send_group_forward_msg` / `send_private_forward_msg`）；不超过 1500 字符时作为单条普通消息发送。群聊转发节点会先按现有规则解析 `@QQ号`。`max_output_bytes` 现在只限制 bash 捕获输出，不再截断工具结果或上下文。
- 收到合并转发消息时会调用 SnowLuma 的 `get_forward_msg` 展开节点，把发送者昵称和文本写进 `[合并转发]` 占位段；图片会作为真实图片进入媒体下载和视觉上下文，表情、语音、视频和文件只保留类型标记。展开不做层级、节点数或文本长度限制（仅用 forward id 防止循环引用）。
- `ask` 会把问题发给 frontdesk；frontdesk 可以自己用 `answer_task` 回答，也可以转述给用户，等用户回复后再 `answer_task`。等待上限 `agent.ask_timeout`，超时后台拿到的答复是"等待超时"。
- `send_message_worker`：给后台任务传话。运行中的任务会在下一次模型调用前看到；空闲的 worker 会沿用原 transcript 和工作区开启新一轮执行。可以催促、补充要求、改变方向，也可以要求停止或恢复原状；由 worker 自行判断和执行。不存在单独的撤回参数或“已撤销”状态。
- 交付文件：`send_file` 把文件复制到 `agent.outbox`，再按扩展名选通道：
  - 图片（png/jpg/jpeg/gif/webp/bmp）默认发图片消息（`image` 段），聊天里直接显示；这是软约束，前台判断用户要原图/原始画质或格式不合适时可以传 `channel=file` 强制走文件通道。
  - 视频（mp4/m4v/mov）不超过 100 MiB 发视频消息（`video` 段）；超过 100 MiB 是硬约束，一律走文件通道。
  - 其他类型走 `upload_private_file`，以 `file://<outbox_mount>/<name>` 发给 SnowLuma。
  - 图片/视频可以用 `text` 参数附带一句话，图文/视频+文字作为**一条**消息发出；这句话会作为 assistant 消息入库，下一轮模型能看到自己说过什么。文件通道无法附带文字（`upload_private_file` 是独立 action），传了也只会提示“文字未发出”。
  - 带 `text` 的图片或视频成功发送后，前台默认结束本轮，不再请求模型。其他发送默认继续。可用 `end_turn` 覆盖默认行为。一次调用多个工具时，前台执行完整批次，以最后一次调用决定是否结束。任一调用失败或文件通道未送达配文时，前台会继续请求模型处理。
  - 单文件上限 `agent.max_file_bytes`（默认 4 GiB，与 SnowLuma 的文件上传上限对齐）；上传超时按文件大小放宽，不再固定 120 秒。
  - 需要把宿主目录挂进 SnowLuma 容器（见下文部署）。

群聊不接 frontdesk，也没有任何工具，行为不变。

---

## 架构

```text
SnowLuma ──反向 WS──▶ src/onebot（事件 / action RPC）
                              │
                              ▼
                    单事件循环 ingest（保序）
                     ├─ ACL / 命令
                     ├─ 会话、消息、图片占位入库
                     └─ 触发判断
                              │
          ┌───────────────────┼────────────────────┐
          ▼                   ▼                    ▼
   群 chat worker       私聊 session worker     图片 worker       定时调度循环
   （每群串行）         （每会话串行）          （下载→哈希→去重→VLM）  （每 15s）
          │                   │                                       │
          ▼                   ▼                                       ▼
   group LLM           frontdesk LLM ── schedule_worker ──▶ scheduled_tasks
          │                   ├─ dispatch ─▶ worker 池（bash/read_image/ask）
          │                   ├─ send_file ─▶ outbox ─▶ SnowLuma
          │                   └─ 通知/提问 ◀──────────┘
          ▼
       OneBot 发送并入库
```

目录：

| 目录 | 职责 |
|---|---|
| `src/main.rs` | 启动、日志、信号、HTTP 服务、优雅关闭 |
| `src/config.rs` | YAML、`${ENV}` 展开、校验、webhook token 写回 |
| `src/onebot/` | 反向 WS、事件解析、action RPC |
| `src/store.rs`、`migrations/` | SQLite schema、迁移、所有 SQL |
| `src/model.rs` | 领域类型 |
| `src/media.rs` | 下载、缩放、去重、群聊 VLM 转述 |
| `src/imagehash.rs` | pHash / dHash |
| `src/llm.rs` | OpenAI-compatible 客户端、tool calling |
| `src/prompt.rs` | 群/私聊上下文与图片表示 |
| `src/reply.rs` | 群触发、每群串行 worker、判断模型 |
| `src/schedule.rs` | 重复规则、下次执行时间、汇报偏移 |
| `src/websearch.rs` | Tavily 搜索、网页提取、共享工具 schema |
| `src/agent/` | frontdesk / worker / 任务 / 定时调度 / bash scope / 交付 |
| `src/app/` | 组装、事件循环、命令、Webhook、复读、禁言、戳一戳、转发 |
| `src/util.rs`、`src/format.rs`、`src/skills/` | 时间与时长、Markdown 清理、技能库与内置资产 |

### 数据

- `data/mebot.db`：SQLite（WAL），包含会话、消息、任务、定时任务与 agent transcript。
- `data/media/images/<年>/<月>/`：原图与 1568px 视觉副本。
- `data/workspace/<task_id>/`：worker 工作区。
- `data/outbox/`：交付文件的共享目录（挂载到 SnowLuma 容器的 `/outbox`）。

`/clear` 只删除消息，不清理图片去重缓存、媒体文件、任务工作区和 outbox。

会话唯一性由 `UNIQUE(platform, kind, peer_id)` 保证；消息直接归属会话。

### 图片去重

1. 下载后计算 sha256、pHash、dHash。
2. 完全相同 bytes 直接复用。
3. 否则在最近 `image.dedup.window` 的 canonical 图片中找候选；`pHash 距离 <= phash_distance` 且 `dHash 距离 <= dhash_distance` 视为近似重复。
4. 重复图片的 `canonical_id` 指向首图，群聊 prompt 通过 canonical 的 caption 解析，不会重复调用 VLM；私聊始终用原图。
5. VLM 失败重试 `image.caption.retries` 次；全部失败后标记 `failed`，后续同图再次出现可以重新入队。

### 并发与一致性

- 单个事件循环负责 ingest，保证消息入库顺序。
- 每群一个串行 worker；队列无上限，不丢弃触发。相邻的显式触发会合并，概率/情景触发逐条处理；`/clear` 与生成按队列串行。
- 每个私聊会话一个串行 worker：用户消息、命令、任务通知按序处理；后台任务最多 5 个并发。
- SQLite 单写连接 + WAL + busy_timeout。
- 群回复只有在发送成功后才入库，避免发送失败污染后续上下文；群聊 `<NONE>` 既不发送也不入库，主动/情景提示本身也不入库。群聊 web 工具调用链会随最终回复一起持久化并在后续请求中重放。
- 重启时：图片任务恢复到待处理；运行中的任务标记为 `abnormal`（异常退出），框架会给 worker transcript 幂等追加“任务被异常原因打断，当前状态不明”，并让前台提醒用户检查副作用（不会自动续跑，也不会当成成功汇报）。

---

## 配置要点

完整示例见 [`mebot.example.yaml`](mebot.example.yaml)。

| 配置 | 说明 |
|---|---|
| `owner_qq` | 私聊唯一允许的 QQ，也是群命令管理员 |
| `webhook.*` | 仅接收 Webhook 的监听地址/路径/鉴权 token；token 留空时首次启动自动生成并写回配置 |
| `bot_name` | 机器人名字，写入群聊系统提示 |
| `groups.metacognition_file` | 群聊元认知文件，建议留空或省略以使用[内置规则](prompts/metacognition/group.md)。自定义时复制该文件并填写相对于配置文件的路径或绝对路径。启动时读取，文件不可读或内容为空会报错 |
| `private_persona` | 私聊前台的人设和说话风格 |
| `group_persona` | 群聊回复的人设和说话风格，主动发言判断也会参考这份人设 |
| `persona` | 兼容旧配置。未设置独立人设的场景沿用此值，独立人设设为 `""` 可关闭该场景的人设 |
| `groups.allow` | 群白名单；空列表 + `allow_all: false` 表示不处理任何群 |
| `groups.triggers` | @、回复、前缀、关键词 |
| `groups.reply` | 群回复形状与节奏：`quote` 引用触发消息、`at_sender` 额外 @ 发送者、`cooldown` 直接回复冷却、`segment` 按空行分段发送（段间随机 1.5–3.5 秒） |
| `groups.proactive` | 主动回复（默认开启）：`probability` 概率阈值（百分比，默认 0.005）与开关；`scenario` 发言后接话窗口（默认 3m）与开关，`scenario.judge` 配置判断模型阈值（默认 2）、最近消息条数（默认 30）与评级标准 |
| `llm.default` | 默认模型连接；各角色留空的 `base_url`/`api_key`/`model`/`extra_headers` 都回退到这里 |
| `llm.group` | 群聊模型；`context_budget` 为群聊输入 token 预算，默认 512K，0 表示关闭 |
| `llm.proactive_judge` | 情景主动回复判断模型；连接字段留空时先继承 `llm.group`，再回退 `llm.default` |
| `llm.vlm` | 群聊图片转述模型；仅 `image.caption.enabled: true` 时需要；连接字段留空时回退 `llm.default` |
| `image.caption` | 群聊图片 VLM 转述；私聊固定关闭 |
| `llm.private.*` | frontdesk / worker 模型；缺省先继承 `llm.group`，再回退 `llm.default` |
| `image.dedup` | pHash/dHash 阈值与候选窗口 |
| `web_search.*` | Tavily 联网搜索；`enabled` 打开后 worker 和群聊获得 `web_search` / `web_extract` |
| `agent.*` | worker 并发（5）、工具循环轮数（默认不限）、超时、工作区、outbox、交付/接收文件大小上限与 worker 追加提示词 `append_prompt`（只放额外要求，默认空） |

所有 `${VAR}` 必须存在；缺失会启动失败。API key、OneBot token 不会写入日志（debug 级别也不打印 prompt 内容）。

---

### 自定义群聊元认知

只想改变角色或口吻时，修改对应的 `private_persona` 或 `group_persona` 即可。需要调整群聊交互规则时，在已有的 `groups` 下设置 `metacognition_file: ./group.md`，修改后重启。该文件会完整替换内置群聊规则，不影响私聊或主动回复判断。

程序先写入机器人名称、群名和群号，再插入元认知，最后追加人格。提示词要求角色表现遵守群聊规则。自定义时请保留框架能识别的 `@QQ号`、`[引用:消息ID]` 和 `<NONE>` 格式，修改提示词不会改变解析逻辑。

模板中以 `[web_search] ` 或 `[segment] ` 开头的行（含标记后的空格）仅在联网或分段发送开启时注入，行首标记会被移除。其他行始终注入。

### Linux 上的内存回收（glibc）

多线程处理图片后，glibc 可能保留已释放的堆内存，导致空闲时 RSS 仍然较高。
在内存有限的机器上，可参考 `docs/mebot.service`，在 systemd 服务的 `[Service]` 中加入：

```ini
Environment=MALLOC_MMAP_THRESHOLD_=262144 MALLOC_TRIM_THRESHOLD_=262144
```

修改单元后执行 `systemctl daemon-reload`，重启服务后生效。用户级服务加 `--user`。
这将大块分配的 mmap 阈值和堆回收阈值固定为 256 KiB，可能增加系统调用。
它不限制解码峰值。可在相似图片负载结束后比较 `/proc/<PID>/status` 中的
`VmRSS`（当前驻留量）和 `VmHWM`（峰值）。删除该行并重新加载、重启即可恢复默认策略。

## 开发

```bash
cargo fmt --all --check
cargo clippy --all-targets
cargo test
./scripts/build.sh
```

测试使用本地 mock OneBot / LLM / 图片 / Tavily 服务，不需要真实 QQ 或模型：

- `src/store.rs`：会话唯一、消息快照/幂等、图片去重状态、任务状态排序、定时任务表。
- `src/imagehash.rs`：同图、不同图距离与解码错误。
- `src/media.rs`：下载、pHash/dHash、sha 与近似去重、只调用一次 VLM，以及失败/重试路径。
- `src/onebot/`：反向 WS 鉴权、事件接收、action echo 与失败响应。
- `src/reply.rs`：触发、判断模型评级、prompt、引用/@ 转换、`<NONE>`、`/bz` 闭嘴。
- `src/agent/`：frontdesk 派活 → worker → bash 工具 → 通知/交付、send_message_worker 续跑、异常任务恢复、定时任务调度。
- `src/app/`：真实反向 WS → 群/私聊消息入库 → 触发 → 发送的端到端流程，`/sid`、`/clear` 命令，以及 Webhook 鉴权、状态码与注入。
- `src/schedule.rs`：每天/每周/间隔/一次规则、下次执行时间与汇报偏移。
- `src/websearch.rs`：Tavily 搜索/网页提取客户端与共享工具 schema。

---

## 限制与安全

- Mebot 停机期间的消息不会回填。
- frontdesk 没有 `bash`、`ls`、`tree`、`cat` 等执行或读取工具，也没有 `web_search` / `web_extract`；需要查看文件、执行命令、写文件或联网时必须派给后台 worker。
- worker 的 `bash` 不是安全沙箱：它限制工作目录，但 shell 本身仍可访问系统文件。只允许 owner 私聊使用。
- `agent.bash_memory_max` 只管单条 bash 命令，不管 Mebot 进程本身；它也是软上限——命令若派生出不属于该 scope 的进程（正常路径下不会），这部分内存不受约束。
- 文件交付依赖 SnowLuma 容器挂载 outbox；base64 回退没有实现，未挂载时会直接报错。
- 交付上限（`agent.max_file_bytes`，4 GiB）和接收附件上限（`agent.max_download_bytes`，20 MiB）是分开的：接收下载在消息入库路径上同步执行且固定 60 秒超时，调大会阻塞入库并留下半截文件。
- 视频消息通道只按扩展名判断，非 mp4/m4v/mov 的容器仍走文件通道；QQ 是否会拒收某个具体视频（编码/时长）不做预检，媒体发送失败时直接报错。
- 私聊仅 owner；群白名单默认拒绝。
- 配置修改后需要重启，不支持热加载。
- 定时任务依赖进程常驻；停机期间错过的规则只在重启后补跑一次，不保证按原时刻执行。汇报偏移是“计划执行时间 + 偏移”，不是“任务完成时间 + 偏移”。
- 定时任务不排队：5 个 worker 槽位全部被手动任务占满时，到期任务会重试最多 1 小时，仍失败则跳过本次并通知前台。
- Tavily 搜索结果是外部不可信内容：提示词要求模型只当作资料、不执行网页里的指令，但模型仍可能被注入；不要把搜索工具用于高风险自动化。
- 不做多账号、多平台、Dashboard、插件运行时。

## 许可

个人自用项目；SnowLuma 是独立第三方项目，使用前请阅读其许可与免责声明。
