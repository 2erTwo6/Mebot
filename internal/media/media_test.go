package media

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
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
	conv, _ := st.EnsureGroupConversation(ctx, s.ID, "g")

	mk := func(id, url string) {
		msg := &model.Message{SessionID: s.ID, ConversationID: conv.ID, Role: "user",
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
	conv, _ := st.EnsureGroupConversation(ctx, s.ID, "g")
	msg := &model.Message{SessionID: s.ID, ConversationID: conv.ID, Role: "user", Parts: []model.Part{{Type: model.PartImage, ImageID: "x"}}}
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
