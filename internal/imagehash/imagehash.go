// Package imagehash implements the two perceptual hashes Mebot uses for image
// deduplication: a 64-bit DCT pHash and a 64-bit dHash.
package imagehash

import (
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"math/bits"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// Hash is the pair of perceptual hashes for one image.
type Hash struct {
	PHash uint64
	DHash uint64
}

// Decode decodes an image and computes both hashes. The caller is responsible
// for bounding the input size before calling Decode.
func Decode(r io.Reader) (Hash, image.Config, error) {
	img, _, err := image.Decode(r)
	if err != nil {
		return Hash{}, image.Config{}, fmt.Errorf("decode image: %w", err)
	}
	b := img.Bounds()
	h, err := Compute(img)
	if err != nil {
		return Hash{}, image.Config{}, err
	}
	return h, image.Config{ColorModel: img.ColorModel(), Width: b.Dx(), Height: b.Dy()}, nil
}

// Compute calculates pHash and dHash from an already decoded image.
func Compute(img image.Image) (Hash, error) {
	gray32, err := grayscale(img, 32, 32)
	if err != nil {
		return Hash{}, err
	}
	gray9x8, err := grayscale(img, 9, 8)
	if err != nil {
		return Hash{}, err
	}
	return Hash{
		PHash: pHash(gray32, 32),
		DHash: dHash(gray9x8, 9, 8),
	}, nil
}

func grayscale(img image.Image, w, h int) (*image.Gray, error) {
	if img == nil {
		return nil, fmt.Errorf("nil image")
	}
	src := image.NewGray(img.Bounds())
	draw.Draw(src, src.Bounds(), img, img.Bounds().Min, draw.Src)
	dst := image.NewGray(image.Rect(0, 0, w, h))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	return dst, nil
}

// pHash takes the 8x8 lowest-frequency DCT coefficients (excluding DC), uses
// their median as the threshold and emits one bit per coefficient.
func pHash(img *image.Gray, n int) uint64 {
	pix := make([]float64, n*n)
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			pix[y*n+x] = float64(img.Pix[y*img.Stride+x])
		}
	}
	cos := make([][]float64, 8)
	for u := 0; u < 8; u++ {
		cos[u] = make([]float64, n)
		for x := 0; x < n; x++ {
			cos[u][x] = math.Cos(float64((2*x+1)*u) * math.Pi / (2 * float64(n)))
		}
	}
	coeffs := make([]float64, 0, 63)
	for u := 0; u < 8; u++ {
		for v := 0; v < 8; v++ {
			if u == 0 && v == 0 {
				continue
			}
			var sum float64
			for y := 0; y < n; y++ {
				for x := 0; x < n; x++ {
					sum += pix[y*n+x] * cos[u][x] * cos[v][y]
				}
			}
			coeffs = append(coeffs, sum)
		}
	}
	median := medianOf(coeffs)
	var hash uint64
	for i, c := range coeffs {
		if c > median {
			hash |= 1 << uint(i)
		}
	}
	return hash
}

func medianOf(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := append([]float64(nil), values...)
	// Small n: insertion sort avoids another dependency.
	for i := 1; i < len(cp); i++ {
		for j := i; j > 0 && cp[j] < cp[j-1]; j-- {
			cp[j], cp[j-1] = cp[j-1], cp[j]
		}
	}
	mid := len(cp) / 2
	if len(cp)%2 == 0 {
		return (cp[mid-1] + cp[mid]) / 2
	}
	return cp[mid]
}

// dHash compares horizontally adjacent pixels in a 9x8 grayscale image.
func dHash(img *image.Gray, w, h int) uint64 {
	var hash uint64
	var bit uint
	for y := 0; y < h; y++ {
		for x := 0; x < w-1; x++ {
			if img.Pix[y*img.Stride+x] > img.Pix[y*img.Stride+x+1] {
				hash |= 1 << bit
			}
			bit++
		}
	}
	return hash
}

// Distance returns the Hamming distance between two 64-bit hashes.
func Distance(a, b uint64) int { return bits.OnesCount64(a ^ b) }

// ColorModel helper kept for API completeness when callers want to reject
// unsupported images before decoding.
func IsSupportedModel(m color.Model) bool {
	switch m {
	case color.GrayModel, color.Gray16Model, color.RGBAModel, color.NRGBAModel,
		color.RGBA64Model, color.NRGBA64Model, color.CMYKModel, color.YCbCrModel:
		return true
	}
	return false
}
