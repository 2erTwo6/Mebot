fn main() {
    println!("cargo:rerun-if-env-changed=MEBOT_VERSION");
    let version = std::env::var("MEBOT_VERSION")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| env!("CARGO_PKG_VERSION").to_string());
    println!("cargo:rustc-env=MEBOT_VERSION={}", version);
}
