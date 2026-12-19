mod common;

use axum::extract::State;
use axum::http::header;
use axum::response::IntoResponse;
use axum::routing::get;
use axum::Router;
use common::{content_response, test_config, wait_for, MockLlm, MockOneBot};
use image::{ImageBuffer, Rgb};
use mebot::llm;
use mebot::media;
use mebot::model::{self, ImageAsset, Message, Part};
use mebot::store::Store;
use std::sync::Arc;
use std::time::Duration;

async fn start_image_server(bytes: Vec<u8>) -> String {
    #[derive(Clone)]
    struct StateData {
        bytes: Vec<u8>,
    }
    async fn image(State(state): State<StateData>) -> impl IntoResponse {
        ([(header::CONTENT_TYPE, "image/png")], state.bytes.clone())
    }
    let app = Router::new()
        .route("/img.png", get(image))
        .with_state(StateData { bytes });
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move {
        let _ = axum::serve(listener, app).await;
    });
    format!("http://{}/img.png", addr)
}

fn png_bytes() -> Vec<u8> {
    let mut img: ImageBuffer<Rgb<u8>, Vec<u8>> = ImageBuffer::new(32, 32);
    for y in 0..32 {
        for x in 0..32 {
            let r = ((x * 7 + y * 3) % 255) as u8;
            let g = ((x * 5 + y * 11) % 255) as u8;
            let b = ((x * 13 + y * 2) % 255) as u8;
            img.put_pixel(x, y, Rgb([r, g, b]));
        }
    }
    let mut out = Vec::new();
    image::DynamicImage::ImageRgb8(img)
        .write_to(&mut std::io::Cursor::new(&mut out), image::ImageFormat::Png)
        .unwrap();
    out
}

async fn insert_image_message(
    store: &Store,
    session_id: &str,
    platform_id: i64,
    image_id: &str,
    url: &str,
    is_sticker: bool,
) {
    let mut msg = Message {
        session_id: session_id.to_string(),
        role: model::ROLE_USER.to_string(),
        platform_message_id: Some(platform_id),
        parts: vec![Part::image(image_id)],
        ..Default::default()
    };
    let asset = ImageAsset {
        id: image_id.to_string(),
        source_url: url.to_string(),
        is_sticker,
        ..Default::default()
    };
    store
        .insert_message_with_images(&mut msg, &[asset])
        .unwrap();
}

#[tokio::test]
async fn media_pipeline_downloads_hashes_dedups_and_captions_once() {
    let image_url = start_image_server(png_bytes()).await;
    let vlm_llm = MockLlm::start(vec![content_response("一只猫")]).await;
    let dir = tempfile::tempdir().unwrap();
    let mut cfg = test_config(dir.path(), &vlm_llm.base_url);
    cfg.image.caption.enabled = true;
    cfg.llm.vlm.base_url = vlm_llm.base_url.clone();
    cfg.llm.vlm.model = "vlm-model".to_string();
    let cfg = Arc::new(cfg);
    let store = Arc::new(Store::open(&cfg.db_path()).unwrap());
    let session = store.ensure_session(model::CHAT_GROUP, 123, "群").unwrap();
    insert_image_message(&store, &session.id, 1, "img-1", &image_url, false).await;
    let api = MockOneBot::new();
    let vlm = Arc::new(llm::Client::new(&cfg.llm.vlm));
    let api_dyn: Arc<dyn mebot::onebot::OneBotApi> = api;
    let pipeline = media::Pipeline::new(
        store.clone(),
        cfg.image.clone(),
        cfg.media_dir(),
        Some(vlm),
        api_dyn,
    );
    pipeline.start();
    assert!(
        wait_for(
            || {
                let first = store.get_image("img-1").ok().flatten();
                matches!(first, Some(a) if a.status == model::IMAGE_DONE && a.caption == "一只猫")
            },
            Duration::from_secs(5)
        )
        .await,
        "media pipeline did not caption the first image"
    );
    insert_image_message(&store, &session.id, 2, "img-2", &image_url, true).await;
    pipeline.enqueue_download("img-2");
    assert!(
        wait_for(
            || {
                matches!(
                    store.get_image("img-2").ok().flatten(),
                    Some(b) if b.status == model::IMAGE_DUPLICATE && b.canonical_id == "img-1"
                )
            },
            Duration::from_secs(5)
        )
        .await,
        "second image should be deduplicated"
    );
    assert_eq!(vlm_llm.request_count(), 1);
    let first = store.get_image("img-1").unwrap().unwrap();
    assert_eq!(first.caption_model, "vlm-model");
    assert!(
        first.is_sticker,
        "duplicate sticker should upgrade canonical"
    );
    assert!(first.has_hashes);
    assert_eq!((first.width, first.height), (32, 32));
    assert!(first.sha256.len() == 64);
    assert!(std::path::Path::new(&first.local_path).exists());
    assert!(std::path::Path::new(&first.vision_path).exists());
    assert!(first.local_path.contains("images"));
    let second = store.get_image("img-2").unwrap().unwrap();
    assert!(second.is_sticker);
    assert!(second.local_path.is_empty());
    // 判断转述请求包含图片 data URL 与群图片默认提示词。
    let request = vlm_llm.requests.lock().unwrap()[0].clone();
    let msgs = request["messages"].as_array().unwrap();
    let content = &msgs[0]["content"];
    assert_eq!(content[0]["type"], "text");
    assert!(content[0]["text"].as_str().unwrap().contains("表情包"));
    assert_eq!(content[1]["type"], "image_url");
    assert!(content[1]["image_url"]["url"]
        .as_str()
        .unwrap()
        .starts_with("data:image/jpeg;base64,"));
    pipeline.close().await;
}

#[tokio::test]
async fn group_duplicate_of_private_image_gets_captioned() {
    let image_url = start_image_server(png_bytes()).await;
    let vlm_llm = MockLlm::start(vec![content_response("补转述")]).await;
    let dir = tempfile::tempdir().unwrap();
    let mut cfg = test_config(dir.path(), &vlm_llm.base_url);
    cfg.image.caption.enabled = true;
    cfg.llm.vlm.base_url = vlm_llm.base_url.clone();
    cfg.llm.vlm.model = "vlm-model".to_string();
    let cfg = Arc::new(cfg);
    let store = Arc::new(Store::open(&cfg.db_path()).unwrap());
    let group = store.ensure_session(model::CHAT_GROUP, 123, "群").unwrap();
    let private = store
        .ensure_session(model::CHAT_PRIVATE, 42, "主人")
        .unwrap();
    insert_image_message(&store, &private.id, 1, "pimg", &image_url, false).await;
    let api = MockOneBot::new();
    let vlm = Arc::new(llm::Client::new(&cfg.llm.vlm));
    let api_dyn: Arc<dyn mebot::onebot::OneBotApi> = api;
    let pipeline = media::Pipeline::new(
        store.clone(),
        cfg.image.clone(),
        cfg.media_dir(),
        Some(vlm),
        api_dyn,
    );
    pipeline.start();
    assert!(
        wait_for(
            || {
                matches!(
                    store.get_image("pimg").ok().flatten(),
                    Some(a) if a.status == model::IMAGE_DONE && a.caption.is_empty()
                )
            },
            Duration::from_secs(5)
        )
        .await,
        "private image should be downloaded without caption"
    );
    assert_eq!(vlm_llm.request_count(), 0);
    insert_image_message(&store, &group.id, 2, "gimg", &image_url, false).await;
    pipeline.enqueue_download("gimg");
    assert!(
        wait_for(
            || {
                let p = store.get_image("pimg").ok().flatten();
                let g = store.get_image("gimg").ok().flatten();
                matches!(p, Some(a) if a.caption == "补转述")
                    && matches!(g, Some(b) if b.status == model::IMAGE_DUPLICATE && b.canonical_id == "pimg")
            },
            Duration::from_secs(5)
        )
        .await,
        "group duplicate should requeue caption on canonical private image"
    );
    assert_eq!(vlm_llm.request_count(), 1);
    pipeline.close().await;
}
