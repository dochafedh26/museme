// Package screen holds the pure helpers behind MuseME's fast
// screen-control screenshots (v1.2): fast defaults, region crop,
// downscale geometry, BGRA->RGBA rendering and unchanged-frame
// detection. The tray captures raw BGRA pixels; everything after
// that is testable here without Win32.
package screen

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
)

// Fast defaults: routine control-loop screenshots are 1280 wide at
// lower JPEG quality. -full (1920/q85) is the explicit opt-in for
// reading small text.
const (
	DefaultMaxWidth = 1280
	DefaultQuality  = 60
	FullMaxWidth    = 1920
	FullQuality     = 85
)

// Region is a crop rectangle in original screen pixels.
type Region struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// ValidateRegion checks a client-supplied region before capture.
// Zero region means full screen and is valid.
func ValidateRegion(r Region) error {
	if r == (Region{}) {
		return nil
	}
	if r.X < 0 || r.Y < 0 || r.X > 16384 || r.Y > 16384 {
		return fmt.Errorf("region origin out of bounds")
	}
	if r.W <= 0 || r.H <= 0 || r.W > 16384 || r.H > 16384 {
		return fmt.Errorf("region size out of bounds")
	}
	return nil
}

// ClampRegion intersects a region with the actual screen. A zero
// region becomes the full screen. ok=false when nothing overlaps.
func ClampRegion(r Region, screenW, screenH int) (Region, bool) {
	if screenW <= 0 || screenH <= 0 {
		return Region{}, false
	}
	if r == (Region{}) {
		return Region{0, 0, screenW, screenH}, true
	}
	x0, y0 := r.X, r.Y
	x1, y1 := r.X+r.W, r.Y+r.H
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > screenW {
		x1 = screenW
	}
	if y1 > screenH {
		y1 = screenH
	}
	if x1 <= x0 || y1 <= y0 {
		return Region{}, false
	}
	return Region{x0, y0, x1 - x0, y1 - y0}, true
}

// OutputSize computes the downscaled image size for a crop of
// w x h at maxWidth, plus scale (image px per screen px).
func OutputSize(w, h, maxWidth int) (outW, outH int, scale float64) {
	if maxWidth <= 0 {
		maxWidth = DefaultMaxWidth
	}
	if w <= maxWidth {
		return w, h, 1.0
	}
	scale = float64(maxWidth) / float64(w)
	outH = int(float64(h)*scale + 0.5)
	if outH < 1 {
		outH = 1
	}
	return maxWidth, outH, scale
}

// FrameHash hashes the exact cropped raw pixels (BGRA rows of the
// region) plus geometry. Identical screens hash identically, so a
// client can pass its previous hash and skip re-receiving /
// re-reading an unchanged frame. Any pixel change changes the hash:
// this is exact detection, not a fuzzy similarity guess.
func FrameHash(bits []byte, screenW, screenH int, region Region) string {
	h := sha256.New()
	fmt.Fprintf(h, "%dx%d+%d+%d\n", region.W, region.H, region.X, region.Y)
	for y := region.Y; y < region.Y+region.H && y < screenH; y++ {
		start := (y*screenW + region.X) * 4
		end := start + region.W*4
		if start < 0 || end > len(bits) {
			break
		}
		h.Write(bits[start:end])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// RenderBGRA crops and downscales raw BGRA screen pixels into an
// RGBA image ready for JPEG encoding (nearest neighbour: fast, and
// screenshots are for reading layout, not photography).
func RenderBGRA(bits []byte, screenW, screenH int, region Region, maxWidth int) (*image.RGBA, float64) {
	outW, outH, scale := OutputSize(region.W, region.H, maxWidth)
	img := image.NewRGBA(image.Rect(0, 0, outW, outH))
	for y := 0; y < outH; y++ {
		sy := region.Y + int(float64(y)/scale)
		if sy >= region.Y+region.H {
			sy = region.Y + region.H - 1
		}
		if sy >= screenH {
			sy = screenH - 1
		}
		for x := 0; x < outW; x++ {
			sx := region.X + int(float64(x)/scale)
			if sx >= region.X+region.W {
				sx = region.X + region.W - 1
			}
			if sx >= screenW {
				sx = screenW - 1
			}
			src := (sy*screenW + sx) * 4
			if src+3 >= len(bits) {
				continue
			}
			dst := img.PixOffset(x, y)
			img.Pix[dst+0] = bits[src+2] // R (source BGRA)
			img.Pix[dst+1] = bits[src+1] // G
			img.Pix[dst+2] = bits[src+0] // B
			img.Pix[dst+3] = 255
		}
	}
	return img, scale
}

// NormalizeSpeed folds the input speed flag: fast is the default
// for work; natural (human-like eased motion) is the demo option,
// only when explicitly requested.
func NormalizeSpeed(speed string) (string, error) {
	switch speed {
	case "", "fast":
		return "fast", nil
	case "natural":
		return "natural", nil
	default:
		return "", fmt.Errorf("invalid speed %q (fast|natural)", speed)
	}
}
