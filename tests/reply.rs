mod common;

use common::{content_response, test_config, wait_for, MockLlm, MockOneBot};
use mebot::llm;
use mebot::model::{self, Message, Part, Trigger};
use mebot::reply;
use mebot::store::Store;
use std::sync::Arc;
use std::time::Duration;

fn user_message(session: &str, platform_id: i64, text: &str) -> Message {
    Message {
        session_id: session.to_string(),
        role: model::ROLE_USER.to_string(),
        sender_id: Some(42),
        sender_name: "小明".to_string(),
        platform_message_id: Some(platform_id),
        parts: vec![Part::text(text)],
        event_time: 1_700_000_000_000,
        ..Default::default()
    }
}

fn mention_trigger(session: &str, message_id: i64) -> Trigger {
    Trigger {
        session_id: session.to_string(),
        reason: model::TRIGGER_MENTION.to_string(),
        trigger_message_id: message_id,
        sender_id: 42,
        sender_name: "小明".to_string(),
        group_name: "测试群".to_string(),
        self_id: 999,
        ..Default::default()
    }
}

#[tokio::test]
async fn group_reply_uses_snapshot_sends_quote_and_stores_reply() {
    let llm = MockLlm::start(vec![content_response("收到啦")]).await;
    let dir = tempfile::tempdir().unwrap();
    let cfg = Arc::new(test_config(dir.path(), &llm.base_url));
    let store = Arc::new(Store::open(&dir.path().join("mebot.db")).unwrap());
    let session = store
        .ensure_session(model::CHAT_GROUP, 1, "测试群")
        .unwrap();
    let mut msg = user_message(&session.id, 100, " 你好");
    store.insert_message_with_images(&mut msg, &[]).unwrap();
    let api = MockOneBot::new();
    let client = Arc::new(llm::Client::new(&cfg.llm.group));
    let engine = reply::Engine::new(store.clone(), cfg.clone(), client, api.clone());
    engine.submit(mention_trigger(&session.id, 100), 1, "测试群");
    assert!(
        wait_for(|| !api.group_sent().is_empty(), Duration::from_secs(3)).await,
        "reply was not sent"
    );
    let sent = api.group_sent();
    assert_eq!(sent.len(), 1);
    assert_eq!(sent[0].0, 1);
    let segs = &sent[0].1;
    assert_eq!(segs[0].seg_type, "reply");
    assert_eq!(segs[0].data.get("id").unwrap().as_str().unwrap(), "100");
    let all_text: String = segs
        .iter()
        .filter(|s| s.seg_type == "text")
        .map(|s| s.data.get("text").unwrap().as_str().unwrap())
        .collect();
    assert_eq!(all_text.trim(), "收到啦");
    let deadline = tokio::time::Instant::now() + Duration::from_secs(2);
    loop {
        let max = store.max_message_id(&session.id).unwrap();
        let msgs = store.list_messages_up_to(&session.id, max, 10).unwrap();
        if msgs.len() == 2 && msgs[1].role == "assistant" {
            assert_eq!(msgs[1].plain_text(), "收到啦");
            assert!(msgs[1].platform_message_id.unwrap() > 0);
            break;
        }
        assert!(
            tokio::time::Instant::now() < deadline,
            "assistant reply not stored"
        );
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    let last_request = llm.requests.lock().unwrap().last().unwrap().clone();
    assert_eq!(last_request["model"], "test-model");
    let prompt = last_request["messages"].to_string();
    assert!(prompt.contains("测试群"));
    assert!(prompt.contains("小明"));
    engine.close().await;
}

#[tokio::test]
async fn group_reply_converts_quote_mentions_and_keeps_raw_history() {
    let llm = MockLlm::start(vec![content_response("[引用:100] **好** @12345 你看")]).await;
    let dir = tempfile::tempdir().unwrap();
    let cfg = Arc::new(test_config(dir.path(), &llm.base_url));
    let store = Arc::new(Store::open(&dir.path().join("mebot.db")).unwrap());
    let session = store
        .ensure_session(model::CHAT_GROUP, 1, "测试群")
        .unwrap();
    let mut msg = user_message(&session.id, 100, "在吗");
    store.insert_message_with_images(&mut msg, &[]).unwrap();
    let api = MockOneBot::new();
    let client = Arc::new(llm::Client::new(&cfg.llm.group));
    let engine = reply::Engine::new(store.clone(), cfg.clone(), client, api.clone());
    let mut trigger = mention_trigger(&session.id, 555);
    trigger.trigger_message_id = 555;
    engine.submit(trigger, 1, "测试群");
    assert!(wait_for(|| !api.group_sent().is_empty(), Duration::from_secs(3)).await);
    let segs = &api.group_sent()[0].1;
    // 显式引用优先于自动引用触发消息。
    assert_eq!(segs[0].seg_type, "reply");
    assert_eq!(segs[0].data.get("id").unwrap().as_str().unwrap(), "100");
    assert_eq!(segs[1].seg_type, "text");
    assert_eq!(segs[1].data.get("text").unwrap().as_str().unwrap(), "好 ");
    assert_eq!(segs[2].seg_type, "at");
    assert_eq!(segs[2].data.get("qq").unwrap().as_str().unwrap(), "12345");
    assert_eq!(segs[3].seg_type, "text");
    assert_eq!(segs[3].data.get("text").unwrap().as_str().unwrap(), " 你看");
    assert!(
        wait_for(
            || store.max_message_id(&session.id).unwrap() == 2,
            Duration::from_secs(2)
        )
        .await
    );
    let msgs = store
        .list_messages_up_to(&session.id, store.max_message_id(&session.id).unwrap(), 10)
        .unwrap();
    assert_eq!(msgs[1].role, "assistant");
    assert_eq!(msgs[1].plain_text(), "[引用:100] **好** @12345 你看");
    engine.close().await;
}

#[tokio::test]
async fn none_reply_is_not_sent_or_stored() {
    let llm = MockLlm::start(vec![content_response("<NONE>")]).await;
    let dir = tempfile::tempdir().unwrap();
    let cfg = Arc::new(test_config(dir.path(), &llm.base_url));
    let store = Arc::new(Store::open(&dir.path().join("mebot.db")).unwrap());
    let session = store
        .ensure_session(model::CHAT_GROUP, 1, "测试群")
        .unwrap();
    let mut msg = user_message(&session.id, 100, "随便聊聊");
    store.insert_message_with_images(&mut msg, &[]).unwrap();
    let api = MockOneBot::new();
    let client = Arc::new(llm::Client::new(&cfg.llm.group));
    let engine = reply::Engine::new(store.clone(), cfg.clone(), client, api.clone());
    engine.submit(mention_trigger(&session.id, 100), 1, "测试群");
    assert!(wait_for(|| llm.request_count() >= 1, Duration::from_secs(3)).await);
    tokio::time::sleep(Duration::from_millis(150)).await;
    assert!(api.group_sent().is_empty());
    assert_eq!(store.max_message_id(&session.id).unwrap(), 1);
    engine.close().await;
}

#[tokio::test]
async fn scenario_judge_gates_proactive_reply() {
    let group_llm = MockLlm::start(vec![content_response("接一句")]).await;
    let judge_llm = MockLlm::start(vec![content_response("1"), content_response("2")]).await;
    let dir = tempfile::tempdir().unwrap();
    let mut cfg = test_config(dir.path(), &group_llm.base_url);
    cfg.llm.proactive_judge.base_url = judge_llm.base_url.clone();
    let cfg = Arc::new(cfg);
    let store = Arc::new(Store::open(&dir.path().join("mebot.db")).unwrap());
    let session = store
        .ensure_session(model::CHAT_GROUP, 1, "测试群")
        .unwrap();
    let mut msg = user_message(&session.id, 100, "群里有人说话");
    store.insert_message_with_images(&mut msg, &[]).unwrap();
    let api = MockOneBot::new();
    let client = Arc::new(llm::Client::new(&cfg.llm.group));
    let judge_client = Arc::new(llm::Client::new(&cfg.llm.proactive_judge));
    let engine = reply::Engine::new(store.clone(), cfg.clone(), client, api.clone());
    engine.set_proactive_judge(judge_client);
    let scenario = Trigger {
        session_id: session.id.clone(),
        reason: model::TRIGGER_SCENARIO.to_string(),
        trigger_message_id: 100,
        sender_id: 42,
        sender_name: "小明".to_string(),
        group_name: "测试群".to_string(),
        self_id: 999,
        ..Default::default()
    };
    engine.submit(scenario.clone(), 1, "测试群");
    assert!(wait_for(|| judge_llm.request_count() >= 1, Duration::from_secs(3)).await);
    tokio::time::sleep(Duration::from_millis(100)).await;
    assert_eq!(
        group_llm.request_count(),
        0,
        "judge rating 1 must stay silent"
    );
    assert!(api.group_sent().is_empty());
    engine.submit(scenario, 1, "测试群");
    assert!(wait_for(|| group_llm.request_count() >= 1, Duration::from_secs(3)).await);
    assert!(wait_for(|| !api.group_sent().is_empty(), Duration::from_secs(3)).await);
    assert_eq!(judge_llm.request_count(), 2);
    // 判断模型看到的 system prompt 包含 bot 身份与评级标准。
    let judge_prompt = judge_llm.requests.lock().unwrap()[0].to_string();
    assert!(judge_prompt.contains("主动回复判断器"));
    assert!(judge_prompt.contains("QQ 号 999"));
    engine.close().await;
}

#[tokio::test]
async fn mute_suppresses_proactive_but_not_direct_mentions() {
    let llm = MockLlm::start(vec![content_response("来了")]).await;
    let dir = tempfile::tempdir().unwrap();
    let cfg = Arc::new(test_config(dir.path(), &llm.base_url));
    let store = Arc::new(Store::open(&dir.path().join("mebot.db")).unwrap());
    let session = store
        .ensure_session(model::CHAT_GROUP, 1, "测试群")
        .unwrap();
    let mut msg = user_message(&session.id, 100, "聊天");
    store.insert_message_with_images(&mut msg, &[]).unwrap();
    let api = MockOneBot::new();
    let client = Arc::new(llm::Client::new(&cfg.llm.group));
    let engine = reply::Engine::new(store.clone(), cfg.clone(), client, api.clone());
    engine.mute_group(1, Duration::from_secs(60));
    assert!(engine.group_muted_public(1));
    let proactive = Trigger {
        session_id: session.id.clone(),
        reason: model::TRIGGER_PROBABILITY.to_string(),
        trigger_message_id: 100,
        group_name: "测试群".to_string(),
        self_id: 999,
        ..Default::default()
    };
    engine.submit(proactive, 1, "测试群");
    tokio::time::sleep(Duration::from_millis(150)).await;
    assert_eq!(llm.request_count(), 0);
    assert!(api.group_sent().is_empty());
    engine.submit(mention_trigger(&session.id, 100), 1, "测试群");
    assert!(
        wait_for(|| !api.group_sent().is_empty(), Duration::from_secs(3)).await,
        "direct mention must still work while muted"
    );
    assert!(engine.unmute_group(1));
    assert!(!engine.unmute_group(1));
    engine.close().await;
}

#[tokio::test]
async fn segment_mode_splits_blank_line_paragraphs_and_quotes_only_first() {
    let llm = MockLlm::start(vec![content_response("第一段\n\n第二段")]).await;
    let dir = tempfile::tempdir().unwrap();
    let mut cfg = test_config(dir.path(), &llm.base_url);
    cfg.groups.reply.segment = true;
    let cfg = Arc::new(cfg);
    let store = Arc::new(Store::open(&dir.path().join("mebot.db")).unwrap());
    let session = store
        .ensure_session(model::CHAT_GROUP, 1, "测试群")
        .unwrap();
    let mut msg = user_message(&session.id, 100, "在吗");
    store.insert_message_with_images(&mut msg, &[]).unwrap();
    let api = MockOneBot::new();
    let client = Arc::new(llm::Client::new(&cfg.llm.group));
    let engine = reply::Engine::new(store.clone(), cfg.clone(), client, api.clone());
    engine.submit(mention_trigger(&session.id, 100), 1, "测试群");
    assert!(
        wait_for(|| api.group_sent().len() == 2, Duration::from_secs(8)).await,
        "segmented reply should produce two messages"
    );
    let sent = api.group_sent();
    let first = &sent[0].1;
    assert_eq!(first[0].seg_type, "reply");
    let first_text: String = first
        .iter()
        .filter(|s| s.seg_type == "text")
        .map(|s| s.data.get("text").unwrap().as_str().unwrap())
        .collect();
    assert_eq!(first_text, "第一段");
    let second = &sent[1].1;
    assert_eq!(second.len(), 1);
    assert_eq!(second[0].seg_type, "text");
    assert_eq!(
        second[0].data.get("text").unwrap().as_str().unwrap(),
        "第二段"
    );
    let msgs = store
        .list_messages_up_to(&session.id, store.max_message_id(&session.id).unwrap(), 10)
        .unwrap();
    assert_eq!(msgs.len(), 2);
    assert_eq!(msgs[1].plain_text(), "第一段\n\n第二段");
    assert!(msgs[1].platform_message_id.is_some());
    engine.close().await;
}

#[tokio::test]
async fn group_vision_uses_pending_image_then_caption() {
    let llm = MockLlm::start(vec![
        content_response("看到了"),
        content_response("记得"),
        content_response("橘猫"),
    ])
    .await;
    let dir = tempfile::tempdir().unwrap();
    let mut cfg = test_config(dir.path(), &llm.base_url);
    cfg.llm.group.supports_vision = true;
    cfg.llm.vlm = cfg.llm.group.clone();
    cfg.image.caption.enabled = true;
    let store = Arc::new(Store::open(&dir.path().join("mebot.db")).unwrap());
    let session = store
        .ensure_session(model::CHAT_GROUP, 1, "测试群")
        .unwrap();
    let path = dir.path().join("photo.png");
    std::fs::write(&path, b"photo").unwrap();
    let asset = model::ImageAsset {
        id: "photo".into(),
        status: model::IMAGE_PENDING_CAPTION.into(),
        local_path: path.to_string_lossy().into_owned(),
        mime: "image/png".into(),
        ..Default::default()
    };
    let mut msg = user_message(&session.id, 100, "看图");
    msg.parts.push(Part::image("photo"));
    store
        .insert_message_with_images(&mut msg, std::slice::from_ref(&asset))
        .unwrap();
    store.set_image_downloaded(&asset).unwrap();
    assert!(store.claim_image_caption("photo").unwrap());
    let api = MockOneBot::new();
    let client = Arc::new(llm::Client::new(&cfg.llm.group));
    let engine = reply::Engine::new(store.clone(), Arc::new(cfg), client, api.clone());
    engine.submit(mention_trigger(&session.id, 100), 1, "测试群");
    assert!(wait_for(|| !api.group_sent().is_empty(), Duration::from_secs(3)).await);
    let first = llm.requests.lock().unwrap()[0]["messages"].to_string();
    assert!(first.contains(&llm::data_url("image/png", b"photo")));
    assert!(!first.contains("photo.png"));

    let mut next = user_message(&session.id, 101, "还记得吗");
    store.insert_message_with_images(&mut next, &[]).unwrap();
    engine.submit(mention_trigger(&session.id, 101), 1, "测试群");
    assert!(wait_for(|| api.group_sent().len() == 2, Duration::from_secs(3)).await);
    let second = llm.requests.lock().unwrap()[1]["messages"].to_string();
    assert!(second.contains(&llm::data_url("image/png", b"photo")));

    store.set_image_caption("photo", "橘猫", "vlm").unwrap();
    let mut last = user_message(&session.id, 102, "什么颜色");
    store.insert_message_with_images(&mut last, &[]).unwrap();
    engine.submit(mention_trigger(&session.id, 102), 1, "测试群");
    assert!(wait_for(|| api.group_sent().len() == 3, Duration::from_secs(3)).await);
    let third = llm.requests.lock().unwrap()[2]["messages"].to_string();
    assert!(third.contains("[图片: 橘猫]"));
    assert!(!third.contains("image_url"));
    engine.close().await;
}
