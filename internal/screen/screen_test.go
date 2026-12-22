package screen

import "testing"

// bgra builds a w x h BGRA frame filled by fn(x,y) -> (r,g,b).
func bgra(w, h int, fn func(x, y int) (uint8, uint8, uint8)) []byte {
	bits := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b := fn(x, y)
			i := (y*w + x) * 4
			bits[i+0], bits[i+1], bits[i+2], bits[i+3] = b, g, r, 255
		}
	}
	return bits
}

func TestFastDefaults(t *testing.T) {
	if DefaultMaxWidth != 1280 || DefaultQuality >= 70 {
		t.Fatalf("fast defaults = %d/q%d, want 1280/lower quality",
			DefaultMaxWidth, DefaultQuality)
	}
	if s, err := NormalizeSpeed(""); err != nil || s != "fast" {
		t.Fatalf("default speed = %q %v, want fast", s, err)
	}
	if s, err := NormalizeSpeed("natural"); err != nil || s != "natural" {
		t.Fatalf("natural speed = %q %v", s, err)
	}
	if _, err := NormalizeSpeed("warp"); err == nil {
		t.Fatal("invalid speed accepted")
	}
}

func TestRegionCrop(t *testing.T) {
	bits := bgra(100, 80, func(x, y int) (uint8, uint8, uint8) {
		return uint8(x), uint8(y), 7
	})
	region, ok := ClampRegion(Region{X: 10, Y: 20, W: 30, H: 40}, 100, 80)
	if !ok || region != (Region{10, 20, 30, 40}) {
		t.Fatalf("clamp = %+v %v", region, ok)
	}
	img, scale := RenderBGRA(bits, 100, 80, region, 1280)
	if scale != 1 || img.Bounds().Dx() != 30 || img.Bounds().Dy() != 40 {
		t.Fatalf("crop size/scale = %v %.3f", img.Bounds(), scale)
	}
	// Top-left of crop is screen (10,20): r=10,g=20,b=7.
	i := img.PixOffset(0, 0)
	if img.Pix[i] != 10 || img.Pix[i+1] != 20 || img.Pix[i+2] != 7 {
		t.Fatalf("crop pixel = %v", img.Pix[i:i+3])
	}
	// Partially off-screen region clamps; fully off-screen fails.
	region, ok = ClampRegion(Region{X: 90, Y: 70, W: 50, H: 50}, 100, 80)
	if !ok || region != (Region{90, 70, 10, 10}) {
		t.Fatalf("edge clamp = %+v %v", region, ok)
	}
	if _, ok := ClampRegion(Region{X: 200, Y: 0, W: 10, H: 10}, 100, 80); ok {
		t.Fatal("off-screen region accepted")
	}
	if err := ValidateRegion(Region{X: 0, Y: 0, W: 0, H: 10}); err == nil {
		t.Fatal("zero-width region accepted")
	}
	if err := ValidateRegion(Region{}); err != nil {
		t.Fatalf("full-screen region rejected: %v", err)
	}
}

func TestDownscaleGeometry(t *testing.T) {
	outW, outH, scale := OutputSize(1920, 1080, DefaultMaxWidth)
	if outW != 1280 || outH != 720 || scale != 1280.0/1920.0 {
		t.Fatalf("1920->%dx%d scale %.4f", outW, outH, scale)
	}
	outW, outH, scale = OutputSize(800, 600, DefaultMaxWidth)
	if outW != 800 || outH != 600 || scale != 1 {
		t.Fatalf("small frame upscaled: %dx%d %.3f", outW, outH, scale)
	}
}

func TestUnchangedFrameHash(t *testing.T) {
	a := bgra(64, 48, func(x, y int) (uint8, uint8, uint8) { return 10, 20, 30 })
	b := bgra(64, 48, func(x, y int) (uint8, uint8, uint8) { return 10, 20, 30 })
	full := Region{0, 0, 64, 48}
	if FrameHash(a, 64, 48, full) != FrameHash(b, 64, 48, full) {
		t.Fatal("identical frames hashed differently")
	}
	// One pixel changes: hash changes.
	b[0] ^= 0xFF
	if FrameHash(a, 64, 48, full) == FrameHash(b, 64, 48, full) {
		t.Fatal("changed frame kept old hash")
	}
	// Change outside the crop does not change the crop hash.
	crop := Region{10, 10, 20, 20}
	if FrameHash(a, 64, 48, crop) != FrameHash(b, 64, 48, crop) {
		t.Fatal("out-of-crop change altered crop hash")
	}
	// Different geometry hashes differently even with same pixels.
	if FrameHash(a, 64, 48, crop) == FrameHash(a, 64, 48, Region{11, 10, 20, 20}) {
		t.Fatal("different regions hashed identically")
	}
}
