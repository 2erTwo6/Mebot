package imagehash

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"testing"
)

func makeImage(seed int64, w, h int) image.Image {
	r := rand.New(rand.NewSource(seed))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			// A deterministic mix of gradients and blobs so JPEG changes are
			// small but distinct seeds are far apart.
			v := uint8((x*3 + y*5 + int(seed*17)) % 256)
			if (x-w/2)*(x-w/2)+(y-h/2)*(y-h/2) < w*h/8 {
				v = 240
			}
			if r.Intn(20) == 0 {
				v = uint8(r.Intn(256))
			}
			img.Set(x, y, color.RGBA{R: v, G: uint8((int(v) + 40) % 256), B: uint8((int(v) + 80) % 256), A: 255})
		}
	}
	return img
}

func TestIdenticalAndNearDuplicate(t *testing.T) {
	img := makeImage(1, 128, 128)
	h1, err := Compute(img)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := Compute(img)
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Fatalf("identical images differ: %#v %#v", h1, h2)
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	decoded, _, err := image.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, decoded, &jpeg.Options{Quality: 60}); err != nil {
		t.Fatal(err)
	}
	h3, _, err := Decode(bytes.NewReader(jpg.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if d := Distance(h1.PHash, h3.PHash); d > 10 {
		t.Fatalf("pHash near-duplicate distance too large: %d", d)
	}
	if d := Distance(h1.DHash, h3.DHash); d > 12 {
		t.Fatalf("dHash near-duplicate distance too large: %d", d)
	}
}

func TestDistinctImages(t *testing.T) {
	h1, err := Compute(makeImage(1, 128, 128))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := Compute(makeImage(999, 128, 128))
	if err != nil {
		t.Fatal(err)
	}
	if Distance(h1.PHash, h2.PHash) < 8 && Distance(h1.DHash, h2.DHash) < 8 {
		t.Fatalf("distinct images considered close: %#v %#v", h1, h2)
	}
}

func TestDecodeFormats(t *testing.T) {
	img := makeImage(5, 32, 32)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	h, cfg, err := Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != 32 || cfg.Height != 32 {
		t.Fatalf("cfg = %#v", cfg)
	}
	if h.PHash == 0 && h.DHash == 0 {
		t.Fatal("both hashes zero")
	}
}
