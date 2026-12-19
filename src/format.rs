//! 把模型输出的 Markdown 清理后用于 QQ 显示；存储给模型的原文保持不变。

use regex::Regex;
use std::sync::OnceLock;

struct Res {
    image: Regex,
    link: Regex,
    bold_star: Regex,
    bold_under: Regex,
    strike: Regex,
    code: Regex,
    italic: Regex,
    em_under: Regex,
    html: Regex,
    escape: Regex,
    heading: Regex,
    quote: Regex,
    list: Regex,
    rule: Regex,
    table_sep: Regex,
    spaces: Regex,
    blanks: Regex,
}

fn res() -> &'static Res {
    static RES: OnceLock<Res> = OnceLock::new();
    RES.get_or_init(|| Res {
        image: Regex::new(r"!\[([^\]]*)\]\(([^)\s]+)\)").unwrap(),
        link: Regex::new(r"\[([^\]]+)\]\(([^)\s]+)\)").unwrap(),
        bold_star: Regex::new(r"\*\*([^*\n]+)\*\*").unwrap(),
        bold_under: Regex::new(r"__([^_\n]+)__").unwrap(),
        strike: Regex::new(r"~~([^~\n]+)~~").unwrap(),
        code: Regex::new(r"`([^`\n]+)`").unwrap(),
        italic: Regex::new(r"\*([^*\n]+)\*").unwrap(),
        em_under: Regex::new(r"(^|[^0-9A-Za-z_])_([^_\n]+)_([^0-9A-Za-z_]|$)").unwrap(),
        html: Regex::new(r"<[^>\n]+>").unwrap(),
        escape: Regex::new(r#"\\([\\`*_{}\[\]()#+\-.!>~|])"#).unwrap(),
        heading: Regex::new(r"^\s*#{1,6}\s+").unwrap(),
        quote: Regex::new(r"^\s*(>\s?)+").unwrap(),
        list: Regex::new(r"^(\s*)([-*+]|\d+[.)])\s+").unwrap(),
        rule: Regex::new(r"^\s*(?:-\s*){3,}$|^\s*(?:\*\s*){3,}$|^\s*(?:_\s*){3,}$").unwrap(),
        table_sep: Regex::new(r"^\s*\|?[\s:|-]*-[\s:|-]*\|?\s*$").unwrap(),
        spaces: Regex::new(r"[ \t]{2,}").unwrap(),
        blanks: Regex::new(r"\n{3,}").unwrap(),
    })
}

/// 去掉常见 Markdown 修饰；代码块内容原样保留，只丢弃围栏行。
pub fn strip_markdown(s: &str) -> String {
    if s.trim().is_empty() {
        return s.to_string();
    }
    let r = res();
    let mut out: Vec<String> = Vec::new();
    let mut in_fence = false;
    for line in s.split('\n') {
        let trimmed = line.trim();
        if trimmed.starts_with("```") || trimmed.starts_with("~~~") {
            in_fence = !in_fence;
            continue;
        }
        if in_fence {
            out.push(line.to_string());
            continue;
        }
        if r.rule.is_match(line) {
            continue;
        }
        if r.table_sep.is_match(line) && line.contains(['-', '|', ':', ' ']) {
            continue;
        }
        let mut line = r.heading.replace(line, "").into_owned();
        line = r.quote.replace(&line, "").into_owned();
        line = r.list.replace(&line, "$1").into_owned();
        if line.contains('|') {
            line = line.replace('|', " ");
            line = r.spaces.replace_all(&line, " ").into_owned();
            line = line.trim().to_string();
        }
        line = inline(&line).trim_end_matches([' ', '\t']).to_string();
        out.push(line);
    }
    let mut text = out.join("\n");
    text = r.blanks.replace_all(&text, "\n\n").into_owned();
    text.trim().to_string()
}

fn inline(line: &str) -> String {
    let r = res();
    let mut line = r.image.replace_all(line, "$1").into_owned();
    line = r.link.replace_all(&line, "$1 ($2)").into_owned();
    line = r.code.replace_all(&line, "$1").into_owned();
    line = r.bold_star.replace_all(&line, "$1").into_owned();
    line = r.bold_under.replace_all(&line, "$1").into_owned();
    line = r.strike.replace_all(&line, "$1").into_owned();
    line = r.italic.replace_all(&line, "$1").into_owned();
    line = r.em_under.replace_all(&line, "$1$2$3").into_owned();
    line = r.html.replace_all(&line, "").into_owned();
    line = r.escape.replace_all(&line, "$1").into_owned();
    line
}
