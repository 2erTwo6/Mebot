//! Command mebot runs the Mebot QQ bot framework.

use axum::routing::{any, get};
use axum::Router;
use mebot::agent;
use mebot::app::App;
use mebot::config;
use mebot::llm;
use mebot::media;
use mebot::onebot::{self, OneBotApi};
use mebot::reply;
use mebot::skills;
use mebot::store::Store;
use mebot::websearch;
use std::net::SocketAddr;
use std::sync::Arc;
use std::time::Duration;
use tokio::net::TcpListener;
use tokio_util::sync::CancellationToken;
use tracing::{error, info, warn};

const VERSION: &str = env!("MEBOT_VERSION");

struct Cli {
    config: String,
    version: bool,
}

fn parse_cli() -> Result<Cli, String> {
    let mut cli = Cli {
        config: "mebot.yaml".to_string(),
        version: false,
    };
    let mut args = std::env::args().skip(1);
    while let Some(arg) = args.next() {
        match arg.as_str() {
            "-version" | "--version" => cli.version = true,
            "-h" | "--help" => {
                println!("Usage: mebot [-config path] [-version]");
                std::process::exit(0);
            }
            "-config" | "--config" => {
                let Some(v) = args.next() else {
                    return Err("flag needs an argument: -config".to_string());
                };
                cli.config = v;
            }
            other if other.starts_with("-config=") => {
                cli.config = other["-config=".len()..].to_string();
            }
            other if other.starts_with("--config=") => {
                cli.config = other["--config=".len()..].to_string();
            }
            other => return Err(format!("flag provided but not defined: {}", other)),
        }
    }
    Ok(cli)
}

fn setup_logging(level: &str, format: &str) -> Result<(), String> {
    let lvl = match level.to_lowercase().as_str() {
        "debug" => "debug",
        "info" | "" => "info",
        "warn" | "warning" => "warn",
        "error" => "error",
        _ => return Err(format!("invalid log level {:?}", level)),
    };
    let filter = tracing_subscriber::EnvFilter::new(lvl);
    match format.to_lowercase().as_str() {
        "json" => tracing_subscriber::fmt()
            .with_env_filter(filter)
            .json()
            .with_writer(std::io::stderr)
            .with_ansi(false)
            .try_init()
            .map_err(|e| e.to_string()),
        "text" | "" => tracing_subscriber::fmt()
            .with_env_filter(filter)
            .with_writer(std::io::stderr)
            .with_ansi(false)
            .try_init()
            .map_err(|e| e.to_string()),
        _ => Err(format!(
            "invalid log format {:?} (want text or json)",
            format
        )),
    }
}

async fn wait_for_signal() {
    let ctrl_c = async {
        let _ = tokio::signal::ctrl_c().await;
    };
    #[cfg(unix)]
    {
        let terminate = async {
            if let Ok(mut sig) =
                tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())
            {
                sig.recv().await;
            } else {
                std::future::pending::<()>().await;
            }
        };
        tokio::select! {
            _ = ctrl_c => {}
            _ = terminate => {}
        }
    }
    #[cfg(not(unix))]
    {
        ctrl_c.await;
    }
}

#[tokio::main]
async fn main() {
    let cli = match parse_cli() {
        Ok(c) => c,
        Err(e) => {
            eprintln!("{}", e);
            std::process::exit(2);
        }
    };
    if cli.version {
        println!("mebot {}", VERSION);
        return;
    }
    let cfg = match config::load(std::path::Path::new(&cli.config)) {
        Ok(c) => Arc::new(c),
        Err(e) => {
            eprintln!("config error: {}", e);
            std::process::exit(2);
        }
    };
    if let Err(e) = setup_logging(&cfg.log.level, &cfg.log.format) {
        eprintln!("logging error: {}", e);
        std::process::exit(2);
    }

    let skills_dir = match skills::ensure(&cfg.config_dir) {
        Ok(d) => d,
        Err(e) => {
            error!(error = %e, "prepare skills directory");
            std::process::exit(1);
        }
    };
    info!(dir = %skills_dir, "skills ready");

    let store = match Store::open(&cfg.db_path()) {
        Ok(s) => Arc::new(s),
        Err(e) => {
            error!(error = %e, "open database");
            std::process::exit(1);
        }
    };
    match store.mark_running_tasks_abnormal() {
        Ok(n) if n > 0 => info!(count = n, "marked previously running tasks abnormal"),
        Ok(_) => {}
        Err(e) => warn!(error = %e, "mark abnormal tasks"),
    }
    if let Err(e) = store.reset_images_in_flight() {
        warn!(error = %e, "reset image jobs");
    }

    let group_llm = Arc::new(llm::Client::new(&cfg.llm.group));
    let judge_llm = Arc::new(llm::Client::new(&cfg.llm.proactive_judge));
    let orchestrator = Arc::new(llm::Client::new(&cfg.llm.private.orchestrator));
    let worker_llm = Arc::new(llm::Client::new(&cfg.llm.private.worker));
    let vlm = if cfg.image.caption.enabled {
        Some(Arc::new(llm::Client::new(&cfg.llm.vlm)))
    } else {
        None
    };

    let (ob, events_rx) = onebot::Server::new(cfg.onebot.clone());
    let api: Arc<dyn OneBotApi> = ob.clone();
    let media_pipeline = media::Pipeline::new(
        store.clone(),
        cfg.image.clone(),
        cfg.media_dir(),
        vlm,
        api.clone(),
    );
    let reply_engine = reply::Engine::new(store.clone(), cfg.clone(), group_llm, api.clone());
    reply_engine.set_proactive_judge(judge_llm);
    let agent_manager = agent::Manager::new(
        store.clone(),
        cfg.clone(),
        orchestrator,
        worker_llm,
        api.clone(),
    );
    {
        let ob_ready = ob.clone();
        agent_manager.set_ready_check(Arc::new(move || ob_ready.connected()));
    }
    agent_manager.set_skills_dir(&skills_dir);
    if cfg.web_search.enabled {
        let search = Arc::new(websearch::Client::new(&cfg.web_search));
        reply_engine.set_web_search(search.clone());
        agent_manager.set_web_search(search);
        info!(
            provider = %cfg.web_search.provider,
            max_results = cfg.web_search.max_results,
            "web search enabled"
        );
    }
    let application = App::new(
        cfg.clone(),
        store.clone(),
        ob.clone(),
        media_pipeline.clone(),
        reply_engine.clone(),
        agent_manager.clone(),
        events_rx,
    );

    // 先绑定监听端口，再启动后台任务；绑定失败直接退出。
    let main_listener = match TcpListener::bind(&cfg.onebot.listen).await {
        Ok(l) => l,
        Err(e) => {
            error!(addr = %cfg.onebot.listen, error = %e, "http server failed");
            std::process::exit(1);
        }
    };
    let webhook_listener = match TcpListener::bind(&cfg.webhook.listen).await {
        Ok(l) => l,
        Err(e) => {
            error!(addr = %cfg.webhook.listen, error = %e, "webhook server failed");
            std::process::exit(1);
        }
    };

    media_pipeline.start();
    agent_manager.start();
    {
        let reconcile = agent_manager.clone();
        tokio::spawn(async move {
            reconcile.reconcile_abnormal_tasks().await;
        });
    }
    let shutdown = CancellationToken::new();
    let app_task = {
        let app = application.clone();
        let token = shutdown.clone();
        tokio::spawn(async move {
            app.run(token).await;
        })
    };
    let main_router = Router::new()
        .route(&cfg.onebot.path, get(onebot::Server::ws_route))
        .with_state(ob.clone())
        .merge(
            Router::new()
                .route("/healthz", get(App::health_route))
                .with_state(application.clone()),
        );
    let webhook_router = Router::new()
        .route(&cfg.webhook.path, any(App::webhook_route))
        .with_state(application.clone());

    let main_server = {
        let token = shutdown.clone();
        let addr = cfg.onebot.listen.clone();
        let path = cfg.onebot.path.clone();
        let token_err = shutdown.clone();
        tokio::spawn(async move {
            info!(addr = %addr, onebot_path = %path, "http listening");
            let result = axum::serve(
                main_listener,
                main_router.into_make_service_with_connect_info::<SocketAddr>(),
            )
            .with_graceful_shutdown(async move {
                token.cancelled().await;
            })
            .await;
            if let Err(e) = result {
                error!(error = %e, "http server failed");
                token_err.cancel();
            }
        })
    };
    let webhook_server = {
        let token = shutdown.clone();
        let addr = cfg.webhook.listen.clone();
        let path = cfg.webhook.path.clone();
        let token_err = shutdown.clone();
        tokio::spawn(async move {
            info!(addr = %addr, path = %path, "webhook listening");
            let result = axum::serve(
                webhook_listener,
                webhook_router.into_make_service_with_connect_info::<SocketAddr>(),
            )
            .with_graceful_shutdown(async move {
                token.cancelled().await;
            })
            .await;
            if let Err(e) = result {
                error!(error = %e, "webhook server failed");
                token_err.cancel();
            }
        })
    };
    {
        let token = shutdown.clone();
        tokio::spawn(async move {
            wait_for_signal().await;
            token.cancel();
        });
    }

    shutdown.cancelled().await;
    info!("shutting down");
    let _ = tokio::time::timeout(Duration::from_secs(5), app_task).await;
    application.close().await;
    ob.close().await;
    let _ = tokio::time::timeout(Duration::from_secs(10), async {
        let _ = main_server.await;
        let _ = webhook_server.await;
    })
    .await;
    info!("mebot stopped");
}
