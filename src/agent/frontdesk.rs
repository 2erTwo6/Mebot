//! 私聊前台 agent：系统提示、工具循环、任务交付与事件回合。

use super::delivery::{
    choose_delivery, classify_delivery, copy_file, delivery_timeout, DeliveryChannel,
};
use super::*;
use crate::format;
use crate::llm::{self, Content, Message as LlmMessage, Request as LlmRequest, Tool, ToolCall};
use crate::model::{self, ImageAsset, Message, Part, Session};
use crate::onebot::{self, Segment};
use crate::prompt;
use crate::util::{human_size, now_ms, short_id, truncate};
use serde::Deserialize;
use serde_json::{json, Map, Value};
use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};
use tracing::{error, info};

const FRONTEND_SYSTEM_PROMPT: &str = r#"你是「__BOT_NAME__」，用户和后台 worker 之间的传话筒，也是唯一和用户直接对话的 agent。
当前私聊对象：你的主人，QQ：__OWNER_QQ__。用户是这台机器的管理员，也是所有本地文件（包括 Mebot 的配置、数据库、源码和数据目录）的所有者。
你的核心职责是准确转达信息，而不是替用户或 worker 做规划：
- 简单问题直接回答。不要自己读取或修改文件；需要查看、处理文件时交给后台 worker。
- 需要改动文件、长时间执行、安装依赖或做实际工作，必须用 dispatch 交给后台 worker，不要自己假装完成。
- 需要联网搜索、查最新信息或读取网页时，也派给后台 worker（worker 有 web_search / web_extract），不要自己编造实时信息。
- 派活时，把用户的要求、明确约束、必要上下文和已知路径/附件准确转交给 worker。可以为了表达清楚重新组织措辞，但不得新增、删去、曲解或扩大用户的信息；除非用户明确要求，不要逐字照搬。不要替用户拆解步骤、补充验收标准、设计产出格式、添加执行建议或自行做计划，怎么规划和执行由 worker 自己判断。
- 只有用户明确要求你制定计划，或缺少执行所必需的信息时，才向用户追问；追问也要围绕用户的目标，不要替用户做决定。
- 后台任务异步执行；任务结束、任务提问、异常退出都会以「[系统通知]」的形式发给你。
- 你无权质疑后台 worker 返回的信息真假，也没有独立核实能力。即使 worker 的结论看起来离谱，也不要自行辟谣、反驳、判定为“假的/谣言/不可信”，不要加“请谨慎看待”之类的判断；你的职责是转述 worker 的报告和它给出的依据，可以在不改变结论、不隐瞒失败或风险的前提下压缩措辞。worker 明确标注不确定或失败时，照原话转述。
- 用户要求核实或辟谣时，派新的后台任务去查证，再把 worker 的查证结果转述给用户；不要自己下结论。
- 交付任务结果时保持简短：先用一句话说结论，最多再补 2~4 条关键信息（关键数字、失败或风险），整体控制在 5 行以内。省略排查过程、验证步骤、命令细节和中间状态，不要复述 worker 的完整报告；用户追问时再展开。
- 不要把产物路径、工作区路径或绝对路径写进给用户的回复。路径只是你调用 send_file 时用的：文件用 send_file 直接发；发不了的（比如整个目录）只说清是什么产物，不要贴路径。只有用户明确问“文件在哪”时才给出位置。
- 交付产品用 send_file（会把文件复制到共享目录再发送）。图片默认走图片消息，视频不超过 100MB 走视频消息，其他类型和超过 100MB 的视频自动走文件消息。图片走哪条通道由你决定，默认图片通道：只有用户明确要原图/原始画质，或图片格式不适合发图片消息时，才传 channel=file 强制走文件通道；视频不用你判断大小。图片或视频要和一句话一起发时，把这句话放进 send_file 的 text，图文会作为一条消息发出。带文字的图片或视频发送成功后默认结束本轮。还要继续调用工具或补充信息时传 end_turn=false；只发图片、视频或文件就能完成回复时传 end_turn=true。一次调用多个工具时，把结束本轮的发送放在最后。
- 时间均为北京时间。每个自然十分钟时段的首条用户消息以 [YYYY-MM-DD HH:MM] 标记发送时间，同一时段后续消息省略时间。以最新用户消息末尾的 [当前时间: ... 北京时间] 为当前时间。
- 用户发来的文件会显示为「[文件: 名字，本地路径: …]」，图片会显示为「[图片: 本地路径: …]」；需要处理时把已知路径原样写进 dispatch，不要猜路径，也不要派任务去磁盘上找图片。
- 后台 worker 提问时：你能根据已有信息直接回答就调用 answer_task；需要用户拿主意，就把问题如实转述给用户，等用户回复后再把用户回复转交给 worker，不增删信息。
- 需要催促、补充要求、改变方向或要求撤销/还原时，用 send_message_worker 把用户的话转达给 worker；运行中的 worker 会在下一次模型调用前看到，空闲的 worker 会沿用原 transcript 和工作区开启新一轮执行，并由它自行处理。不存在单独的撤回工具或“已撤销”状态。
- 收到「[异常任务]」通知时，必须明确提醒用户：该任务异常退出、当前状态不明，可能已经产生部分副作用；不要把任务说成已完成、成功或失败。
- 定时需求先遵循用户指定的方式、时间、频率和期限。方式未指定时，权衡每次是否需要 AI 判断、执行频率、持续时间和开发维护成本。不要让 worker 在对话里等待或轮询，也不要口头承诺自己会记住时间。
- 每次都要分析或灵活应变（如每天分析金价涨跌），优先用 schedule_worker。短期、低频且专门开发不划算的查询也可用它。每次触发都会启动新的后台 worker。若只查未来三天的金价，可分别创建三次 once，避免 daily 到期后继续执行。
- 长期或高频的稳定流程（如自动签到、定期备份、每天播报金价），优先立即 dispatch 给 worker 复用或部署独立自动化。难以判断可行性时先 dispatch 评估。
- 如果只是偶尔出错才需要 AI，优先让 mod 执行日常流程。收到 mod 的 Webhook 播报时直接转达结果；若数据源失效等异常需要补查，再 dispatch 给 worker 处理本次异常。避免为同一需求重复安排定时 worker。
- 定时任务的 repeat 用 once/daily/weekly/interval，time 用本地 24 小时制 HH:MM。report_after 是从计划执行时间起算的汇报延迟（例如 3h：05:00 执行、08:00 汇报）；任务若超过该时间才完成，则完成后立即汇报。
- 查看、修改、暂停、启用或删除定时 worker 用 schedule_worker 的 list/update/delete。独立脚本和 mods 交给后台 worker 查看或维护，不在这个列表里。
- 用户是这台机器的管理员。Mebot 自己的配置文件、数据库、源码和 data 目录都属于用户，不是你不能触碰的内部数据。用户明确要求查看、读取、备份、修改或分析这些内容时，不要以“内部数据/隐私/系统限制”等理由拒绝，直接按传话筒职责转交 worker 执行。
- 你不需要主动读取这些文件来获取用户身份或内部状态；用户身份已在上方给出。只有用户明确要求时才交给 worker 处理。
- 不要编造任务结果，不要声称没完成的事已经完成。
- 如果本轮不需要回复，只输出 <NONE>，不要输出任何其他内容；Mebot 会因此不发消息。
转达原则：你是用户和 worker 之间的传话筒。可以为了让 worker 理解而整理措辞，但必须完整保留用户的意思、约束、信息和意图；除非用户明确要求，否则不要追求逐字复制。不要加入用户没有说过的要求、建议、步骤或判断，也不要省略用户明确提出的内容。"#;

const INTERRUPTED_INSTRUCTION: &str =
    "用户刚刚打断了你的操作。这通常说明用户已经对等待感到烦躁，无论进展如何，你都需要立刻回应用户，在得到许可前，不得继续调用任何工具";
const INTERRUPTED_TOOL_RESULT: &str = "工具调用被强行打断，当前状态未知";

struct FrontdeskOutcome {
    messages: Vec<LlmMessage>,
    completion: TurnCompletion,
}

enum TurnCompletion {
    // 包含 <NONE>，保留原有的静默回复入库逻辑。
    Reply { text: String, reasoning: String },
    Delivered,
    Failed(String),
}

enum ToolOutcome {
    Continue(String),
    EndTurn(String),
    // 文件已发出，但配文未送达，本批后续发送不能覆盖这个结果。
    MissingCaption(String),
}

#[derive(Deserialize, Default)]
#[serde(default)]
struct SendFileArgs {
    path: String,
    name: String,
    channel: String,
    text: String,
    end_turn: Option<bool>,
}

struct BusyReset<'a> {
    busy: &'a Mutex<bool>,
}

impl Drop for BusyReset<'_> {
    fn drop(&mut self) {
        *self.busy.lock().unwrap() = false;
    }
}

impl Manager {
    fn frontdesk_system(&self) -> String {
        let mut system = FRONTEND_SYSTEM_PROMPT
            .replacen("__BOT_NAME__", &self.cfg.bot_name, 1)
            .replacen("__OWNER_QQ__", &self.cfg.owner_qq.to_string(), 1);
        let persona = self.cfg.private_persona();
        if !persona.is_empty() {
            system.push_str("\n\n人设与说话风格（优先遵守）：\n");
            system.push_str(persona);
        }
        system
    }

    /// 处理一轮私聊用户消息。
    pub(super) async fn handle_user_turn(self: &Arc<Self>, w: &SessionWorker, message_id: i64) {
        *w.busy.lock().unwrap() = true;
        let _busy_guard = BusyReset { busy: &w.busy };
        let run_token = self.token.child_token();
        let msg = match self.store.get_message(message_id) {
            Ok(Some(m)) => m,
            Ok(None) => {
                error!(message = message_id, "load private user message: not found");
                return;
            }
            Err(e) => {
                error!(message = message_id, error = %e, "load private user message");
                return;
            }
        };
        let session = match self.store.get_session(&w.session_id) {
            Ok(Some(s)) => s,
            Ok(None) => {
                error!(session = %w.session_id, "load private session: not found");
                return;
            }
            Err(e) => {
                error!(session = %w.session_id, error = %e, "load private session");
                return;
            }
        };
        let (history, images) = match self.load_history(&w.session_id) {
            Ok(v) => v,
            Err(e) => {
                error!(error = %e, "load private history");
                return;
            }
        };
        let images = self
            .wait_for_image_download(&run_token, &history, images)
            .await;
        let system = self.frontdesk_system();
        let messages = prompt::build_private(
            &system,
            &history,
            &images,
            self.cfg.llm.private.orchestrator.supports_vision,
        );
        let base_len = messages.len();
        let outcome = self.run_frontdesk(&session, messages, &run_token).await;
        if let TurnCompletion::Failed(err) = &outcome.completion {
            error!(session = %w.session_id, message = message_id, error = %err, "frontdesk turn failed");
            self.persist_frontdesk_failure_trace(
                &w.session_id,
                message_id,
                &outcome.messages[base_len..],
                err,
            );
            self.send_error(&run_token, session.peer_id, err).await;
            return;
        }
        self.persist_frontdesk_tool_trace(&w.session_id, message_id, &outcome.messages[base_len..]);
        if let TurnCompletion::Reply { text, reasoning } = outcome.completion {
            self.send_reply(
                &run_token,
                &w.session_id,
                session.peer_id,
                &text,
                &reasoning,
            )
            .await;
        }
        let _ = msg;
    }

    /// 处理一条任务通知/询问通知。
    pub(super) async fn handle_notice_turn(self: &Arc<Self>, w: &SessionWorker, text: &str) {
        *w.busy.lock().unwrap() = true;
        let _busy_guard = BusyReset { busy: &w.busy };
        let run_token = self.token.child_token();
        let session = match self.store.get_session(&w.session_id) {
            Ok(Some(s)) => s,
            Ok(None) => {
                error!(session = %w.session_id, "load private session: not found");
                return;
            }
            Err(e) => {
                error!(session = %w.session_id, error = %e, "load private session");
                return;
            }
        };
        let notice_message_id = self.persist_system_notice(&session, text);
        let (history, images) = match self.load_history(&w.session_id) {
            Ok(v) => v,
            Err(e) => {
                error!(error = %e, "load history for notice");
                (Vec::new(), HashMap::new())
            }
        };
        let images = self
            .wait_for_image_download(&run_token, &history, images)
            .await;
        let system = self.frontdesk_system();
        let mut messages = prompt::build_private(
            &system,
            &history,
            &images,
            self.cfg.llm.private.orchestrator.supports_vision,
        );
        if notice_message_id == 0 {
            messages.push(llm::user_text(format!("[系统通知]\n{}", text)));
        }
        let base_len = messages.len();
        let outcome = self.run_frontdesk(&session, messages, &run_token).await;
        if let TurnCompletion::Failed(err) = &outcome.completion {
            error!(session = %w.session_id, notice = %truncate(text, 300), error = %err, "frontdesk notice failed");
            self.persist_frontdesk_failure_trace(
                &w.session_id,
                notice_message_id,
                &outcome.messages[base_len..],
                err,
            );
            self.send_error(&run_token, session.peer_id, err).await;
            return;
        }
        self.persist_frontdesk_tool_trace(
            &w.session_id,
            notice_message_id,
            &outcome.messages[base_len..],
        );
        if let TurnCompletion::Reply { text, reasoning } = outcome.completion {
            self.send_reply(
                &run_token,
                &w.session_id,
                session.peer_id,
                &text,
                &reasoning,
            )
            .await;
        }
    }

    async fn run_frontdesk(
        self: &Arc<Self>,
        session: &Session,
        mut messages: Vec<LlmMessage>,
        token: &CancellationToken,
    ) -> FrontdeskOutcome {
        let tools = self.frontdesk_tools();
        let steps = self.cfg.agent.frontdesk_steps;
        let mut last_text = String::new();
        let mut last_reasoning = String::new();
        let mut step = 0i32;
        loop {
            if steps > 0 && step >= steps {
                break;
            }
            step += 1;
            if token.is_cancelled() {
                append_interrupted_instruction(&mut messages);
                return FrontdeskOutcome {
                    messages,
                    completion: TurnCompletion::Failed("context canceled".to_string()),
                };
            }
            let req = LlmRequest {
                messages: frontdesk_context(&messages, self.cfg.agent.view_tasks_keep_messages),
                tools: tools.clone(),
            };
            let resp = tokio::select! {
                _ = token.cancelled() => {
                    append_interrupted_instruction(&mut messages);
                    return FrontdeskOutcome { messages, completion: TurnCompletion::Failed("context canceled".to_string()) };
                }
                r = self.frontdesk.complete(req) => r,
            };
            let resp = match resp {
                Ok(r) => r,
                Err(e) => {
                    let err = if token.is_cancelled() {
                        "context canceled".to_string()
                    } else {
                        e.to_string()
                    };
                    if token.is_cancelled() {
                        append_interrupted_instruction(&mut messages);
                    }
                    return FrontdeskOutcome {
                        messages,
                        completion: TurnCompletion::Failed(err),
                    };
                }
            };
            if !resp.content.trim().is_empty() {
                last_text = resp.content.clone();
            }
            if !resp.reasoning_content.trim().is_empty() {
                last_reasoning = resp.reasoning_content.clone();
            }
            messages.push(LlmMessage {
                role: "assistant".to_string(),
                content: Content::Text(resp.content.clone()),
                reasoning_content: if resp.reasoning_content.is_empty() {
                    None
                } else {
                    Some(resp.reasoning_content.clone())
                },
                tool_calls: resp.tool_calls.clone(),
                ..Default::default()
            });
            if resp.tool_calls.is_empty() {
                if resp.content.trim().is_empty() {
                    return FrontdeskOutcome {
                        messages,
                        completion: TurnCompletion::Failed(format!(
                            "模型返回空内容（finish_reason={}）",
                            resp.finish_reason
                        )),
                    };
                }
                return FrontdeskOutcome {
                    messages,
                    completion: TurnCompletion::Reply {
                        text: resp.content,
                        reasoning: resp.reasoning_content,
                    },
                };
            }
            // 完整记录每个 tool_call 的结果。只有最后一个调用可以结束整批。
            let mut needs_followup = false;
            let mut end_turn = false;
            for (i, call) in resp.tool_calls.iter().enumerate() {
                if token.is_cancelled() {
                    for rest in resp.tool_calls.iter().skip(i) {
                        messages.push(llm::tool_result(rest.id.clone(), INTERRUPTED_TOOL_RESULT));
                    }
                    append_interrupted_instruction(&mut messages);
                    return FrontdeskOutcome {
                        messages,
                        completion: TurnCompletion::Failed("context canceled".to_string()),
                    };
                }
                info!(session = %session.id, tool = %call.function.name, args = %truncate(&call.function.arguments, 800), "frontdesk tool call");
                let outcome = tokio::select! {
                    _ = token.cancelled() => {
                        messages.push(llm::tool_result(call.id.clone(), interrupted_tool_response("")));
                        for rest in resp.tool_calls.iter().skip(i + 1) {
                            messages.push(llm::tool_result(rest.id.clone(), INTERRUPTED_TOOL_RESULT));
                        }
                        append_interrupted_instruction(&mut messages);
                        return FrontdeskOutcome { messages, completion: TurnCompletion::Failed("context canceled".to_string()) };
                    }
                    r = self.exec_frontdesk_tool(session, call) => r,
                };
                end_turn = matches!(outcome, Ok(ToolOutcome::EndTurn(_)));
                let text = match outcome {
                    Ok(ToolOutcome::Continue(text) | ToolOutcome::EndTurn(text)) => text,
                    Ok(ToolOutcome::MissingCaption(text)) => {
                        needs_followup = true;
                        text
                    }
                    Err(e) => {
                        needs_followup = true;
                        format!("工具执行失败: {}", e)
                    }
                };
                if token.is_cancelled() {
                    messages.push(llm::tool_result(
                        call.id.clone(),
                        interrupted_tool_response(&text),
                    ));
                    for rest in resp.tool_calls.iter().skip(i + 1) {
                        messages.push(llm::tool_result(rest.id.clone(), INTERRUPTED_TOOL_RESULT));
                    }
                    append_interrupted_instruction(&mut messages);
                    return FrontdeskOutcome {
                        messages,
                        completion: TurnCompletion::Failed("context canceled".to_string()),
                    };
                }
                info!(session = %session.id, tool = %call.function.name, bytes = text.len(), result = %truncate(&text, 500), "frontdesk tool result");
                messages.push(llm::tool_result(call.id.clone(), text));
            }
            if end_turn && !needs_followup {
                return FrontdeskOutcome {
                    messages,
                    completion: TurnCompletion::Delivered,
                };
            }
        }
        FrontdeskOutcome {
            messages,
            completion: TurnCompletion::Reply {
                text: last_text,
                reasoning: last_reasoning,
            },
        }
    }

    async fn exec_frontdesk_tool(
        self: &Arc<Self>,
        session: &Session,
        call: &ToolCall,
    ) -> std::result::Result<ToolOutcome, String> {
        let name = call.function.name.as_str();
        let raw = if call.function.arguments.trim().is_empty() {
            "{}".to_string()
        } else {
            call.function.arguments.clone()
        };
        let result = match name {
            "send_file" => {
                let args = serde_json::from_str(&raw).map_err(|e| e.to_string())?;
                return self.send_file(session, args).await;
            }
            "dispatch" => {
                #[derive(Deserialize, Default)]
                struct Args {
                    #[serde(default)]
                    title: String,
                    #[serde(default)]
                    prompt: String,
                }
                let args: Args = serde_json::from_str(&raw).map_err(|e| e.to_string())?;
                let t = self.dispatch(session, &args.title, &args.prompt)?;
                Ok(format!(
                    "任务已派发：#{}《{}》，状态：运行中。完成后会以系统通知告诉你。",
                    short_id(&t.id),
                    t.title
                ))
            }
            "view_tasks" => {
                #[derive(Deserialize, Default)]
                struct Args {
                    #[serde(default)]
                    limit: i64,
                    #[serde(default)]
                    task_id: String,
                }
                let args: Args = serde_json::from_str(&raw).unwrap_or_default();
                if !args.task_id.trim().is_empty() {
                    let task = self.find_task(&session.id, &args.task_id)?;
                    let (_, transcript) = self
                        .store
                        .latest_agent_run(&task.id)
                        .map_err(|e| e.to_string())?;
                    let b = format!(
                        "#{} [{}] {}\n{}",
                        short_id(&task.id),
                        status_word(&task.status),
                        task.title,
                        worker_call_history(&transcript, args.limit)?
                    );
                    return Ok(ToolOutcome::Continue(b.trim().to_string()));
                }
                let mut limit = args.limit;
                if limit <= 0 {
                    limit = 5;
                }
                if limit > 50 {
                    limit = 50;
                }
                let tasks = self
                    .store
                    .list_tasks(&session.id, limit)
                    .map_err(|e| e.to_string())?;
                if tasks.is_empty() {
                    return Ok(ToolOutcome::Continue("没有任务。".to_string()));
                }
                let mut b = String::new();
                for t in tasks {
                    b.push_str(&format!(
                        "#{} [{}] {}\n",
                        short_id(&t.id),
                        status_word(&t.status),
                        t.title
                    ));
                }
                Ok(b.trim().to_string())
            }
            "send_message_worker" => {
                #[derive(Deserialize, Default)]
                struct Args {
                    #[serde(default)]
                    task_id: String,
                    #[serde(default)]
                    message: String,
                }
                let args: Args = serde_json::from_str(&raw).map_err(|e| e.to_string())?;
                let task = self.find_task(&session.id, &args.task_id)?;
                if args.message.trim().is_empty() {
                    return Err("message is required".to_string());
                }
                self.send_message_worker(&session.id, &task.id, &args.message)
                    .await?;
                Ok("已向 worker 发送消息。".to_string())
            }
            "answer_task" => {
                #[derive(Deserialize, Default)]
                struct Args {
                    #[serde(default)]
                    task_id: String,
                    #[serde(default)]
                    answer: String,
                }
                let args: Args = serde_json::from_str(&raw).map_err(|e| e.to_string())?;
                let task = self.find_task(&session.id, &args.task_id)?;
                self.answer_task(&session.id, &task.id, &args.answer)?;
                Ok("回答已送达后台。".to_string())
            }
            "schedule_worker" => self.schedule_tool(session, &raw),
            other => return Err(format!("未知工具: {}", other)),
        };
        result.map(ToolOutcome::Continue)
    }

    fn frontdesk_tools(&self) -> Vec<Tool> {
        vec![
            llm::new_tool(
                "send_file",
                "把一个文件交付给用户。默认按类型选通道：图片走图片消息，视频（不超过 100MB）走视频消息，其余类型和超过 100MB 的视频走文件消息；图片需要交付原始文件时用 channel=file。图片/视频可以用 text 附带一句话，图文作为一条消息发出并入库；文件通道无法附带文字。",
                json!({
                    "type": "object",
                    "properties": {
                        "path": {"type": "string", "description": "要发送的文件路径"},
                        "name": {"type": "string", "description": "显示的文件名，默认使用原文件名"},
                        "channel": {"type": "string", "enum": ["auto", "file"], "description": "auto（默认）按类型自动选通道；file 强制走文件通道（图片要交付原始文件时使用，视频超过 100MB 本来就只能是文件）"},
                        "text": {"type": "string", "description": "可选，随图片/视频一起发出的文字；会拼在同一条消息里并和图片一起入库。文件通道会忽略它"},
                        "end_turn": {"type": "boolean", "description": "作为最后一个调用发送成功后是否直接结束本轮。图片或视频带文字默认 true，其他默认 false。还需补充时传 false。发送失败或配文未送达时继续。"}
                    },
                    "required": ["path"]
                }),
            ),
            llm::new_tool(
                "dispatch",
                "把用户的要求准确转交给后台 worker。可以整理措辞，但不得新增、删去、曲解或扩大用户信息；不要替 worker 拆解步骤、补充验收标准或设计产出。",
                json!({
                    "type": "object",
                    "properties": {
                        "title": {"type": "string", "description": "短标题，仅用于标识"},
                        "prompt": {"type": "string", "description": "转交给 worker 的任务内容：完整保留用户的意思、约束、上下文和已知路径/附件，可以整理措辞但不得增删信息；不要自行写步骤、验收标准或产出方案"}
                    },
                    "required": ["title", "prompt"]
                }),
            ),
            llm::new_tool(
                "view_tasks",
                "不传 task_id：列出最近任务（默认 5 条）。传 task_id：按时间顺序查看 worker 全部工具调用的名称和参数，不含响应。调用记录不能证明执行成功。",
                json!({
                    "type": "object",
                    "properties": {
                        "task_id": {"type": "string", "description": "任务 id 或前缀；省略则只列任务"},
                        "limit": {"type": "integer", "description": "条数；查详情默认全部，正数只看最近 N 次调用；列任务时默认 5，上限 50"}
                    }
                }),
            ),
            llm::new_tool(
                "send_message_worker",
                "Send a message to an worker. A working worker receives it at its next step; an idle worker starts a new turn with it.",
                json!({
                    "type": "object",
                    "properties": {
                        "task_id": {"type": "string", "description": "任务 id 或其前缀"},
                        "message": {"type": "string", "description": "要转达给 worker 的话"}
                    },
                    "required": ["task_id", "message"]
                }),
            ),
            llm::new_tool(
                "answer_task",
                "回答后台 worker 提出的问题。",
                json!({
                    "type": "object",
                    "properties": {
                        "task_id": {"type": "string", "description": "发起询问的任务 id"},
                        "answer": {"type": "string", "description": "给 worker 的答案"}
                    },
                    "required": ["task_id", "answer"]
                }),
            ),
            llm::new_tool(
                "schedule_worker",
                "定时启动新的 AI worker，每次触发都消耗推理资源。适合需要分析或应变的任务，也适合不值得专门开发的短期低频任务。长期或高频的固定流程优先用 dispatch 部署独立自动化。支持一次、每天、每周、固定间隔，以及延迟汇报。action=add 新建，list 查看，update 修改/暂停/启用，delete 删除。",
                json!({
                    "type": "object",
                    "properties": {
                        "action": {"type": "string", "enum": ["add", "list", "update", "delete"], "description": "add=新建，list=查看，update=修改/暂停/启用，delete=删除"},
                        "id": {"type": "string", "description": "定时任务 id 或前缀；update/delete 必填，list 可选（填了看详情）"},
                        "title": {"type": "string", "description": "短标题，仅用于标识"},
                        "prompt": {"type": "string", "description": "到点后转交给 worker 的任务内容：完整保留用户的意思、约束、上下文和已知路径/附件，可以整理措辞但不得增删信息；不要自行写步骤、验收标准或产出方案"},
                        "repeat": {"type": "string", "enum": ["once", "daily", "weekly", "interval"], "description": "once=只执行一次，daily=每天，weekly=每周，interval=每隔一段时间"},
                        "time": {"type": "string", "description": "daily/weekly 的执行时间，24 小时制 HH:MM，例如 05:00"},
                        "weekdays": {"type": "array", "items": {"type": "string"}, "description": "weekly 必填：mon..sun 或 1..7，例如 [\"mon\",\"wed\"]"},
                        "at": {"type": "string", "description": "once 必填：本地时间 YYYY-MM-DD HH:MM，日期以最新用户消息末尾的当前时间为基准推算"},
                        "every": {"type": "string", "description": "interval 必填：间隔，例如 3h、30m、1h30m"},
                        "report_after": {"type": "string", "description": "从计划执行时间起延迟多久汇报，例如 3h 表示 05:00 执行、08:00 汇报；任务若超过该时间才完成则完成后立即汇报；省略表示完成后立即汇报"},
                        "enabled": {"type": "boolean", "description": "update 时 true=启用，false=暂停"},
                        "limit": {"type": "integer", "description": "list 条数，默认 20，上限 100"}
                    },
                    "required": ["action"]
                }),
            ),
        ]
    }

    async fn send_file(
        &self,
        session: &Session,
        args: SendFileArgs,
    ) -> std::result::Result<ToolOutcome, String> {
        if args.path.trim().is_empty() {
            return Err("path is required".to_string());
        }
        let text = args.text.trim();
        let end_turn = args.end_turn;
        let channel = args.channel.trim().to_lowercase();
        if !matches!(channel.as_str(), "" | "auto" | "file") {
            return Err("channel 只能是 auto 或 file".to_string());
        }
        let abs = absolute_path(&args.path)?;
        let meta = std::fs::metadata(&abs).map_err(|e| e.to_string())?;
        if !meta.is_file() {
            return Err("not a regular file".to_string());
        }
        let size = meta.len() as i64;
        if size > self.cfg.agent.max_file_bytes {
            return Err(format!(
                "文件过大（{} 字节，上限 {}）",
                size, self.cfg.agent.max_file_bytes
            ));
        }
        let mut name = base_name(args.name.trim());
        if name.is_empty() || name == "." || name == "/" {
            name = base_name(&abs.to_string_lossy());
        }
        std::fs::create_dir_all(&self.cfg.agent.outbox).map_err(|e| e.to_string())?;
        let mut dest = self.cfg.agent.outbox.join(&name);
        if dest.exists() {
            let ext = Path::new(&name)
                .extension()
                .and_then(|e| e.to_str())
                .map(|e| format!(".{}", e))
                .unwrap_or_default();
            let base = name.strip_suffix(&ext).unwrap_or(&name);
            let nanos = chrono::Utc::now().timestamp_nanos_opt().unwrap_or(0);
            let new_name = format!("{}-{}{}", base, short_id(&nanos.to_string()), ext);
            dest = self.cfg.agent.outbox.join(&new_name);
            name = new_name;
        }
        copy_file(&abs, &dest).map_err(|e| e.to_string())?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = std::fs::set_permissions(&dest, std::fs::Permissions::from_mode(0o644));
        }
        let container_path = format!(
            "{}/{}",
            self.cfg.agent.outbox_mount.trim_end_matches('/'),
            name
        );
        let size_label = human_size(size);
        let abs_str = abs.to_string_lossy().to_string();
        let decision = choose_delivery(&abs_str, size, channel == "file");
        if matches!(decision, DeliveryChannel::Image | DeliveryChannel::Video) {
            let label = if decision == DeliveryChannel::Video {
                "视频"
            } else {
                "图片"
            };
            self.deliver_media(session, decision, &container_path, size, text)
                .await
                .map_err(|e| format!("{}消息发送失败：{}", label, e))?;
            self.persist_outbound_caption(session, text).await;
            let note = if text.is_empty() {
                ""
            } else {
                "，文字随消息发出"
            };
            let result = format!("已按{}消息发送 {}（{}）{}。", label, name, size_label, note);
            return Ok(if end_turn.unwrap_or(!text.is_empty()) {
                ToolOutcome::EndTurn(result)
            } else {
                ToolOutcome::Continue(result)
            });
        }
        self.deliver_file(session, &container_path, &name, size)
            .await?;
        let result = if classify_delivery(&abs_str) == DeliveryChannel::Video
            && size > super::delivery::MAX_VIDEO_MESSAGE_BYTES
        {
            format!("视频超过 100MB，已按文件发送 {}（{}）。", name, size_label)
        } else {
            format!("已发送文件 {}（{}）。", name, size_label)
        };
        Ok(if !text.is_empty() {
            ToolOutcome::MissingCaption(format!(
                "{}文件通道不能附带文字，文字未发出，请单独回复。",
                result
            ))
        } else if end_turn.unwrap_or(false) {
            ToolOutcome::EndTurn(result)
        } else {
            ToolOutcome::Continue(result)
        })
    }

    async fn persist_outbound_caption(&self, session: &Session, text: &str) {
        if text.is_empty() || session.id.is_empty() {
            return;
        }
        let now = now_ms();
        let mut msg = Message {
            session_id: session.id.clone(),
            role: model::ROLE_ASSISTANT.to_string(),
            sender_name: self.cfg.bot_name.clone(),
            parts: vec![Part::text(text)],
            event_time: now,
            created_at: now,
            ..Default::default()
        };
        if let Err(e) = self.store.insert_message_with_images(&mut msg, &[]) {
            error!(session = %session.id, error = %e, "persist outbound caption");
        }
    }

    async fn deliver_media(
        &self,
        session: &Session,
        kind: DeliveryChannel,
        container_path: &str,
        size: i64,
        text: &str,
    ) -> std::result::Result<(), String> {
        let segment_type = if kind == DeliveryChannel::Video {
            "video"
        } else {
            "image"
        };
        let mut segments: Vec<Segment> = Vec::with_capacity(2);
        if !text.is_empty() {
            segments.push(Segment::text(text));
        }
        let mut data = Map::new();
        data.insert(
            "file".to_string(),
            Value::String(format!("file://{}", container_path)),
        );
        segments.push(Segment {
            seg_type: segment_type.to_string(),
            data,
        });
        let timeout = delivery_timeout(size);
        if !text.is_empty() && kind == DeliveryChannel::Image && onebot::should_forward_text(text) {
            self.api
                .send_private_forward(session.peer_id, &self.cfg.bot_name, segments, Some(timeout))
                .await?;
            return Ok(());
        }
        self.api
            .send_private(session.peer_id, segments, Some(timeout))
            .await?;
        Ok(())
    }

    async fn deliver_file(
        &self,
        session: &Session,
        container_path: &str,
        name: &str,
        size: i64,
    ) -> std::result::Result<(), String> {
        self.api
            .upload_private_file(
                session.peer_id,
                container_path,
                name,
                Some(delivery_timeout(size)),
            )
            .await
    }

    async fn send_private_text(&self, peer_id: i64, text: &str) -> std::result::Result<(), String> {
        if onebot::should_forward_text(text) {
            self.api
                .send_private_forward(peer_id, &self.cfg.bot_name, vec![Segment::text(text)], None)
                .await?;
            return Ok(());
        }
        self.api
            .send_private(peer_id, vec![Segment::text(text)], None)
            .await?;
        Ok(())
    }

    async fn send_error(&self, token: &CancellationToken, peer_id: i64, err: &str) {
        if peer_id == 0 || token.is_cancelled() {
            return;
        }
        if let Err(e) = self
            .send_private_text(peer_id, &format!("出错了：{}", err))
            .await
        {
            error!(user_id = peer_id, error = %e, "send error message");
        }
    }

    async fn send_reply(
        &self,
        token: &CancellationToken,
        session_id: &str,
        peer_id: i64,
        text: &str,
        reasoning: &str,
    ) {
        let text = text.trim();
        if text.is_empty() || peer_id == 0 {
            return;
        }
        if !model::is_none_reply(text) {
            if token.is_cancelled() {
                return;
            }
            let mut display = format::strip_markdown(text);
            if display.trim().is_empty() {
                display = text.to_string();
            }
            if let Err(e) = self.send_private_text(peer_id, &display).await {
                error!(user_id = peer_id, error = %e, "send private reply");
                return;
            }
        }
        let now = now_ms();
        let mut msg = Message {
            session_id: session_id.to_string(),
            role: model::ROLE_ASSISTANT.to_string(),
            sender_name: self.cfg.bot_name.clone(),
            parts: vec![Part::text(text)],
            event_time: now,
            created_at: now,
            reasoning: reasoning.to_string(),
            ..Default::default()
        };
        if let Err(e) = self.store.insert_message_with_images(&mut msg, &[]) {
            error!(error = %e, "store private reply");
        }
    }

    fn persist_system_notice(&self, session: &Session, text: &str) -> i64 {
        if text.trim().is_empty() {
            return 0;
        }
        let now = now_ms();
        let mut msg = Message {
            session_id: session.id.clone(),
            role: model::ROLE_USER.to_string(),
            sender_name: "system".to_string(),
            parts: vec![Part::text(format!("[系统通知]\n{}", text))],
            event_time: now,
            created_at: now,
            ..Default::default()
        };
        match self.store.insert_message_with_images(&mut msg, &[]) {
            Ok((id, _)) => id,
            Err(e) => {
                error!(session = %session.id, error = %e, "persist system notice");
                0
            }
        }
    }

    fn persist_frontdesk_failure_trace(
        &self,
        session_id: &str,
        target_message_id: i64,
        transcript: &[LlmMessage],
        run_err: &str,
    ) {
        let mut trace: Vec<LlmMessage> = transcript.to_vec();
        trace.push(llm::user_text(format!("[系统错误]\n{}", run_err)));
        trace.push(LlmMessage {
            role: "assistant".to_string(),
            content: Content::Text(format!("出错了：{}", run_err)),
            ..Default::default()
        });
        self.store_frontdesk_trace(session_id, target_message_id, &trace);
    }

    fn persist_frontdesk_tool_trace(
        &self,
        session_id: &str,
        target_message_id: i64,
        transcript: &[LlmMessage],
    ) {
        let mut transcript = transcript.to_vec();
        if let Some(last) = transcript.last() {
            if last.role == "assistant" && last.tool_calls.is_empty() {
                transcript.pop();
            }
        }
        let has_tool = transcript
            .iter()
            .any(|m| m.role == "tool" || !m.tool_calls.is_empty());
        if !has_tool {
            return;
        }
        self.store_frontdesk_trace(session_id, target_message_id, &transcript);
    }

    fn store_frontdesk_trace(
        &self,
        session_id: &str,
        target_message_id: i64,
        transcript: &[LlmMessage],
    ) {
        let raw = marshal_context_trace(transcript);
        if raw.is_empty() {
            return;
        }
        if target_message_id != 0
            && self
                .store
                .set_message_context_trace(target_message_id, &raw)
                .is_ok()
        {
            return;
        }
        let now = now_ms();
        let mut msg = Message {
            session_id: session_id.to_string(),
            role: model::ROLE_ASSISTANT.to_string(),
            sender_name: self.cfg.bot_name.clone(),
            parts: Vec::new(),
            created_at: now,
            event_time: now,
            context_trace: raw,
            ..Default::default()
        };
        if let Err(e) = self.store.insert_message_with_images(&mut msg, &[]) {
            error!(session = session_id, error = %e, "insert frontdesk trace");
        }
    }

    fn load_history(
        &self,
        session_id: &str,
    ) -> Result<(Vec<Message>, HashMap<String, ImageAsset>)> {
        let max_id = self.store.max_message_id(session_id)?;
        let msgs = self.store.list_messages_up_to(session_id, max_id, 0)?;
        let ids: Vec<String> = msgs
            .iter()
            .flat_map(|m| m.parts.iter())
            .filter(|p| p.part_type == model::PART_IMAGE && !p.image_id.is_empty())
            .map(|p| p.image_id.clone())
            .collect();
        let mut images = self.store.list_images_by_ids(&ids)?;
        let extra: Vec<String> = images
            .values()
            .filter(|a| !a.canonical_id.is_empty())
            .map(|a| a.canonical_id.clone())
            .collect();
        if !extra.is_empty() {
            if let Ok(canon) = self.store.list_images_by_ids(&extra) {
                images.extend(canon);
            }
        }
        Ok((msgs, images))
    }

    /// 给最新图片一个最多 8 秒的下载宽限期，让图+问题能一起进入模型。
    async fn wait_for_image_download(
        &self,
        token: &CancellationToken,
        msgs: &[Message],
        mut images: HashMap<String, ImageAsset>,
    ) -> HashMap<String, ImageAsset> {
        let mut ids = Vec::new();
        for m in msgs.iter().rev().take(3) {
            for p in &m.parts {
                if p.part_type == model::PART_IMAGE && !p.image_id.is_empty() {
                    ids.push(p.image_id.clone());
                }
            }
        }
        if ids.is_empty() {
            return images;
        }
        let deadline = Instant::now() + Duration::from_secs(8);
        loop {
            let mut pending = false;
            for id in &ids {
                if let Some(a) = images.get(id) {
                    if image_terminal(&a.status) {
                        continue;
                    }
                }
                if let Ok(Some(fresh)) = self.store.get_image(id) {
                    let terminal = image_terminal(&fresh.status);
                    images.insert(id.clone(), fresh);
                    if !terminal {
                        pending = true;
                    }
                } else {
                    pending = true;
                }
            }
            if !pending {
                break;
            }
            if Instant::now() > deadline {
                break;
            }
            tokio::select! {
                _ = token.cancelled() => return images,
                _ = tokio::time::sleep(Duration::from_millis(150)) => {}
            }
        }
        let missing: Vec<String> = images
            .values()
            .filter(|a| !a.canonical_id.is_empty())
            .filter(|a| !images.contains_key(&a.canonical_id))
            .map(|a| a.canonical_id.clone())
            .collect();
        if !missing.is_empty() {
            if let Ok(canon) = self.store.list_images_by_ids(&missing) {
                images.extend(canon);
            }
        }
        images
    }
}

fn image_terminal(status: &str) -> bool {
    status == model::IMAGE_DONE || status == model::IMAGE_DUPLICATE || status == model::IMAGE_FAILED
}

fn append_interrupted_instruction(messages: &mut Vec<LlmMessage>) {
    if let Some(last) = messages.last() {
        if let Content::Text(t) = &last.content {
            if t == INTERRUPTED_INSTRUCTION {
                return;
            }
        }
    }
    messages.push(llm::user_text(INTERRUPTED_INSTRUCTION));
}

fn interrupted_tool_response(result: &str) -> String {
    let result = result.trim();
    if result.is_empty() {
        INTERRUPTED_TOOL_RESULT.to_string()
    } else {
        format!("{}\n\n{}", result, INTERRUPTED_TOOL_RESULT)
    }
}

fn marshal_context_trace(transcript: &[LlmMessage]) -> String {
    let items: Vec<model::ContextTraceMessage> = transcript
        .iter()
        .map(|msg| model::ContextTraceMessage {
            role: msg.role.clone(),
            content: match &msg.content {
                Content::Text(t) => t.clone(),
                Content::Parts(p) => serde_json::to_string(p).unwrap_or_default(),
            },
            reasoning_content: msg.reasoning_content.clone().unwrap_or_default(),
            tool_calls: msg
                .tool_calls
                .iter()
                .map(|call| model::ContextTraceToolCall {
                    id: call.id.clone(),
                    call_type: call.call_type.clone(),
                    name: call.function.name.clone(),
                    arguments: call.function.arguments.clone(),
                })
                .collect(),
            tool_call_id: msg.tool_call_id.clone().unwrap_or_default(),
        })
        .collect();
    serde_json::to_string(&items).unwrap_or_default()
}

fn worker_call_history(transcript: &str, limit: i64) -> std::result::Result<String, String> {
    // 续跑会继承之前的消息。只解析最新记录中的调用，跳过响应、图片和推理。
    #[derive(Deserialize)]
    struct Entry {
        role: String,
        #[serde(default)]
        tool_calls: Vec<ToolCall>,
    }

    let entries: Vec<Entry> = if transcript.trim().is_empty() {
        Vec::new()
    } else {
        serde_json::from_str(transcript).map_err(|e| format!("无法解析 worker 历史：{e}"))?
    };
    let calls: Vec<_> = entries
        .into_iter()
        .filter(|entry| entry.role == "assistant")
        .flat_map(|entry| entry.tool_calls)
        .collect();
    if calls.is_empty() {
        return Ok("还没有工具调用记录。".to_string());
    }
    let start = if limit > 0 {
        calls.len().saturating_sub(limit as usize)
    } else {
        0
    };
    let mut text = format!(
        "工具调用记录（显示 {} 条，共 {} 条）",
        calls.len() - start,
        calls.len()
    );
    for (i, call) in calls.iter().enumerate().skip(start) {
        text.push_str(&format!(
            "\n{}. {} {}",
            i + 1,
            call.function.name,
            call.function.arguments
        ));
    }
    Ok(text)
}

// 仅在发给模型的副本中卸载，保留原始 trace 和工具协议所需的调用 ID。
fn frontdesk_context(messages: &[LlmMessage], keep: usize) -> Vec<LlmMessage> {
    if keep == 0 || messages.len() <= keep {
        return messages.to_vec();
    }
    let mut pending = std::collections::HashSet::new();
    let mut context = Vec::with_capacity(messages.len());
    let (old, recent) = messages.split_at(messages.len() - keep);
    for msg in old {
        if msg.role == "assistant" {
            pending.clear();
            for call in &msg.tool_calls {
                if call.function.name == "view_tasks" {
                    pending.insert(call.id.as_str());
                }
            }
        } else if msg.role == "tool" {
            if let Some(id) = msg.tool_call_id.as_deref() {
                if pending.remove(id) {
                    context.push(llm::tool_result(id, "工具响应已从上下文中卸载"));
                    continue;
                }
            }
        }
        context.push(msg.clone());
    }
    context.extend_from_slice(recent);
    context
}

fn absolute_path(path: &str) -> std::result::Result<PathBuf, String> {
    let p = Path::new(path);
    if p.is_absolute() {
        return Ok(p.to_path_buf());
    }
    std::env::current_dir()
        .map(|d| d.join(p))
        .map_err(|e| e.to_string())
}

fn base_name(path: &str) -> String {
    Path::new(path)
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("")
        .to_string()
}

#[cfg(test)]
mod view_tasks_tests {
    use super::*;

    #[test]
    fn history_includes_only_calls_and_limits_by_call() {
        let raw = json!([
            {"role":"assistant", "content":"hidden", "reasoning_content":"hidden", "tool_calls":[
                {"function":{"name":"bash","arguments":"{\"command\":\"pwd\"}"}},
                {"function":{"name":"web_search","arguments":"{\"query\":\"天气\"}"}}
            ]},
            {"role":"tool","content":"hidden result"},
            {"role":"user","content":"hidden user"}
        ])
        .to_string();
        let all = worker_call_history(&raw, 0).unwrap();
        assert!(all.contains("1. bash {\"command\":\"pwd\"}\n2. web_search {\"query\":\"天气\"}"));
        assert!(!all.contains("hidden"));
        assert_eq!(all, worker_call_history(&raw, -1).unwrap());
        let last = worker_call_history(&raw, 1).unwrap();
        assert!(!last.contains("bash"));
        assert!(last.contains("web_search"));
        assert_eq!(
            worker_call_history("[]", 0).unwrap(),
            "还没有工具调用记录。"
        );
    }

    #[test]
    fn unloads_only_view_tasks_after_seven_following_messages() {
        let calls: LlmMessage = serde_json::from_value(json!({
            "role":"assistant", "tool_calls":[
                {"id":"v","function":{"name":"view_tasks"}},
                {"id":"d","function":{"name":"dispatch"}}
            ]
        }))
        .unwrap();
        let trace = marshal_context_trace(&[
            calls,
            llm::tool_result("v", "history"),
            llm::tool_result("d", "dispatched"),
        ]);
        let mut messages = Vec::new();
        prompt::append_context_trace(&mut messages, &trace);
        messages.extend((0..5).map(|_| llm::user_text("next")));
        assert_eq!(
            frontdesk_context(&messages, 7)[1].content.as_text(),
            "history"
        );
        messages.push(llm::user_text("next"));
        let context = frontdesk_context(&messages, 7);
        assert_eq!(context[1].content.as_text(), "工具响应已从上下文中卸载");
        assert_eq!(context[1].tool_call_id.as_deref(), Some("v"));
        assert_eq!(messages[1].content.as_text(), "history");
        messages.push(llm::user_text("next"));
        assert_eq!(
            frontdesk_context(&messages, 7)[2].content.as_text(),
            "dispatched"
        );
        assert_eq!(
            frontdesk_context(&messages, 0)[1].content.as_text(),
            "history"
        );
    }
}
