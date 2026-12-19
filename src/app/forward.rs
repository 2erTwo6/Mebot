//! 合并转发消息展开：递归读取 get_forward_msg，把文本与图片写入上下文。

use super::*;
use crate::onebot::{data_string, ForwardMessage};
use futures_util::future::BoxFuture;
use std::collections::HashSet;
use uuid::Uuid;

struct ForwardBudget {
    seen: HashSet<String>,
}

impl App {
    /// 展开消息里所有合并转发占位段；递归展开内层转发，仅按 id 防环。
    pub(super) async fn expand_forwards(self: &Arc<Self>, p: &mut Parsed) {
        if p.forwards.is_empty() {
            return;
        }
        let refs = p.forwards.clone();
        for r in refs {
            if r.part_index >= p.parts.len()
                || p.parts[r.part_index].part_type != model::PART_FORWARD
            {
                continue;
            }
            let mut budget = ForwardBudget {
                seen: HashSet::new(),
            };
            match self.fetch_forward_text(p, &r.id, &mut budget).await {
                Ok(text) => {
                    if text.trim().is_empty() {
                        p.parts[r.part_index].text = model::UNAVAILABLE_PLACEHOLDER.to_string();
                    } else {
                        p.parts[r.part_index].text = format!("[合并转发]\n{}", text);
                        p.forward_expanded = true;
                    }
                }
                Err(e) => {
                    warn!(forward_id = %r.id, error = %e, "expand forward message");
                    p.parts[r.part_index].text = model::UNAVAILABLE_PLACEHOLDER.to_string();
                }
            }
        }
    }

    fn fetch_forward_text<'a>(
        &'a self,
        p: &'a mut Parsed,
        id: &'a str,
        budget: &'a mut ForwardBudget,
    ) -> BoxFuture<'a, std::result::Result<String, String>> {
        Box::pin(async move {
            if budget.seen.contains(id) {
                return Ok(model::UNAVAILABLE_PLACEHOLDER.to_string());
            }
            budget.seen.insert(id.to_string());
            let nodes = self.onebot.get_forward_messages(id).await?;
            Ok(self.render_forward_messages(p, nodes, budget).await)
        })
    }

    fn render_forward_messages<'a>(
        &'a self,
        p: &'a mut Parsed,
        nodes: Vec<ForwardMessage>,
        budget: &'a mut ForwardBudget,
    ) -> BoxFuture<'a, String> {
        Box::pin(async move {
            let mut lines = Vec::with_capacity(nodes.len());
            for node in &nodes {
                let mut sender = node.sender.card.trim().to_string();
                if sender.is_empty() {
                    sender = node.sender.nickname.trim().to_string();
                }
                if sender.is_empty() && node.user_id.0 != 0 {
                    sender = node.user_id.0.to_string();
                }
                if sender.is_empty() {
                    sender = "QQ用户".to_string();
                }
                let mut content = self.render_forward_segments(p, &node.message, budget).await;
                if content.is_empty() {
                    content = model::UNAVAILABLE_PLACEHOLDER.to_string();
                }
                lines.push(format!("{}: {}", sender, content));
            }
            lines.join("\n")
        })
    }

    fn render_forward_segments<'a>(
        &'a self,
        p: &'a mut Parsed,
        segments: &'a [Segment],
        budget: &'a mut ForwardBudget,
    ) -> BoxFuture<'a, String> {
        Box::pin(async move {
            let mut out = String::new();
            for seg in segments {
                match seg.seg_type.to_lowercase().as_str() {
                    "text" => out.push_str(&data_string(&seg.data, "text")),
                    "at" => {
                        let qq = data_string(&seg.data, "qq");
                        let name = data_string(&seg.data, "name");
                        if !name.is_empty() {
                            out.push('@');
                            out.push_str(&name);
                        } else if !qq.is_empty() {
                            out.push('@');
                            out.push_str(&qq);
                        } else {
                            out.push_str("@某人");
                        }
                    }
                    "reply" => out.push_str("[引用]"),
                    "image" => {
                        out.push_str("[图片]");
                        append_forward_image(p, &seg.data);
                    }
                    "face" | "mface" | "marketface" => out.push_str("[表情]"),
                    "record" => out.push_str("[语音]"),
                    "video" => out.push_str("[视频]"),
                    "file" => {
                        let mut name = data_string(&seg.data, "name");
                        if name.is_empty() {
                            name = data_string(&seg.data, "file");
                        }
                        if name.is_empty() {
                            name = "文件".to_string();
                        }
                        out.push_str(&format!("[文件: {}]", name));
                    }
                    "json" | "xml" | "markdown" => out.push_str("[卡片消息]"),
                    "forward" => {
                        let mut id = data_string(&seg.data, "id");
                        if id.is_empty() {
                            id = data_string(&seg.data, "res_id");
                        }
                        if id.is_empty() {
                            id = data_string(&seg.data, "forward_id");
                        }
                        if id.is_empty() {
                            out.push_str("[合并转发]");
                            continue;
                        }
                        match self.fetch_forward_text(p, &id, budget).await {
                            Ok(nested) => {
                                out.push_str("[合并转发]\n");
                                out.push_str(&nested);
                            }
                            Err(_) => out.push_str(model::UNAVAILABLE_PLACEHOLDER),
                        }
                    }
                    other => out.push_str(&format!("[消息类型: {}]", other)),
                }
            }
            out.trim().to_string()
        })
    }
}

fn append_forward_image(p: &mut Parsed, data: &serde_json::Map<String, Value>) {
    let mut url = data_string(data, "url").trim().to_string();
    let file = data_string(data, "file").trim().to_string();
    if url.is_empty() && (file.starts_with("http://") || file.starts_with("https://")) {
        url = file.clone();
    }
    let id = Uuid::new_v4().to_string();
    let idx = p.parts.len();
    p.parts.push(Part::image(id.clone()));
    p.images.push(model::ImageRef {
        part_index: idx,
        url,
        file,
        summary: data_string(data, "summary").trim().to_string(),
        is_sticker: false,
    });
}
