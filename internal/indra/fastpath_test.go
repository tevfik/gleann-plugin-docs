package indra

import (
	"image"
	"image/color"
	"math/rand"
	"testing"
)

// warpRef is warp before the fast path and the row split (gleann-plugin-docs 1.8.0), kept to prove the new one gives
// the same bytes.
func (g *Gray) warpRef(m [6]float64, border int) *Gray {
	im := invertAffine(m)
	out := &Gray{W: g.W, H: g.H, Pix: make([]uint8, g.W*g.H)}
	at := func(x, y int) int32 {
		if x < 0 || y < 0 || x >= g.W || y >= g.H {
			if border >= 0 {
				return int32(border)
			}
			x, y = min(max(x, 0), g.W-1), min(max(y, 0), g.H-1)
		}
		return int32(g.Pix[y*g.W+x])
	}
	const scale = 1 << warpABBits
	const roundDelta = scale / warpTab / 2
	adelta := make([]int, g.W)
	bdelta := make([]int, g.W)
	for x := range adelta {
		adelta[x] = roundEven(im[0] * float64(x) * scale)
		bdelta[x] = roundEven(im[3] * float64(x) * scale)
	}
	for y := 0; y < g.H; y++ {
		x0 := roundEven((im[1]*float64(y)+im[2])*scale) + roundDelta
		y0 := roundEven((im[4]*float64(y)+im[5])*scale) + roundDelta
		for x := 0; x < g.W; x++ {
			fx := (x0 + adelta[x]) >> (warpABBits - warpBits)
			fy := (y0 + bdelta[x]) >> (warpABBits - warpBits)
			ix, iy := fx>>warpBits, fy>>warpBits
			ax, ay := int32(fx&(warpTab-1)), int32(fy&(warpTab-1))
			s := at(ix, iy)*((warpTab-ax)*(warpTab-ay)*32) +
				at(ix+1, iy)*(ax*(warpTab-ay)*32) +
				at(ix, iy+1)*((warpTab-ax)*ay*32) +
				at(ix+1, iy+1)*(ax*ay*32)
			v := (s + 1<<14) >> 15
			out.Pix[y*g.W+x] = uint8(min(max(v, 0), 255))
		}
	}
	return out
}

func randGray(r *rand.Rand, w, h int) *Gray {
	g := &Gray{W: w, H: h, Pix: make([]uint8, w*h)}
	r.Read(g.Pix)
	return g
}

func TestWarpSameBytesAsBefore(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	// small (one goroutine) and page-sized (rows split) images, both borders, small and large angles
	for _, sz := range [][2]int{{150, 212}, {800, 566}, {1240, 1754}} {
		g := randGray(r, sz[0], sz[1])
		for _, a := range []float64{0, 0.4, -1.2, 2.4, -5.4, 30, 45} {
			for _, border := range []int{0, -1} {
				m := rotationMatrix(float64(g.W)/2, float64(g.H)/2, a)
				got, want := g.warp(m, border), g.warpRef(m, border)
				for i := range want.Pix {
					if got.Pix[i] != want.Pix[i] {
						t.Fatalf("%dx%d angle %v border %d: pixel %d = %d, want %d", g.W, g.H, a, border, i, got.Pix[i], want.Pix[i])
					}
				}
			}
		}
	}
}

func fromImageRef(img image.Image) *Gray {
	b := img.Bounds()
	g := &Gray{W: b.Dx(), H: b.Dy(), Pix: make([]uint8, b.Dx()*b.Dy())}
	for y := 0; y < g.H; y++ {
		for x := 0; x < g.W; x++ {
			g.Pix[y*g.W+x] = color.GrayModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.Gray).Y
		}
	}
	return g
}

func TestFromImageFastPathsSameAsGrayModel(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	rgba := image.NewRGBA(image.Rect(0, 0, 1240, 1754))
	r.Read(rgba.Pix)
	for i := 3; i < len(rgba.Pix); i += 4 {
		rgba.Pix[i] = 255
	}
	nrgba := &image.NRGBA{Pix: append([]uint8(nil), rgba.Pix...), Stride: rgba.Stride, Rect: rgba.Rect}
	sub := rgba.SubImage(image.Rect(17, 33, 900, 1001)) // an offset view
	half := &image.NRGBA{Pix: append([]uint8(nil), rgba.Pix...), Stride: rgba.Stride, Rect: rgba.Rect}
	half.Pix[3] = 128 // not opaque: generic path
	for name, img := range map[string]image.Image{"rgba": rgba, "nrgba": nrgba, "sub": sub, "nrgba-alpha": half} {
		got, want := FromImage(img), fromImageRef(img)
		if got.W != want.W || got.H != want.H {
			t.Fatalf("%s: size %dx%d, want %dx%d", name, got.W, got.H, want.W, want.H)
		}
		for i := range want.Pix {
			if got.Pix[i] != want.Pix[i] {
				t.Fatalf("%s: pixel %d = %d, want %d", name, i, got.Pix[i], want.Pix[i])
			}
		}
	}
}

func BenchmarkFromImageRGBA(b *testing.B) {
	img := image.NewRGBA(image.Rect(0, 0, 1240, 1754))
	rand.New(rand.NewSource(3)).Read(img.Pix)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		FromImage(img)
	}
}

func BenchmarkFromImageRef(b *testing.B) {
	img := image.NewRGBA(image.Rect(0, 0, 1240, 1754))
	rand.New(rand.NewSource(3)).Read(img.Pix)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		fromImageRef(img)
	}
}
