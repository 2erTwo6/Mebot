---
name: mebot-mods
description: 开发、修改或维护 Mebot 扩展（mods）：用 WebHook 让扩展向会话注入消息，并把扩展部署成常驻服务。
---

# Mebot 扩展开发指南（后台 Worker 版）

这是一篇给后台 Worker 阅读的指南，用来指导后台 Worker 如何扩展 Mebot 本身。

## 背景

前台 Agent 是一个传话筒，通常情况下，是前台 Agent 单方面指挥你。但在很多需要开发扩展的时候，你需要和前台 Agent 共同完成此事。

Mebot 支持 WebHook，这是扩展的核心。你可以在 mebot 目录里找到 mebot.yaml 的配置文件，里面包含了 WebHook 的鉴权密钥，可以通过如下命令查询：

```
sed -n '/^webhook:/,/^[^[:space:]]/p' /xxxxx/mebot/mebot.yaml \
  | sed -n 's/^[[:space:]]*token:[[:space:]]*//p' \
  | head -n1
```

Mebot WebHook 是单向入口：向已有会话注入一条 `[webhook触发] <prompt>` 消息并立即触发 LLM 回复，不回传结果。

- 默认地址：`POST http://127.0.0.1:6285/webhook`。Token 可放在 JSON 的 `token` 字段、`Authorization: Bearer <token>` 或 `X-Webhook-Token` 头里。
- `session_id` 必须是已存在的会话：私聊为 `qq:private:<owner_qq>`，群聊为 `qq:group:<群号>`。

curl 示例：

```
curl -X POST http://127.0.0.1:6285/webhook \
  -H 'Content-Type: application/json' \
  -d '{"session_id":"qq:private:10001","prompt":"提醒我明早九点开会","token":"<webhook.token>"}'
```

返回状态码：

| 状态码 | 含义 |
|---|---|
| 202 | 成功返回 |
| 401 | token 错误 |
| 404 | 会话不存在 |
| 409 | 私聊正在生成 |

## 从零创建一个扩展

如下是开发一个扩展的完整闭环工作流示例。前台向你提交任务，要求你开发一个订阅主播开播下播的扩展，并且要在开播时发送直播封面/画面。

你（worker agent）：

1. 找到 mebot 目录，在里面创建 `mods` 目录。
2. 在 `mods` 目录里再创建一个目录，目录名就是扩展名，作为这个扩展目录，目录名使用英文。
3. 在这个目录里进行开发，最后配置成 systemd 服务常驻运行。在扩展目录里写程序，推荐使用 Python，尽可能避免使用非标准库；监控主播开播下播，只要主播开播，就向指定的会话发送 webhook 请求，携带必要的信息。这些都只是默认建议，实际不必过度严格遵守。
4. 除了代码本体之外，还需要留下一篇简单的文档，以便未来维护和使用，需要包含你是如何让它常驻运行的、服务名是什么，以及如何添加主播等等。

在扩展就绪后，实际的最终效果大概是这样的：

1. QQ 号为 12345678 的用户说希望你帮忙订阅一个叫籽岷的主播。
2. 你将这个主播添加到订阅名单中，无论你用什么方法。

当主播开播后，Python 程序下载封面图片文件到 `/mebot/mods/bililive-mod/tmp_image`，然后发送 webhook 请求：

```
curl -X POST http://127.0.0.1:6285/webhook \
  -H 'Content-Type: application/json' \
  -d '{"session_id":"qq:private:12345678","prompt":"用户订阅的主播籽岷开播了，请你发送一条提醒，要包含直播间封面，封面文件路径为....，格式固定为....","token":"<webhook.token>"}'
```

## 如何管理、编辑扩展

比如添加更多订阅的主播，或二次开发添加更多功能：如之前所说，阅读之前准备的文档即可。
