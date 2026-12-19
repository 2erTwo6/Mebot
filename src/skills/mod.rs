//! 磁盘技能库：首次启动写入内置技能，按任务扫描用户技能。

use std::collections::HashMap;
use std::fs;
use std::io::Write;
use std::path::{Path, PathBuf};

/// 技能文件夹名，位于配置文件所在目录。
pub const DIR_NAME: &str = "skills";

const BUILTINS: &[(&str, &str)] = &[
    ("skills-help", include_str!("assets/skills-help/SKILL.md")),
    ("mebot-mods", include_str!("assets/mebot-mods/SKILL.md")),
];

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Skill {
    pub name: String,
    pub description: String,
    /// 相对技能目录的路径，例如 `my-skill/SKILL.md`。
    pub path: String,
}

/// 某个配置目录对应的技能目录。
pub fn dir(config_dir: &Path) -> PathBuf {
    config_dir.join(DIR_NAME)
}

/// 创建技能目录并补齐缺失的内置技能；已有文件绝不覆盖。
pub fn ensure(config_dir: &Path) -> Result<String, String> {
    let dir = self::dir(config_dir);
    fs::create_dir_all(&dir).map_err(|e| format!("create skills directory: {}", e))?;
    for (name, body) in BUILTINS {
        let target = dir.join(name).join("SKILL.md");
        if target.exists() {
            continue;
        }
        if let Some(parent) = target.parent() {
            fs::create_dir_all(parent)
                .map_err(|e| format!("create skill directory for {}: {}", target.display(), e))?;
        }
        match fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&target)
        {
            Ok(mut f) => {
                f.write_all(body.as_bytes())
                    .map_err(|e| format!("write skill {}: {}", target.display(), e))?;
            }
            Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => {}
            Err(e) => return Err(format!("write skill {}: {}", target.display(), e)),
        }
    }
    Ok(dir.to_string_lossy().to_string())
}

/// 列出目录下可读的技能，按名字排序。格式错误的文件直接跳过。
pub fn discover(dir: &Path) -> Result<Vec<Skill>, String> {
    let entries = match fs::read_dir(dir) {
        Ok(e) => e,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(Vec::new()),
        Err(e) => return Err(format!("read skills directory: {}", e)),
    };
    let mut found = Vec::new();
    for entry in entries {
        let entry = entry.map_err(|e| format!("read skills directory entry: {}", e))?;
        let path = entry.path();
        let Some(file_name) = entry.file_name().to_str().map(|s| s.to_string()) else {
            continue;
        };
        if path.is_dir() {
            let rel = format!("{}/SKILL.md", file_name);
            if let Some(skill) = parse_skill(&path.join("SKILL.md"), &rel, &file_name) {
                found.push(skill);
            }
            continue;
        }
        if !file_name.to_lowercase().ends_with(".md") {
            continue;
        }
        let name = file_name[..file_name.len() - 3].to_string();
        if let Some(skill) = parse_skill(&path, &file_name, &name) {
            found.push(skill);
        }
    }
    found.sort_by(|a, b| a.name.cmp(&b.name));
    Ok(found)
}

/// 渲染 worker 提示词里的 `<skills>` 列表块；没有技能时返回空串。
pub fn block(dir: &str, list: &[Skill]) -> String {
    if list.is_empty() {
        return String::new();
    }
    let mut b = String::new();
    b.push_str("<skills>\n");
    b.push_str("下面是本机可用的技能。每个技能是一组按需加载的任务指令：需要时先用 bash 读取对应的 SKILL.md 全文，再按其中的步骤执行，不要只凭描述推断做法。\n");
    b.push_str(&format!("技能目录：{}\n", dir));
    for skill in list {
        b.push_str(&format!(
            "- `{}`：{}（文件：{}）\n",
            skill.name, skill.description, skill.path
        ));
    }
    b.push_str("</skills>");
    b
}

fn parse_skill(file: &Path, rel: &str, fallback: &str) -> Option<Skill> {
    let raw = fs::read_to_string(file).ok()?;
    let fields = parse_frontmatter(&raw)?;
    let description = fields
        .get("description")
        .map(|s| s.trim().to_string())
        .unwrap_or_default();
    if description.is_empty() {
        return None;
    }
    let mut name = fields
        .get("name")
        .map(|s| s.trim().to_string())
        .unwrap_or_default();
    if name.is_empty() {
        name = fallback.trim().to_string();
    }
    if name.is_empty() {
        return None;
    }
    Some(Skill {
        name,
        description,
        path: rel.to_string(),
    })
}

/// 只支持前置 frontmatter 里的单行 `key: value`。
pub fn parse_frontmatter(raw: &str) -> Option<HashMap<String, String>> {
    let raw = raw.strip_prefix('\u{feff}').unwrap_or(raw);
    let lines: Vec<&str> = raw.split('\n').collect();
    if lines.is_empty() || lines[0].trim() != "---" {
        return None;
    }
    let mut fields = HashMap::new();
    for line in lines.iter().skip(1) {
        let line = line.trim();
        if line == "---" {
            return Some(fields);
        }
        let Some((key, value)) = line.split_once(':') else {
            continue;
        };
        let key = key.trim();
        if key.is_empty() {
            continue;
        }
        let value = value.trim().trim_matches(|c| c == '"' || c == '\'');
        fields.insert(key.to_string(), value.to_string());
    }
    None
}
