package media

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/store"
)

func testImage() image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 96, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 96; x++ {
			v := uint8((x*2 + y*3) % 256)
			if (x-48)*(x-48)+(y-48)*(y-48) < 800 {
				v = 250
			}
			img.Set(x, y, color.RGBA{R: v, G: uint8((int(v) + 30) % 256), B: 80, A: 255})
		}
	}
	return img
}

func TestPipelineDeduplicatesNearImages(t *testing.T) {
	var pngBuf, jpgBuf bytes.Buffer
	if err := png.Encode(&pngBuf, testImage()); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&jpgBuf, testImage(), &jpeg.Options{Quality: 55}); err != nil {
		t.Fatal(err)
	}
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBuf.Bytes())
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpgBuf.Bytes())
	}))
	defer imgSrv.Close()

	var vlmCalls atomic.Int32
	vlmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vlmCalls.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"一只测试图片"},"finish_reason":"stop"}]}`))
	}))
	defer vlmSrv.Close()

	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 1, "g")

	mk := func(id, url string) {
		msg := &model.Message{SessionID: s.ID, Role: "user",
			Parts: []model.Part{{Type: model.PartImage, ImageID: id}}}
		if _, _, err := st.InsertMessageWithImages(ctx, msg, []model.ImageAsset{{ID: id, SourceURL: url}}); err != nil {
			t.Fatal(err)
		}
	}
	mk("img-a", imgSrv.URL+"/a.png")
	mk("img-b", imgSrv.URL+"/b.jpg")

	cfg := config.ImageConfig{
		MaxBytes:        5 << 20,
		DownloadTimeout: config.Duration(5 * time.Second),
		Caption: config.CaptionConfig{
			Enabled: true, Concurrency: 1, Retries: 0, VisionMaxEdge: 64,
			Prompt: "describe",
		},
		Dedup: config.DedupConfig{PHashDistance: 10, DHashDistance: 12, Window: config.Duration(time.Hour), Candidates: 100},
	}
	client := llm.New(config.Endpoint{BaseURL: vlmSrv.URL, Model: "vlm", Timeout: config.Duration(5 * time.Second)}, nil)
	p := New(st, cfg, t.TempDir(), client, nil)
	p.Start(ctx)
	defer p.Close()
	p.EnqueueDownload("img-a")
	p.EnqueueDownload("img-b")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a, _ := st.GetImage(ctx, "img-a")
		b, _ := st.GetImage(ctx, "img-b")
		if a != nil && b != nil &&
			(a.Status == model.ImageDone || a.Status == model.ImageDuplicate) &&
			(b.Status == model.ImageDone || b.Status == model.ImageDuplicate) {
			if vlmCalls.Load() != 1 {
				t.Fatalf("vlm calls = %d, want 1 (a=%s b=%s)", vlmCalls.Load(), a.Status, b.Status)
			}
			var done, dup *model.ImageAsset
			if a.Status == model.ImageDone {
				done, dup = a, b
			} else {
				done, dup = b, a
			}
			if done.Caption != "一只测试图片" {
				t.Fatalf("caption = %q", done.Caption)
			}
			if dup.Status != model.ImageDuplicate || dup.CanonicalID != done.ID {
				t.Fatalf("dup = %#v", dup)
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	a, _ := st.GetImage(ctx, "img-a")
	b, _ := st.GetImage(ctx, "img-b")
	t.Fatalf("timeout: a=%#v b=%#v calls=%d", a, b, vlmCalls.Load())
}

func TestPipelineCaptionFallbackWhenDisabled(t *testing.T) {
	var buf bytes.Buffer
	_ = png.Encode(&buf, testImage())
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(buf.Bytes())
	}))
	defer imgSrv.Close()
	st, _ := store.Open(t.TempDir() + "/t.db")
	defer st.Close()
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	msg := &model.Message{SessionID: s.ID, Role: "user", Parts: []model.Part{{Type: model.PartImage, ImageID: "x"}}}
	_, _, _ = st.InsertMessageWithImages(ctx, msg, []model.ImageAsset{{ID: "x", SourceURL: imgSrv.URL + "/x.png"}})
	cfg := config.ImageConfig{MaxBytes: 1 << 20, Caption: config.CaptionConfig{Enabled: false}, Dedup: config.DedupConfig{PHashDistance: 6, DHashDistance: 8}}
	p := New(st, cfg, t.TempDir(), nil, nil)
	p.Start(ctx)
	defer p.Close()
	p.EnqueueDownload("x")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		a, _ := st.GetImage(ctx, "x")
		if a != nil && a.Status == model.ImageDone {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	a, _ := st.GetImage(ctx, "x")
	t.Fatalf("image = %#v", a)
}

var _ = json.Marshal

func TestPipelineCaptionsGroupImagesOnly(t *testing.T) {
	groupBuf := &bytes.Buffer{}
	if err := png.Encode(groupBuf, testImage()); err != nil {
		t.Fatal(err)
	}
	other := image.NewRGBA(image.Rect(0, 0, 96, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 96; x++ {
			other.Set(x, y, color.RGBA{R: uint8(x * 2), G: 20, B: uint8(255 - y*2), A: 255})
		}
	}
	privateBuf := &bytes.Buffer{}
	if err := png.Encode(privateBuf, other); err != nil {
		t.Fatal(err)
	}
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		if r.URL.Path == "/group.png" {
			_, _ = w.Write(groupBuf.Bytes())
			return
		}
		_, _ = w.Write(privateBuf.Bytes())
	}))
	defer imgSrv.Close()

	var vlmCalls atomic.Int32
	vlmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vlmCalls.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"群聊图片转述"},"finish_reason":"stop"}]}`))
	}))
	defer vlmSrv.Close()

	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	group, _ := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	private, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	insert := func(sessionID, id, url string) {
		msg := &model.Message{SessionID: sessionID, Role: "user",
			Parts: []model.Part{{Type: model.PartImage, ImageID: id}}}
		if _, _, err := st.InsertMessageWithImages(ctx, msg, []model.ImageAsset{{ID: id, SourceURL: url}}); err != nil {
			t.Fatal(err)
		}
	}
	insert(group.ID, "gimg", imgSrv.URL+"/group.png")
	insert(private.ID, "pimg", imgSrv.URL+"/private.png")

	cfg := config.ImageConfig{
		MaxBytes:        5 << 20,
		DownloadTimeout: config.Duration(5 * time.Second),
		Caption: config.CaptionConfig{
			Enabled: true, Concurrency: 1, Retries: 0, VisionMaxEdge: 64, Prompt: "describe",
		},
		Dedup: config.DedupConfig{PHashDistance: 0, DHashDistance: 0, Window: config.Duration(time.Hour), Candidates: 100},
	}
	client := llm.New(config.Endpoint{BaseURL: vlmSrv.URL, Model: "vlm", Timeout: config.Duration(5 * time.Second)}, nil)
	p := New(st, cfg, t.TempDir(), client, nil)
	p.Start(ctx)
	defer p.Close()
	p.EnqueueDownload("gimg")
	p.EnqueueDownload("pimg")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		g, _ := st.GetImage(ctx, "gimg")
		priv, _ := st.GetImage(ctx, "pimg")
		if g != nil && priv != nil && g.Status == model.ImageDone && g.Caption == "群聊图片转述" &&
			priv.Status == model.ImageDone && priv.Caption == "" {
			if got := vlmCalls.Load(); got != 1 {
				t.Fatalf("vlm calls = %d, want 1", got)
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	g, _ := st.GetImage(ctx, "gimg")
	priv, _ := st.GetImage(ctx, "pimg")
	t.Fatalf("timeout: group=%#v private=%#v calls=%d", g, priv, vlmCalls.Load())
}

func TestGroupDuplicateOfPrivateImageGetsCaption(t *testing.T) {
	buf := &bytes.Buffer{}
	if err := png.Encode(buf, testImage()); err != nil {
		t.Fatal(err)
	}
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(buf.Bytes())
	}))
	defer imgSrv.Close()
	var vlmCalls atomic.Int32
	vlmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vlmCalls.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"补转述"},"finish_reason":"stop"}]}`))
	}))
	defer vlmSrv.Close()

	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	group, _ := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	private, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	insert := func(sessionID, id string) {
		msg := &model.Message{SessionID: sessionID, Role: "user",
			Parts: []model.Part{{Type: model.PartImage, ImageID: id}}}
		if _, _, err := st.InsertMessageWithImages(ctx, msg, []model.ImageAsset{{ID: id, SourceURL: imgSrv.URL + "/x.png"}}); err != nil {
			t.Fatal(err)
		}
	}
	insert(private.ID, "pimg")

	cfg := config.ImageConfig{
		MaxBytes:        5 << 20,
		DownloadTimeout: config.Duration(5 * time.Second),
		Caption: config.CaptionConfig{
			Enabled: true, Concurrency: 1, Retries: 0, VisionMaxEdge: 64, Prompt: "describe",
		},
		Dedup: config.DedupConfig{PHashDistance: 6, DHashDistance: 8, Window: config.Duration(time.Hour), Candidates: 100},
	}
	client := llm.New(config.Endpoint{BaseURL: vlmSrv.URL, Model: "vlm", Timeout: config.Duration(5 * time.Second)}, nil)
	p := New(st, cfg, t.TempDir(), client, nil)
	p.Start(ctx)
	defer p.Close()
	p.EnqueueDownload("pimg")

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		priv, _ := st.GetImage(ctx, "pimg")
		if priv != nil && priv.Status == model.ImageDone && priv.Caption == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	insert(group.ID, "gimg")
	p.EnqueueDownload("gimg")
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		priv, _ := st.GetImage(ctx, "pimg")
		g, _ := st.GetImage(ctx, "gimg")
		if priv != nil && priv.Caption == "补转述" && g != nil &&
			g.Status == model.ImageDuplicate && g.CanonicalID == "pimg" {
			if got := vlmCalls.Load(); got != 1 {
				t.Fatalf("vlm calls = %d, want 1", got)
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	priv, _ := st.GetImage(ctx, "pimg")
	g, _ := st.GetImage(ctx, "gimg")
	t.Fatalf("timeout: private=%#v group=%#v calls=%d", priv, g, vlmCalls.Load())
}

func TestCaptionPromptDistinguishesSticker(t *testing.T) {
	p := &Pipeline{cfg: config.ImageConfig{Caption: config.CaptionConfig{}}}

	imagePrompt := p.captionPrompt(false)
	if !strings.Contains(imagePrompt, "普通聊天图片") || !strings.Contains(imagePrompt, "不是表情包") {
		t.Fatalf("image prompt = %q", imagePrompt)
	}
	if strings.Contains(imagePrompt, "标签：") {
		t.Fatalf("image prompt asks for sticker tags: %q", imagePrompt)
	}

	stickerPrompt := p.captionPrompt(true)
	for _, want := range []string{"表情包", "定性：", "标签：", "3到5个"} {
		if !strings.Contains(stickerPrompt, want) {
			t.Fatalf("sticker prompt missing %q: %q", want, stickerPrompt)
		}
	}

	p.cfg.Caption.Prompt = "自定义转述要求"
	if got := p.captionPrompt(false); !strings.Contains(got, "自定义转述要求") || !strings.Contains(got, "不是表情包") {
		t.Fatalf("custom image prompt = %q", got)
	}
	if got := p.captionPrompt(true); !strings.Contains(got, "自定义转述要求") || !strings.Contains(got, "标签") {
		t.Fatalf("custom sticker prompt = %q", got)
	}
}

func TestPipelineStickerCaptionUsesStickerPrompt(t *testing.T) {
	buf := &bytes.Buffer{}
	if err := png.Encode(buf, testImage()); err != nil {
		t.Fatal(err)
	}
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(buf.Bytes())
	}))
	defer imgSrv.Close()

	prompts := make(chan string, 1)
	vlmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		select {
		case prompts <- string(body):
		default:
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"定性：卖萌。标签：猫、无语、可爱。画面：一只猫盯着镜头。"},"finish_reason":"stop"}]}`))
	}))
	defer vlmSrv.Close()

	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	msg := &model.Message{SessionID: s.ID, Role: "user",
		Parts: []model.Part{{Type: model.PartImage, ImageID: "s1"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, []model.ImageAsset{
		{ID: "s1", SourceURL: imgSrv.URL + "/s.png", IsSticker: true},
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.ImageConfig{
		MaxBytes:        5 << 20,
		DownloadTimeout: config.Duration(5 * time.Second),
		Caption: config.CaptionConfig{
			Enabled: true, Concurrency: 1, Retries: 0, VisionMaxEdge: 64,
		},
		Dedup: config.DedupConfig{PHashDistance: 10, DHashDistance: 12, Window: config.Duration(time.Hour), Candidates: 100},
	}
	client := llm.New(config.Endpoint{BaseURL: vlmSrv.URL, Model: "vlm", Timeout: config.Duration(5 * time.Second)}, nil)
	p := New(st, cfg, t.TempDir(), client, nil)
	p.Start(ctx)
	defer p.Close()
	p.EnqueueDownload("s1")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a, _ := st.GetImage(ctx, "s1")
		if a != nil && a.Status == model.ImageDone {
			if a.Caption == "" {
				t.Fatalf("caption empty: %#v", a)
			}
			select {
			case body := <-prompts:
				for _, want := range []string{"表情包", "定性", "标签"} {
					if !strings.Contains(body, want) {
						t.Fatalf("vlm prompt missing %q: %s", want, body)
					}
				}
				return
			default:
				t.Fatalf("vlm request was not captured: %#v", a)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	a, _ := st.GetImage(ctx, "s1")
	t.Fatalf("timeout: %#v", a)
}
