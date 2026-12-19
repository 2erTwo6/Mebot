//! worker bash 命令的独立 systemd 瞬态 scope 隔离与内存上限。

use std::fs;
use std::path::Path;
use std::process::{Command, Output, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, Instant};
use tracing::{info, warn};

const SCOPE_UNIT_PREFIX: &str = "mebot-bash";
const SCOPE_PROBE_MEMORY: i64 = 64 << 20;
const AUTO_MEMORY_PERCENT: i64 = 60;
const SCOPE_PROBE_TIMEOUT: Duration = Duration::from_secs(5);

#[derive(Debug, Clone)]
pub struct BashExec {
    pub argv: Vec<String>,
    pub unit: String,
}

pub struct BashScope {
    systemd_run: Option<String>,
    systemctl: Option<String>,
    user: bool,
    seq: AtomicU64,
}

impl BashScope {
    pub fn probe(mem_max: i64) -> Self {
        let mut scope = Self {
            systemd_run: None,
            systemctl: None,
            user: unsafe { libc::geteuid() != 0 },
            seq: AtomicU64::new(0),
        };
        if !cfg!(target_os = "linux") {
            info!("worker bash 不隔离：只有 Linux 支持 systemd scope");
            return scope;
        }
        let Some(run_path) = look_path("systemd-run") else {
            warn!("worker bash 不隔离：找不到 systemd-run，命令会跑在 mebot 的 cgroup 内");
            return scope;
        };
        let Some(ctl_path) = look_path("systemctl") else {
            warn!("worker bash 不隔离：找不到 systemctl");
            return scope;
        };
        scope.systemd_run = Some(run_path.clone());
        scope.systemctl = Some(ctl_path);
        let unit = scope.next_unit();
        let args = scope.scope_args(&unit, &["/bin/true".to_string()], SCOPE_PROBE_MEMORY);
        let output = run_probe(&run_path, &args, SCOPE_PROBE_TIMEOUT);
        match output {
            Ok(o) if o.status.success() => {
                if mem_max > 0 {
                    info!(memory_max = mem_max, "worker bash 使用独立 systemd scope");
                } else {
                    info!("worker bash 使用独立 systemd scope（命令无内存上限）");
                }
            }
            Ok(o) => {
                scope.kill(&unit);
                warn!(
                    output = %String::from_utf8_lossy(&o.stderr).trim(),
                    "worker bash 不隔离：无法创建带内存上限的 systemd scope，命令会跑在 mebot 的 cgroup 内"
                );
                scope.systemd_run = None;
                scope.systemctl = None;
            }
            Err(e) => {
                scope.kill(&unit);
                warn!(error = %e, "worker bash 不隔离：无法创建带内存上限的 systemd scope，命令会跑在 mebot 的 cgroup 内");
                scope.systemd_run = None;
                scope.systemctl = None;
            }
        }
        scope
    }

    pub fn enabled(&self) -> bool {
        self.systemd_run.is_some()
    }

    fn next_unit(&self) -> String {
        format!(
            "{}-{}-{}",
            SCOPE_UNIT_PREFIX,
            std::process::id(),
            self.seq.fetch_add(1, Ordering::SeqCst) + 1
        )
    }

    fn scope_args(&self, unit: &str, argv: &[String], mem_max: i64) -> Vec<String> {
        let mut args = vec![
            "--scope".to_string(),
            "--quiet".to_string(),
            "--collect".to_string(),
        ];
        if self.user {
            args.push("--user".to_string());
        }
        if mem_max > 0 {
            args.push(format!("--property=MemoryMax={}", mem_max));
            args.push("--property=MemorySwapMax=0".to_string());
        }
        args.push(format!("--unit={}", unit));
        args.push("--".to_string());
        args.extend(argv.iter().cloned());
        args
    }

    /// 解析一次 worker 命令要执行的 argv 与所属 scope unit。
    pub fn command(&self, command: &str, mem_max: i64) -> BashExec {
        let shell = vec![
            "/bin/bash".to_string(),
            "-lc".to_string(),
            command.to_string(),
        ];
        if !self.enabled() {
            return BashExec {
                argv: shell,
                unit: String::new(),
            };
        }
        let unit = self.next_unit();
        let mut argv = vec![self.systemd_run.clone().unwrap_or_default()];
        argv.extend(self.scope_args(&unit, &shell, mem_max));
        BashExec { argv, unit }
    }

    /// 终止该 scope 内的所有进程。
    pub fn kill(&self, unit: &str) {
        if unit.is_empty() {
            return;
        }
        let Some(ctl) = &self.systemctl else {
            return;
        };
        let mut args: Vec<String> = Vec::new();
        if self.user {
            args.push("--user".to_string());
        }
        args.extend([
            "kill".to_string(),
            "--kill-whom=all".to_string(),
            "--signal=SIGKILL".to_string(),
            format!("{}.scope", unit),
        ]);
        let _ = Command::new(ctl).args(&args).output();
    }
}

fn run_probe(run_path: &str, args: &[String], timeout: Duration) -> Result<Output, String> {
    let mut child = Command::new(run_path)
        .args(args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| e.to_string())?;
    let deadline = Instant::now() + timeout;
    loop {
        match child.try_wait() {
            Ok(Some(_)) => return child.wait_with_output().map_err(|e| e.to_string()),
            Ok(None) => {
                if Instant::now() >= deadline {
                    let _ = child.kill();
                    let _ = child.wait();
                    return Err("probe timed out".to_string());
                }
                std::thread::sleep(Duration::from_millis(10));
            }
            Err(e) => return Err(e.to_string()),
        }
    }
}

fn look_path(name: &str) -> Option<String> {
    if name.contains('/') {
        return is_executable(Path::new(name)).then(|| name.to_string());
    }
    let path = std::env::var_os("PATH")?;
    for dir in std::env::split_paths(&path) {
        let candidate = dir.join(name);
        if is_executable(&candidate) {
            return Some(candidate.to_string_lossy().to_string());
        }
    }
    None
}

fn is_executable(path: &Path) -> bool {
    let Ok(meta) = fs::metadata(path) else {
        return false;
    };
    if !meta.is_file() {
        return false;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        meta.permissions().mode() & 0o111 != 0
    }
    #[cfg(not(unix))]
    {
        true
    }
}

/// 应用 `agent.bash_memory_max`：正数为字节；0 自动取物理内存 60%；负数关闭。
pub fn resolve_bash_memory_max(configured: i64) -> i64 {
    match configured {
        v if v > 0 => v,
        v if v < 0 => 0,
        _ => {
            let total = physical_memory();
            if total <= 0 {
                0
            } else {
                // 按 total / 100 * 60 的整数运算计算 60%。
                (total / 100) * AUTO_MEMORY_PERCENT
            }
        }
    }
}

/// 读取 /proc/meminfo 的 MemTotal（字节）；读取失败返回 0。
pub fn physical_memory() -> i64 {
    if !cfg!(target_os = "linux") {
        return 0;
    }
    let Ok(data) = fs::read_to_string("/proc/meminfo") else {
        return 0;
    };
    for line in data.lines() {
        let Some(rest) = line.strip_prefix("MemTotal:") else {
            continue;
        };
        let mut fields = rest.split_whitespace();
        let Some(kb) = fields.next() else {
            return 0;
        };
        return kb.parse::<i64>().map(|v| v * 1024).unwrap_or(0);
    }
    0
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::AtomicU64;

    fn scope() -> BashScope {
        BashScope {
            systemd_run: Some("/usr/bin/systemd-run".to_string()),
            systemctl: Some("/usr/bin/systemctl".to_string()),
            user: true,
            seq: AtomicU64::new(0),
        }
    }

    #[test]
    fn scope_args_with_and_without_memory_cap() {
        let s = scope();
        let argv = vec![
            "/bin/bash".to_string(),
            "-lc".to_string(),
            "echo hi".to_string(),
        ];
        let args = s.scope_args("unit-1", &argv, 1024);
        assert_eq!(
            args,
            vec![
                "--scope",
                "--quiet",
                "--collect",
                "--user",
                "--property=MemoryMax=1024",
                "--property=MemorySwapMax=0",
                "--unit=unit-1",
                "--",
                "/bin/bash",
                "-lc",
                "echo hi"
            ]
        );
        let args = s.scope_args("unit-2", &argv, 0);
        assert!(!args.iter().any(|a| a.starts_with("--property=")));
        assert!(args.contains(&"--unit=unit-2".to_string()));
    }

    #[test]
    fn command_wraps_only_when_scope_enabled() {
        let s = scope();
        let exec = s.command("echo hi", 2048);
        assert_eq!(exec.argv[0], "/usr/bin/systemd-run");
        assert!(exec.unit.starts_with("mebot-bash-"));
        assert!(exec.argv.iter().any(|a| a == "--property=MemoryMax=2048"));
        assert_eq!(exec.argv.last().unwrap(), "echo hi");

        let fallback = BashScope {
            systemd_run: None,
            systemctl: None,
            user: false,
            seq: AtomicU64::new(0),
        };
        assert!(!fallback.enabled());
        let exec = fallback.command("echo hi", 2048);
        assert_eq!(exec.argv, vec!["/bin/bash", "-lc", "echo hi"]);
        assert!(exec.unit.is_empty());
        // 清理无 unit 时是安全的空操作。
        fallback.kill("");
    }

    #[test]
    fn memory_cap_config_resolution() {
        assert_eq!(resolve_bash_memory_max(12345), 12345);
        assert_eq!(resolve_bash_memory_max(-1), 0);
        let auto = resolve_bash_memory_max(0);
        if physical_memory() > 0 {
            assert_eq!(auto, (physical_memory() / 100) * 60);
        }
    }
}
