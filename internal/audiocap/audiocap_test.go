package audiocap

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func TestNegotiateExactFirst(t *testing.T) {
	f, err := Negotiate(func(Format) bool { return true })
	if err != nil || f != (Format{16000, 1, 16}) {
		t.Fatal(f, err)
	}
}

// The VM-MEDEV failure: device refuses 16 kHz mono (MCI 282) but
// accepts its native 48 kHz stereo. Negotiation must land there.
func TestNegotiateFallback48kStereo(t *testing.T) {
	f, err := Negotiate(func(c Format) bool {
		return c.Rate == 48000 && c.Channels == 2
	})
	if err != nil || f != (Format{48000, 2, 16}) {
		t.Fatal(f, err)
	}
}

func TestNegotiateNone(t *testing.T) {
	if _, err := Negotiate(func(Format) bool { return false }); err == nil {
		t.Fatal("expected error")
	}
}

func TestDownmixStereo(t *testing.T) {
	out := ToMono16k([]int16{1000, 3000, -2000, 2000}, Format{16000, 2, 16})
	if len(out) != 2 || out[0] != 2000 || out[1] != 0 {
		t.Fatal(out)
	}
}

func TestResample48kTo16k(t *testing.T) {
	// 48000 samples of a ramp -> 16000 out, values preserved at
	// exact 3:1 positions.
	in := make([]int16, 48000)
	for i := range in {
		in[i] = int16(i % 30000)
	}
	out := ToMono16k(in, Format{48000, 1, 16})
	if len(out) != 16000 {
		t.Fatal(len(out))
	}
	if out[0] != 0 || out[1] != 3 || out[100] != 300 {
		t.Fatal(out[:5], out[100])
	}
}

func TestResample441And8k(t *testing.T) {
	out := ToMono16k(make([]int16, 44100), Format{44100, 1, 16})
	if math.Abs(float64(len(out)-16000)) > 2 {
		t.Fatal(len(out))
	}
	out = ToMono16k(make([]int16, 8000), Format{8000, 1, 16})
	if len(out) != 16000 {
		t.Fatal(len(out))
	}
}

func TestConvertBytesAndWAV(t *testing.T) {
	raw := []byte{0x00, 0x40, 0x00, 0xC0} // 16384, -16384 stereo 48k
	samples := ConvertBytes(raw, Format{48000, 2, 16})
	if len(samples) == 0 || samples[0] != 0 {
		t.Fatal(samples)
	}
	wav := WAV([]int16{0, 1000, -1000})
	if !bytes.HasPrefix(wav, []byte("RIFF")) || !bytes.Contains(wav, []byte("WAVEfmt ")) {
		t.Fatal("header")
	}
	if rate := binary.LittleEndian.Uint32(wav[24:]); rate != 16000 {
		t.Fatal(rate)
	}
	if len(wav) != 44+6 {
		t.Fatal(len(wav))
	}
}

func TestEmpty(t *testing.T) {
	if ToMono16k(nil, Format{48000, 2, 16}) != nil {
		t.Fatal("empty")
	}
}
