//go:build windows

// Robust microphone capture via winmm waveIn, replacing the old
// MCI ("open new type waveaudio" + set 16 kHz mono) path. MCI
// demanded the device accept exactly 16 kHz mono and failed with
// error 282 on VM audio even when a mic existed, leaving the
// speaking state stuck. waveIn lets us enumerate devices, probe
// formats with WAVE_FORMAT_QUERY, capture at the device-native
// rate/channels, and convert to 16 kHz mono in software
// (internal/audiocap) for whisper.
package main

import (
	"fmt"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"museme/internal/audiocap"
)

var (
	procWaveInGetNumDevs   = winmm.NewProc("waveInGetNumDevs")
	procWaveInGetDevCapsW  = winmm.NewProc("waveInGetDevCapsW")
	procWaveInOpen         = winmm.NewProc("waveInOpen")
	procWaveInPrepareHdr   = winmm.NewProc("waveInPrepareHeader")
	procWaveInUnprepareHdr = winmm.NewProc("waveInUnprepareHeader")
	procWaveInAddBuffer    = winmm.NewProc("waveInAddBuffer")
	procWaveInStart        = winmm.NewProc("waveInStart")
	procWaveInStop         = winmm.NewProc("waveInStop")
	procWaveInReset        = winmm.NewProc("waveInReset")
	procWaveInClose        = winmm.NewProc("waveInClose")
	procWaveInGetErrorText = winmm.NewProc("waveInGetErrorTextW")
)

const (
	waveMapper       = 0xFFFFFFFF
	waveFormatPCM    = 1
	waveFormatQuery  = 0x0001
	callbackNull     = 0
	whdrDone         = 0x00000001
	mmNoError        = 0
	mmErrNoDriver    = 6
	wavErrBadFormat  = 32
	captureBufCount  = 6
	captureBufMillis = 250
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	CbSize         uint16
}

func toWaveFormat(f audiocap.Format) waveFormatEx {
	block := uint16(f.Channels * f.Bits / 8)
	return waveFormatEx{
		FormatTag:      waveFormatPCM,
		Channels:       uint16(f.Channels),
		SamplesPerSec:  uint32(f.Rate),
		AvgBytesPerSec: uint32(f.Rate) * uint32(block),
		BlockAlign:     block,
		BitsPerSample:  uint16(f.Bits),
	}
}

type waveInCaps struct {
	Mid           uint16
	Pid           uint16
	DriverVersion uint32
	Pname         [32]uint16
	Formats       uint32
	Channels      uint16
	Reserved1     uint16
}

type waveHdr struct {
	Data          *byte
	BufferLength  uint32
	BytesRecorded uint32
	User          uintptr
	Flags         uint32
	Loops         uint32
	Next          *waveHdr
	Reserved      uintptr
}

func waveErrText(code uintptr) string {
	buf := make([]uint16, 256)
	ret, _, _ := procWaveInGetErrorText.Call(code,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if ret != mmNoError {
		return fmt.Sprintf("waveIn error %d", code)
	}
	return strings.TrimSpace(syscall.UTF16ToString(buf)) +
		fmt.Sprintf(" (%d)", code)
}

// micDevice is one enumerated capture device.
type micDevice struct {
	id   uint32
	name string
}

func enumerateMics() []micDevice {
	n, _, _ := procWaveInGetNumDevs.Call()
	devs := make([]micDevice, 0, n)
	for i := uintptr(0); i < n; i++ {
		var caps waveInCaps
		ret, _, _ := procWaveInGetDevCapsW.Call(i,
			uintptr(unsafe.Pointer(&caps)), unsafe.Sizeof(caps))
		name := fmt.Sprintf("microphone %d", i)
		if ret == mmNoError {
			if s := strings.TrimSpace(syscall.UTF16ToString(caps.Pname[:])); s != "" {
				name = s
			}
		}
		devs = append(devs, micDevice{id: uint32(i), name: name})
	}
	return devs
}

// probeFormat asks the driver if it accepts f without opening.
func probeFormat(device uint32, f audiocap.Format) bool {
	wf := toWaveFormat(f)
	ret, _, _ := procWaveInOpen.Call(0, uintptr(device),
		uintptr(unsafe.Pointer(&wf)), 0, 0, waveFormatQuery)
	return ret == mmNoError
}

// micCapture is a running waveIn recording. Raw PCM accumulates
// in memory (max ~10 s push-to-talk); Snapshot/Stop convert to
// 16 kHz mono samples for whisper.
type micCapture struct {
	handle  uintptr
	format  audiocap.Format
	device  string
	buffers []*captureBuffer
	mu      sync.Mutex
	raw     []byte
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
}

type captureBuffer struct {
	data []byte
	hdr  waveHdr
}

// startMicCapture enumerates devices, negotiates a format the
// device actually accepts (WAVE_MAPPER first, then each device),
// and starts recording. Errors distinguish "no microphone
// device at all" (VM without passthrough) from format/driver
// failures, so the balloon can tell the user the real fix.
func startMicCapture() (*micCapture, error) {
	devs := enumerateMics()
	if len(devs) == 0 {
		return nil, fmt.Errorf("no microphone device found — " +
			"Windows sees no capture device (in a VM, enable " +
			"microphone passthrough / audio input, or plug in a mic)")
	}
	// Try default mapper first, then every enumerated device.
	type attempt struct {
		id   uint32
		name string
	}
	attempts := []attempt{{waveMapper, "default microphone"}}
	for _, d := range devs {
		attempts = append(attempts, attempt{d.id, d.name})
	}
	var lastErr error
	for _, a := range attempts {
		format, err := audiocap.Negotiate(func(f audiocap.Format) bool {
			return probeFormat(a.id, f)
		})
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", a.name, err)
			continue
		}
		cap, err := openCapture(a.id, a.name, format)
		if err == nil {
			return cap, nil
		}
		lastErr = err
	}
	names := make([]string, len(devs))
	for i, d := range devs {
		names[i] = d.name
	}
	return nil, fmt.Errorf("microphone capture failed on %s: %v",
		strings.Join(names, ", "), lastErr)
}

func openCapture(device uint32, name string, format audiocap.Format) (*micCapture, error) {
	wf := toWaveFormat(format)
	var handle uintptr
	ret, _, _ := procWaveInOpen.Call(
		uintptr(unsafe.Pointer(&handle)), uintptr(device),
		uintptr(unsafe.Pointer(&wf)), 0, 0, callbackNull)
	if ret != mmNoError {
		return nil, fmt.Errorf("%s: open %d Hz/%dch failed: %s",
			name, format.Rate, format.Channels, waveErrText(ret))
	}
	c := &micCapture{
		handle: handle, format: format, device: name,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	bufBytes := format.Rate * format.Channels * 2 * captureBufMillis / 1000
	// Align to block boundary.
	block := format.Channels * 2
	bufBytes = (bufBytes / block) * block
	for i := 0; i < captureBufCount; i++ {
		b := &captureBuffer{data: make([]byte, bufBytes)}
		b.hdr.Data = &b.data[0]
		b.hdr.BufferLength = uint32(bufBytes)
		ret, _, _ := procWaveInPrepareHdr.Call(handle,
			uintptr(unsafe.Pointer(&b.hdr)), unsafe.Sizeof(b.hdr))
		if ret != mmNoError {
			c.teardown()
			return nil, fmt.Errorf("%s: prepare buffer failed: %s", name, waveErrText(ret))
		}
		ret, _, _ = procWaveInAddBuffer.Call(handle,
			uintptr(unsafe.Pointer(&b.hdr)), unsafe.Sizeof(b.hdr))
		if ret != mmNoError {
			c.teardown()
			return nil, fmt.Errorf("%s: add buffer failed: %s", name, waveErrText(ret))
		}
		c.buffers = append(c.buffers, b)
	}
	ret, _, _ = procWaveInStart.Call(handle)
	if ret != mmNoError {
		c.teardown()
		return nil, fmt.Errorf("%s: start failed: %s", name, waveErrText(ret))
	}
	go c.pump()
	return c, nil
}

// pump collects finished buffers and recycles them until Stop.
func (c *micCapture) pump() {
	defer close(c.done)
	for {
		select {
		case <-c.stop:
			c.collect(false)
			return
		case <-time.After(20 * time.Millisecond):
			c.collect(true)
		}
	}
}

// collect copies done buffers into raw; recycle re-queues them.
func (c *micCapture) collect(recycle bool) {
	for _, b := range c.buffers {
		if b.hdr.Flags&whdrDone == 0 {
			continue
		}
		n := int(b.hdr.BytesRecorded)
		if n > len(b.data) {
			n = len(b.data)
		}
		if n > 0 {
			c.mu.Lock()
			c.raw = append(c.raw, b.data[:n]...)
			c.mu.Unlock()
		}
		b.hdr.BytesRecorded = 0
		if recycle {
			// Driver clears WHDR_DONE on re-add.
			procWaveInAddBuffer.Call(c.handle,
				uintptr(unsafe.Pointer(&b.hdr)), unsafe.Sizeof(b.hdr))
		}
	}
}

// Snapshot returns audio captured so far as 16 kHz mono samples
// (for partial transcription) without stopping capture.
func (c *micCapture) Snapshot() []int16 {
	c.mu.Lock()
	raw := append([]byte(nil), c.raw...)
	c.mu.Unlock()
	return audiocap.ConvertBytes(raw, c.format)
}

// Format reports the negotiated device format.
func (c *micCapture) Format() audiocap.Format { return c.format }

// Device reports the device name in use.
func (c *micCapture) Device() string { return c.device }

// Stop ends capture and returns all audio as 16 kHz mono samples.
func (c *micCapture) Stop() []int16 {
	c.once.Do(func() {
		procWaveInStop.Call(c.handle)
		procWaveInReset.Call(c.handle) // pending buffers -> done
		close(c.stop)
		<-c.done
		c.teardown()
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	return audiocap.ConvertBytes(c.raw, c.format)
}

// Abort ends capture discarding audio (cancel/Esc/failure).
func (c *micCapture) Abort() {
	c.once.Do(func() {
		procWaveInStop.Call(c.handle)
		procWaveInReset.Call(c.handle)
		close(c.stop)
		<-c.done
		c.teardown()
	})
}

func (c *micCapture) teardown() {
	for _, b := range c.buffers {
		procWaveInUnprepareHdr.Call(c.handle,
			uintptr(unsafe.Pointer(&b.hdr)), unsafe.Sizeof(b.hdr))
	}
	if c.handle != 0 {
		procWaveInClose.Call(c.handle)
		c.handle = 0
	}
}
