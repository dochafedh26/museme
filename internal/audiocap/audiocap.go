// Package audiocap: pure-Go audio format negotiation, downmix /
// resample to the 16 kHz mono 16-bit PCM whisper.cpp expects, and
// WAV encoding. Platform capture (Windows waveIn) lives in the
// tray; everything testable without hardware lives here.
//
// Why: the old Windows capture used winmm MCI and demanded the
// device accept exactly 16 kHz mono. Many devices (VM audio,
// headsets) refuse that format (MCI error 282 in VM-MEDEV) even
// though a microphone exists. Now capture negotiates whatever the
// device supports and converts in software.
package audiocap

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
)

// Format is a PCM capture format (16-bit samples only; that is
// what waveIn devices universally support).
type Format struct {
	Rate     int // samples per second per channel
	Channels int // 1 or 2
	Bits     int // always 16
}

// TargetRate is whisper.cpp's expected sample rate.
const TargetRate = 16000

// Candidates in preference order: exact whisper format first,
// then common device-native rates. Stereo variants included
// because some devices refuse mono.
var Candidates = []Format{
	{16000, 1, 16},
	{16000, 2, 16},
	{48000, 1, 16},
	{48000, 2, 16},
	{44100, 1, 16},
	{44100, 2, 16},
	{22050, 1, 16},
	{22050, 2, 16},
	{32000, 1, 16},
	{32000, 2, 16},
	{8000, 1, 16},
	{8000, 2, 16},
}

// Negotiate returns the first candidate the device accepts.
// supported is the platform probe (e.g. waveInOpen with
// WAVE_FORMAT_QUERY). No candidate accepted is an error the
// caller turns into a clear user message.
func Negotiate(supported func(Format) bool) (Format, error) {
	for _, f := range Candidates {
		if supported(f) {
			return f, nil
		}
	}
	return Format{}, fmt.Errorf("microphone supports none of the tried PCM formats (16/22.05/32/44.1/48/8 kHz, mono/stereo, 16-bit)")
}

// ToMono16k converts interleaved 16-bit PCM in format f to mono
// 16 kHz samples: channels are averaged (downmix), then linear-
// interpolation resampling. Linear interpolation is plenty for
// speech recognition input.
func ToMono16k(samples []int16, f Format) []int16 {
	if f.Channels < 1 {
		f.Channels = 1
	}
	frames := len(samples) / f.Channels
	if frames == 0 {
		return nil
	}
	mono := make([]float64, frames)
	for i := 0; i < frames; i++ {
		sum := 0.0
		for ch := 0; ch < f.Channels; ch++ {
			sum += float64(samples[i*f.Channels+ch])
		}
		mono[i] = sum / float64(f.Channels)
	}
	if f.Rate == TargetRate {
		out := make([]int16, frames)
		for i, v := range mono {
			out[i] = clamp16(v)
		}
		return out
	}
	outLen := int(math.Round(float64(frames) * float64(TargetRate) / float64(f.Rate)))
	if outLen < 1 {
		outLen = 1
	}
	out := make([]int16, outLen)
	ratio := float64(f.Rate) / float64(TargetRate)
	for i := 0; i < outLen; i++ {
		pos := float64(i) * ratio
		idx := int(pos)
		if idx >= frames-1 {
			out[i] = clamp16(mono[frames-1])
			continue
		}
		frac := pos - float64(idx)
		out[i] = clamp16(mono[idx]*(1-frac) + mono[idx+1]*frac)
	}
	return out
}

func clamp16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(math.Round(v))
}

// BytesToSamples decodes little-endian PCM16 bytes.
func BytesToSamples(b []byte) []int16 {
	n := len(b) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
	}
	return out
}

// ConvertBytes is raw captured bytes -> mono 16 kHz samples.
func ConvertBytes(b []byte, f Format) []int16 {
	return ToMono16k(BytesToSamples(b), f)
}

// WAV encodes mono 16 kHz 16-bit samples as a WAV file, the
// exact input whisper.cpp wants.
func WAV(samples []int16) []byte {
	var buf bytes.Buffer
	dataLen := len(samples) * 2
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataLen))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16)) // fmt size
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))  // PCM
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))  // mono
	_ = binary.Write(&buf, binary.LittleEndian, uint32(TargetRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(TargetRate*2)) // byte rate
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))            // block align
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))           // bits
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataLen))
	for _, s := range samples {
		_ = binary.Write(&buf, binary.LittleEndian, s)
	}
	return buf.Bytes()
}
