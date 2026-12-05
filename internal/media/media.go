// Package media downloads chat images, computes perceptual hashes, deduplicates
// near-identical images and asks a VLM to describe the survivors.
package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/imagehash"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/store"
)

// MessageFetcher is the OneBot get_msg action, used to refresh expired media
// URLs. It is an interface here to keep media independent of the OneBot
// transport package.
type MessageFetcher interface {
	GetMessage(ctx context.Context, messageID int64) (json.RawMessage, error)
}

// Pipeline is the asynchronous image worker.
type Pipeline struct {
	store    *store.Store
	cfg      config.ImageConfig
	mediaDir string
	vlm      *llm.Client
	log      *slog.Logger

	downloadQueue chan string
	captionQueue  chan string
	queued        map[string]bool
	queueMu       sync.Mutex

	registryMu sync.Mutex

	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	http    *http.Client
	fetcher MessageFetcher
}

// New builds an image pipeline. vlm may be nil when captioning is disabled.
func New(st *store.Store, cfg config.ImageConfig, mediaDir string, vlm *llm.Client, log *slog.Logger) *Pipeline {
	if log == nil {
		log = slog.Default()
	}
	timeout := cfg.DownloadTimeout.D()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Pipeline{
		store:         st,
		cfg:           cfg,
		mediaDir:      mediaDir,
		vlm:           vlm,
		log:           log.With("component", "media"),
		downloadQueue: make(chan string, 256),
		captionQueue:  make(chan string, 256),
		queued:        make(map[string]bool),
		http:          &http.Client{Timeout: timeout},
	}
}

// SetMessageFetcher allows the pipeline to refresh expired image URLs through
// get_msg.
func (p *Pipeline) SetMessageFetcher(f MessageFetcher) { p.fetcher = f }

// Start launches workers and requeues jobs left behind by a previous run.
func (p *Pipeline) Start(parent context.Context) {
	if p.ctx != nil {
		return
	}
	p.ctx, p.cancel = context.WithCancel(parent)
	for i := 0; i < 2; i++ {
		p.wg.Add(1)
		go p.downloadLoop()
	}
	workers := p.cfg.Caption.Concurrency
	if workers <= 0 {
		workers = 1
	}
	for i := 0; i < workers; i++ {
		p.wg.Add(1)
		go p.captionLoop()
	}
	go p.requeuePending()
}

func (p *Pipeline) requeuePending() {
	ctx := p.ctx
	ids, err := p.store.ListImageIDsByStatus(ctx, model.ImagePendingDownload, 2000)
	if err != nil {
		p.log.Error("list pending downloads", "err", err)
	} else {
		for _, id := range ids {
			p.EnqueueDownload(id)
		}
	}
	if p.cfg.Caption.Enabled && p.vlm != nil {
		ids, err = p.store.ListImageIDsByStatus(ctx, model.ImagePendingCaption, 2000)
		if err != nil {
			p.log.Error("list pending captions", "err", err)
		} else {
			for _, id := range ids {
				// Private images never wait for captions. Clear old pending
				// state left by an earlier build instead of calling the VLM.
				kind, err := p.store.ImageSourceKind(ctx, id)
				if err != nil {
					p.log.Error("resolve pending caption source", "id", id, "err", err)
					continue
				}
				if kind != model.ChatGroup {
					_ = p.store.SetImageCaption(ctx, id, "", "")
					continue
				}
				p.EnqueueCaption(id)
			}
		}
	}
}

// Close stops workers and waits for them.
func (p *Pipeline) Close() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}

// EnqueueDownload schedules an image for download.
func (p *Pipeline) EnqueueDownload(id string) {
	p.enqueue(p.downloadQueue, "d:"+id, id)
}

// EnqueueCaption schedules an image for VLM captioning.
func (p *Pipeline) EnqueueCaption(id string) {
	if !p.cfg.Caption.Enabled || p.vlm == nil {
		return
	}
	p.enqueue(p.captionQueue, "c:"+id, id)
}

func (p *Pipeline) enqueue(q chan string, key, id string) {
	p.queueMu.Lock()
	if p.queued[key] {
		p.queueMu.Unlock()
		return
	}
	p.queued[key] = true
	p.queueMu.Unlock()
	select {
	case q <- id:
	default:
		p.queueMu.Lock()
		delete(p.queued, key)
		p.queueMu.Unlock()
		p.log.Warn("media queue full; dropping job", "id", id)
	}
}

func (p *Pipeline) unqueue(key string) {
	p.queueMu.Lock()
	delete(p.queued, key)
	p.queueMu.Unlock()
}

func (p *Pipeline) downloadLoop() {
	defer p.wg.Done()
	for {
		select {
		case <-p.ctx.Done():
			return
		case id := <-p.downloadQueue:
			p.unqueue("d:" + id)
			p.processDownload(id)
		}
	}
}

func (p *Pipeline) captionLoop() {
	defer p.wg.Done()
	for {
		select {
		case <-p.ctx.Done():
			return
		case id := <-p.captionQueue:
			p.unqueue("c:" + id)
			p.processCaption(id)
		}
	}
}

func (p *Pipeline) processDownload(id string) {
	ctx := p.ctx
	ok, err := p.store.ClaimImageDownload(ctx, id)
	if err != nil {
		p.log.Error("claim image download", "id", id, "err", err)
		return
	}
	if !ok {
		return
	}
	a, err := p.store.GetImage(ctx, id)
	if err != nil || a == nil {
		p.log.Error("load image", "id", id, "err", err)
		return
	}
	if a.SourceURL == "" {
		_ = p.store.SetImageFailed(ctx, id, "image has no URL")
		return
	}
	data, mime, err := p.fetchWithRetry(ctx, a.SourceURL)
	if err != nil {
		if refreshed, ok := p.refreshURL(ctx, a); ok {
			a.SourceURL = refreshed
			data, mime, err = p.fetchWithRetry(ctx, refreshed)
		}
	}
	if err != nil {
		p.log.Warn("download image failed", "id", id, "err", err)
		_ = p.store.SetImageFailed(ctx, id, truncate(err.Error(), 500))
		return
	}
	sha := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sha[:])

	kind, kindErr := p.store.ImageSourceKind(ctx, id)
	if kindErr != nil {
		p.log.Error("resolve image source kind", "id", id, "err", kindErr)
	}
	captionGroup := p.cfg.Caption.Enabled && p.vlm != nil && kind == model.ChatGroup

	p.registryMu.Lock()
	defer p.registryMu.Unlock()

	if existing, err := p.store.GetImageBySHA(ctx, shaHex); err == nil && existing != nil && existing.ID != id {
		_ = p.store.SetImageDuplicate(ctx, id, existing.ID, a.IsSticker)
		if captionGroup {
			switch {
			case existing.Status == model.ImageFailed:
				if err := p.store.RequeueImage(ctx, existing.ID); err == nil {
					p.EnqueueCaption(existing.ID)
				}
			case existing.Status == model.ImageDone && existing.Caption == "":
				if err := p.store.QueueImageCaption(ctx, existing.ID); err == nil {
					p.EnqueueCaption(existing.ID)
				}
			}
		}
		return
	}

	imgCfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(data))
	if cfgErr != nil {
		_ = p.store.SetImageFailed(ctx, id, "unsupported image: "+truncate(cfgErr.Error(), 300))
		return
	}
	if imgCfg.Width <= 0 || imgCfg.Height <= 0 || int64(imgCfg.Width)*int64(imgCfg.Height) > 40_000_000 {
		_ = p.store.SetImageFailed(ctx, id, fmt.Sprintf("image dimensions too large: %dx%d", imgCfg.Width, imgCfg.Height))
		return
	}
	hash, imgCfg, err := imagehash.Decode(bytes.NewReader(data))
	if err != nil {
		_ = p.store.SetImageFailed(ctx, id, "unsupported image: "+truncate(err.Error(), 300))
		return
	}
	best, ok := p.findNearDuplicate(ctx, hash)
	if ok {
		_ = p.store.SetImageDuplicate(ctx, id, best.ID, a.IsSticker)
		return
	}

	local, vision, err := p.save(ctx, id, data, mime)
	if err != nil {
		_ = p.store.SetImageFailed(ctx, id, "save image: "+truncate(err.Error(), 300))
		return
	}
	a.Sha256 = shaHex
	a.PHash = hash.PHash
	a.DHash = hash.DHash
	a.HasHashes = true
	a.Status = model.ImagePendingCaption
	if !captionGroup {
		a.Status = model.ImageDone
	}
	a.LocalPath = local
	a.VisionPath = vision
	a.MIME = mime
	a.Width = imgCfg.Width
	a.Height = imgCfg.Height
	a.SizeBytes = int64(len(data))
	if err := p.store.SetImageDownloaded(ctx, a); err != nil {
		p.log.Error("save image metadata", "id", id, "err", err)
		return
	}
	if a.Status == model.ImagePendingCaption {
		p.EnqueueCaption(id)
	}
}

func (p *Pipeline) findNearDuplicate(ctx context.Context, h imagehash.Hash) (model.ImageAsset, bool) {
	since := time.Now().Add(-p.cfg.Dedup.Window.D()).UnixMilli()
	candidates, err := p.store.ListHashCandidates(ctx, since, p.cfg.Dedup.Candidates)
	if err != nil {
		p.log.Warn("list hash candidates", "err", err)
		return model.ImageAsset{}, false
	}
	bestScore := 1 << 30
	var best model.ImageAsset
	for _, c := range candidates {
		if !c.HasHashes {
			continue
		}
		pd := imagehash.Distance(c.PHash, h.PHash)
		dd := imagehash.Distance(c.DHash, h.DHash)
		if pd <= p.cfg.Dedup.PHashDistance && dd <= p.cfg.Dedup.DHashDistance {
			if score := pd + dd; score < bestScore {
				bestScore = score
				best = c
			}
		}
	}
	return best, bestScore < 1<<30
}

func (p *Pipeline) fetchWithRetry(ctx context.Context, url string) ([]byte, string, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, "", ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		data, mime, err := p.fetch(ctx, url)
		if err == nil {
			return data, mime, nil
		}
		lastErr = err
	}
	return nil, "", lastErr
}

func (p *Pipeline) fetch(ctx context.Context, url string) ([]byte, string, error) {
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return nil, "", fmt.Errorf("unsupported image URL scheme")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mebot/1.0")
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("image server returned %s", resp.Status)
	}
	max := p.cfg.MaxBytes
	if max <= 0 {
		max = 20 << 20
	}
	limited := io.LimitReader(resp.Body, max+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > max {
		return nil, "", fmt.Errorf("image exceeds %d bytes", max)
	}
	mime := http.DetectContentType(data)
	if !strings.HasPrefix(mime, "image/") {
		return nil, "", fmt.Errorf("unexpected content type %q", mime)
	}
	return data, mime, nil
}

func (p *Pipeline) save(ctx context.Context, id string, data []byte, mime string) (local, vision string, err error) {
	ext := extensionFor(mime)
	dir := filepath.Join(p.mediaDir, "images", time.Now().Format("2006"), time.Now().Format("01"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	local = filepath.Join(dir, id+ext)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		return "", "", err
	}
	vision, err = p.makeVision(local, filepath.Join(dir, id+"_vision.jpg"))
	if err != nil {
		// The original is still usable by a vision model; fall back to it.
		return local, local, nil
	}
	return local, vision, nil
}

func (p *Pipeline) makeVision(src, dst string) (string, error) {
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		return "", err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	maxEdge := p.cfg.Caption.VisionMaxEdge
	if maxEdge <= 0 {
		maxEdge = 1568
	}
	if w > maxEdge || h > maxEdge {
		scale := float64(maxEdge) / float64(w)
		if hs := float64(maxEdge) / float64(h); hs < scale {
			scale = hs
		}
		w = int(float64(w) * scale)
		h = int(float64(h) * scale)
		if w < 1 {
			w = 1
		}
		if h < 1 {
			h = 1
		}
	}
	dstImg := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dstImg, dstImg.Bounds(), &image.Uniform{C: image.White}, image.Point{}, draw.Src)
	draw.CatmullRom.Scale(dstImg, dstImg.Bounds(), img, b, draw.Over, nil)
	out, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer out.Close()
	if err := jpeg.Encode(out, dstImg, &jpeg.Options{Quality: 85}); err != nil {
		return "", err
	}
	return dst, nil
}

func extensionFor(mime string) string {
	switch mime {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".img"
	}
}

func (p *Pipeline) processCaption(id string) {
	ctx := p.ctx
	if !p.cfg.Caption.Enabled || p.vlm == nil {
		return
	}
	ok, err := p.store.ClaimImageCaption(ctx, id)
	if err != nil {
		p.log.Error("claim image caption", "id", id, "err", err)
		return
	}
	if !ok {
		return
	}
	a, err := p.store.GetImage(ctx, id)
	if err != nil || a == nil {
		return
	}
	path := a.VisionPath
	if path == "" {
		path = a.LocalPath
	}
	data, err := os.ReadFile(path)
	if err != nil {
		_ = p.store.SetImageFailed(ctx, id, "read image for caption: "+err.Error())
		return
	}
	mime := "image/jpeg"
	if path == a.LocalPath || a.VisionPath == "" {
		if a.MIME != "" {
			mime = a.MIME
		}
	}
	attempts, _ := p.store.IncrementImageAttempts(ctx, id)
	resp, err := p.vlm.Complete(ctx, llm.Request{
		Messages: []llm.Message{
			llm.UserWithImages(p.captionPrompt(a.IsSticker), []string{llm.DataURL(mime, data)}),
		},
	})
	if err != nil {
		if attempts <= p.cfg.Caption.Retries {
			p.log.Warn("vlm caption failed; retrying", "id", id, "attempt", attempts, "err", err)
			if e := p.store.RequeueImageCaption(ctx, id); e == nil {
				p.EnqueueCaption(id)
			}
			return
		}
		_ = p.store.SetImageFailed(ctx, id, "vlm: "+truncate(err.Error(), 500))
		return
	}
	caption := strings.TrimSpace(resp.Content)
	if caption == "" {
		caption = model.UnavailablePlaceholder
	}
	_ = p.store.SetImageCaption(ctx, id, caption, p.vlm.Model())
}

const (
	defaultImageCaptionPrompt = "这是一张普通聊天图片，不是表情包。请用中文客观描述这张图片，保留图中可读文字，说明主体、场景和细节，不超过200字。"

	defaultStickerCaptionPrompt = `这是一张 QQ 聊天表情包（贴纸/梗图），不是普通照片。请用中文输出一行转述，不要换行，总字数不超过200字，并按以下顺序写：
定性：用一句话判断它的情绪和用途，例如搞笑吐槽、卖萌、嘲讽、无语、惊讶、庆祝、安慰或抽象。
标签：给出3到5个简短标签，用顿号分隔，覆盖情绪、主体、梗或使用场景。
画面：客观描述画面主体、可读文字和它表达的意思。
不要编造看不清的内容；纯文字表情包就如实说明文字。`
)

func (p *Pipeline) captionPrompt(isSticker bool) string {
	if custom := strings.TrimSpace(p.cfg.Caption.Prompt); custom != "" {
		if isSticker {
			return custom + "\n\n这次要转述的是 QQ 聊天表情包（贴纸/梗图），不是普通照片。请在转述中先给它定性，再给出3到5个简短标签，然后描述画面和文字。"
		}
		return custom + "\n\n这次要转述的是普通聊天图片，不是表情包。"
	}
	if isSticker {
		return defaultStickerCaptionPrompt
	}
	return defaultImageCaptionPrompt
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// refreshURL asks OneBot for the source message again; SnowLuma refreshes
// expired QQ media URLs in its get_msg implementation.
func (p *Pipeline) refreshURL(ctx context.Context, a *model.ImageAsset) (string, bool) {
	if p.fetcher == nil || a.SourceMessageID == 0 {
		return "", false
	}
	msg, err := p.store.GetMessage(ctx, a.SourceMessageID)
	if err != nil || msg == nil || msg.PlatformMessageID == nil {
		return "", false
	}
	raw, err := p.fetcher.GetMessage(ctx, *msg.PlatformMessageID)
	if err != nil {
		return "", false
	}
	var payload struct {
		Message []struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		} `json:"message"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", false
	}
	for _, seg := range payload.Message {
		if seg.Type != "image" {
			continue
		}
		url := dataString(seg.Data, "url")
		if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
			_ = p.store.SetImageSourceURL(ctx, a.ID, url)
			return url, true
		}
	}
	return "", false
}

func dataString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	switch v := m[key].(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	default:
		return ""
	}
}
