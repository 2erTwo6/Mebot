package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
)

// forwardBudget only tracks resource ids to avoid cycles. The owner explicitly
// wants complete forwards, so there are no depth/node/text-size limits.
type forwardBudget struct {
	seen map[string]bool
}

// expandForwards resolves incoming merged-forward segments through SnowLuma's
// get_forward_msg action and stores a readable transcript in the message part.
// Audio/video/file parts stay as markers; image parts are attached so the normal
// media pipeline can download them for the vision model.
func (a *App) expandForwards(ctx context.Context, p *onebot.Parsed) {
	if p == nil || len(p.Forwards) == 0 {
		return
	}
	for _, ref := range p.Forwards {
		if ref.PartIndex < 0 || ref.PartIndex >= len(p.Parts) {
			continue
		}
		if p.Parts[ref.PartIndex].Type != "forward" {
			continue
		}
		budget := &forwardBudget{seen: make(map[string]bool)}
		text, err := a.fetchForwardText(ctx, p, ref.ID, 1, budget)
		if err != nil {
			a.log.Warn("expand forward message", "forward_id", ref.ID, "err", err)
			p.Parts[ref.PartIndex].Text = model.UnavailablePlaceholder
			continue
		}
		if strings.TrimSpace(text) == "" {
			p.Parts[ref.PartIndex].Text = model.UnavailablePlaceholder
			continue
		}
		p.Parts[ref.PartIndex].Text = "[合并转发]\n" + text
		p.ForwardExpanded = true
	}
}

func (a *App) fetchForwardText(ctx context.Context, p *onebot.Parsed, id string, depth int, budget *forwardBudget) (string, error) {
	if budget.seen[id] {
		return model.UnavailablePlaceholder, nil
	}
	budget.seen[id] = true
	nodes, err := a.onebot.GetForwardMessages(ctx, id)
	if err != nil {
		return "", err
	}
	return a.renderForwardMessages(ctx, p, nodes, depth, budget), nil
}

func (a *App) renderForwardMessages(ctx context.Context, p *onebot.Parsed, nodes []onebot.ForwardMessage, depth int, budget *forwardBudget) string {
	lines := make([]string, 0, len(nodes))
	for _, node := range nodes {
		sender := strings.TrimSpace(node.Sender.Card)
		if sender == "" {
			sender = strings.TrimSpace(node.Sender.Nickname)
		}
		if sender == "" && node.UserID != 0 {
			sender = fmt.Sprintf("%d", node.UserID)
		}
		if sender == "" {
			sender = "QQ用户"
		}
		content := a.renderForwardSegments(ctx, p, node.Message, depth, budget)
		if content == "" {
			content = model.UnavailablePlaceholder
		}
		lines = append(lines, sender+": "+content)
	}
	return strings.Join(lines, "\n")
}

func (a *App) renderForwardSegments(ctx context.Context, p *onebot.Parsed, segments []onebot.Segment, depth int, budget *forwardBudget) string {
	var out strings.Builder
	for _, seg := range segments {
		switch strings.ToLower(seg.Type) {
		case "text":
			out.WriteString(forwardDataString(seg.Data, "text"))
		case "at":
			qq := forwardDataString(seg.Data, "qq")
			name := forwardDataString(seg.Data, "name")
			if name != "" {
				out.WriteString("@" + name)
			} else if qq != "" {
				out.WriteString("@" + qq)
			} else {
				out.WriteString("@某人")
			}
		case "reply":
			out.WriteString("[引用]")
		case "image":
			out.WriteString("[图片]")
			a.appendForwardImage(p, seg.Data)
		case "face", "mface", "marketface":
			out.WriteString("[表情]")
		case "record":
			out.WriteString("[语音]")
		case "video":
			out.WriteString("[视频]")
		case "file":
			name := forwardDataString(seg.Data, "name")
			if name == "" {
				name = forwardDataString(seg.Data, "file")
			}
			if name == "" {
				name = "文件"
			}
			out.WriteString("[文件: " + name + "]")
		case "json", "xml", "markdown":
			out.WriteString("[卡片消息]")
		case "forward":
			id := forwardDataString(seg.Data, "id")
			if id == "" {
				id = forwardDataString(seg.Data, "res_id")
			}
			if id == "" {
				id = forwardDataString(seg.Data, "forward_id")
			}
			if id == "" {
				out.WriteString("[合并转发]")
				continue
			}
			nested, err := a.fetchForwardText(ctx, p, id, depth+1, budget)
			if err != nil {
				out.WriteString(model.UnavailablePlaceholder)
				continue
			}
			out.WriteString("[合并转发]\n" + nested)
		default:
			out.WriteString("[消息类型: " + seg.Type + "]")
		}
	}
	return strings.TrimSpace(out.String())
}

// appendForwardImage attaches a forwarded image to the parsed message so the
// normal media pipeline downloads it and the prompt can send the original
// image to the vision model.
func (a *App) appendForwardImage(p *onebot.Parsed, data map[string]any) {
	if p == nil {
		return
	}
	url := strings.TrimSpace(forwardDataString(data, "url"))
	file := strings.TrimSpace(forwardDataString(data, "file"))
	if url == "" && (strings.HasPrefix(file, "http://") || strings.HasPrefix(file, "https://")) {
		url = file
	}
	id := uuid.NewString()
	idx := len(p.Parts)
	p.Parts = append(p.Parts, model.Part{Type: model.PartImage, ImageID: id})
	p.Images = append(p.Images, model.ImageRef{
		PartIndex: idx,
		URL:       url,
		File:      file,
		Summary:   strings.TrimSpace(forwardDataString(data, "summary")),
	})
}

func forwardDataString(data map[string]any, key string) string {
	if data == nil {
		return ""
	}
	v, ok := data[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	default:
		return fmt.Sprint(t)
	}
}
