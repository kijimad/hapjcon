package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDecodeStick(t *testing.T) {
	tests := []struct {
		name       string
		d0, d1, d2 byte
		wantX      float64
		wantY      float64
	}{
		{"zero returns -1,-1", 0, 0, 0, -1, -1},
		{"basic encoding", 0xFF, 0x0F, 0x00, 0x0FFF, 0},
		{"x lower 8 bits only", 0x80, 0x00, 0x00, 0x80, 0},
		{"x upper 4 bits", 0x00, 0x0F, 0x00, 0x0F00, 0},
		{"y lower 4 bits", 0x00, 0xF0, 0x00, 0, 0x0F},
		{"y upper 8 bits", 0x00, 0x00, 0xFF, 0, 0xFF0},
		{"mixed values", 0xAB, 0xCD, 0xEF, float64(0xAB | (0x0D << 8)), float64(0x0C | (0xEF << 4))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x, y := decodeStick(tt.d0, tt.d1, tt.d2)
			if x != tt.wantX || y != tt.wantY {
				t.Errorf("decodeStick(0x%02X, 0x%02X, 0x%02X) = (%v, %v), want (%v, %v)",
					tt.d0, tt.d1, tt.d2, x, y, tt.wantX, tt.wantY)
			}
		})
	}
}

func TestEncodeRumble(t *testing.T) {
	// encodeRumble should produce 4 bytes without panicking
	result := encodeRumble(320.0, 160.0, 0.5, 0.5)
	if result == [4]byte{0, 0, 0, 0} {
		t.Error("encodeRumble returned all zeros for non-zero input")
	}

	// Neutral-like: zero amplitude should produce consistent output
	zeroAmp := encodeRumble(320.0, 160.0, 0.0, 0.0)
	_ = zeroAmp // should not panic

	// Various amplitude ranges
	for _, amp := range []float64{0.05, 0.12, 0.15, 0.23, 0.5, 1.0} {
		r := encodeRumble(320.0, 160.0, amp, amp)
		_ = r
	}
}

func TestCheckButtonEvent(t *testing.T) {
	tests := []struct {
		name    string
		data    []byte
		prevBtn [3]byte
		want    ButtonEvent
	}{
		{
			name: "too short data",
			data: []byte{0x30, 0, 0, 0},
			want: ButtonNone,
		},
		{
			name: "unknown report type",
			data: []byte{0x21, 0, 0, 0, 0, 0},
			want: ButtonNone,
		},
		{
			name: "0x30 no change",
			data: []byte{0x30, 0, 0, 0x00, 0x00, 0x00, 0, 0, 0, 0, 0, 0},
			want: ButtonNone,
		},
		{
			name:    "0x30 button pressed",
			data:    []byte{0x30, 0, 0, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0, 0},
			prevBtn: [3]byte{0x00, 0x00, 0x00},
			want:    ButtonPressed,
		},
		{
			name:    "0x30 button released",
			data:    []byte{0x30, 0, 0, 0x00, 0x00, 0x00, 0, 0, 0, 0, 0, 0},
			prevBtn: [3]byte{0x01, 0x00, 0x00},
			want:    ButtonReleased,
		},
		{
			name:    "0x3F button pressed",
			data:    []byte{0x3F, 0x04, 0x00, 0x00, 0, 0},
			prevBtn: [3]byte{0x00, 0x00, 0x00},
			want:    ButtonPressed,
		},
		{
			name:    "press takes priority over release",
			data:    []byte{0x30, 0, 0, 0x02, 0x00, 0x00, 0, 0, 0, 0, 0, 0},
			prevBtn: [3]byte{0x01, 0x00, 0x00},
			want:    ButtonPressed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jc := &JoyCon{prevButton: tt.prevBtn, rumbleCh: make(chan []rumbleCmd, 2)}
			got := jc.CheckButtonEvent(tt.data)
			if got != tt.want {
				t.Errorf("CheckButtonEvent() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCheckButtonEventSequence(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Initial: no buttons → no event
	data := []byte{0x30, 0, 0, 0x00, 0x00, 0x00, 0, 0, 0, 0, 0, 0}
	if got := jc.CheckButtonEvent(data); got != ButtonNone {
		t.Errorf("initial = %v, want ButtonNone", got)
	}

	// Press button
	data[3] = 0x08
	if got := jc.CheckButtonEvent(data); got != ButtonPressed {
		t.Errorf("press = %v, want ButtonPressed", got)
	}

	// Hold (same state)
	if got := jc.CheckButtonEvent(data); got != ButtonNone {
		t.Errorf("hold = %v, want ButtonNone", got)
	}

	// Release
	data[3] = 0x00
	if got := jc.CheckButtonEvent(data); got != ButtonReleased {
		t.Errorf("release = %v, want ButtonReleased", got)
	}
}

func TestCalibrate(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Too short data
	jc.Calibrate([]byte{0x30, 0, 0})
	if jc.calibrated {
		t.Error("should not calibrate with short data")
	}

	// Wrong report type
	jc.Calibrate([]byte{0x3F, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	if jc.calibrated {
		t.Error("should not calibrate with non-0x30 report")
	}

	// Valid calibration data
	data := make([]byte, 12)
	data[0] = 0x30
	data[6] = 0x00 // left stick center X low
	data[7] = 0x08 // left stick: X high nibble=0, Y low nibble=8
	data[8] = 0x80 // left stick center Y high
	data[9] = 0x00 // right stick center X low
	data[10] = 0x08
	data[11] = 0x80

	jc.Calibrate(data)
	if !jc.calibrated {
		t.Error("should be calibrated after valid data")
	}

	lx, ly := decodeStick(data[6], data[7], data[8])
	if jc.stickCenterL[0] != lx || jc.stickCenterL[1] != ly {
		t.Errorf("left stick center = %v, want [%v, %v]", jc.stickCenterL, lx, ly)
	}

	rx, ry := decodeStick(data[9], data[10], data[11])
	if jc.stickCenterR[0] != rx || jc.stickCenterR[1] != ry {
		t.Errorf("right stick center = %v, want [%v, %v]", jc.stickCenterR, rx, ry)
	}
}

func TestCheckStickEvent(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Calibrate at center
	center := make([]byte, 12)
	center[0] = 0x30
	center[6], center[7], center[8] = 0x00, 0x08, 0x80 // L stick center
	center[9], center[10], center[11] = 0x00, 0x08, 0x80 // R stick center
	jc.Calibrate(center)

	// No movement → StickNone
	if got := jc.CheckStickEvent(center); got != StickNone {
		t.Errorf("center = %v, want StickNone", got)
	}

	// Not calibrated → StickNone
	jc2 := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}
	if got := jc2.CheckStickEvent(center); got != StickNone {
		t.Errorf("uncalibrated = %v, want StickNone", got)
	}

	// Too short → StickNone
	if got := jc.CheckStickEvent([]byte{0x30, 0}); got != StickNone {
		t.Errorf("short = %v, want StickNone", got)
	}
}

func TestCheckStickEventEngageRelease(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Calibrate at a known center
	center := make([]byte, 12)
	center[0] = 0x30
	// Center at (2048, 2048) for left stick: encode 2048
	// x = d0 | (d1 & 0x0F) << 8 = 2048 = 0x800
	// d0 = 0x00, d1 low nibble = 0x8
	// y = (d1 >> 4) | d2 << 4 = 2048 = 0x800
	// d1 high nibble = 0x0, d2 = 0x80
	// d1 = 0x08
	center[6] = 0x00
	center[7] = 0x08
	center[8] = 0x80
	center[9] = 0x00
	center[10] = 0x08
	center[11] = 0x80
	jc.Calibrate(center)

	// Move left stick far from center (threshold = 0.3, distance normalized by /2048)
	// Need distance > 0.3 * 2048 = 614.4
	// Move X by +700: new X = 2048+700 = 2748 = 0xABC
	// d0 = 0xBC, d1 low = 0xA → d1 = 0x0A (y low nibble = 0)
	// y stays same: d1 high = 0x0, d2 = 0x80 → d1 = 0x0A, but y = (0x0A >> 4) | 0x80<<4 = 0 | 0x800 = 2048
	moved := make([]byte, 12)
	moved[0] = 0x30
	moved[6] = 0xBC
	moved[7] = 0x0A // X high nibble = 0xA, Y low nibble = 0
	moved[8] = 0x80 // Y high = 0x80 → y = 0 | 0x800 = 2048
	moved[9] = 0x00
	moved[10] = 0x08
	moved[11] = 0x80

	// Verify our encoding
	lx, ly := decodeStick(moved[6], moved[7], moved[8])
	dx := (lx - 2048.0) / 2048.0
	dy := (ly - 2048.0) / 2048.0
	dist := math.Sqrt(dx*dx + dy*dy)
	if dist <= stickThreshold {
		t.Fatalf("test setup error: distance=%v should exceed threshold=%v", dist, stickThreshold)
	}

	// Engage
	if got := jc.CheckStickEvent(moved); got != StickEngaged {
		t.Errorf("engage = %v, want StickEngaged", got)
	}

	// Stay engaged → StickNone
	if got := jc.CheckStickEvent(moved); got != StickNone {
		t.Errorf("stay engaged = %v, want StickNone", got)
	}

	// Return to center → StickReleased
	if got := jc.CheckStickEvent(center); got != StickReleased {
		t.Errorf("release = %v, want StickReleased", got)
	}
}

func TestNextPacket(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	for i := byte(0); i < 16; i++ {
		got := jc.nextPacket()
		if got != i {
			t.Errorf("nextPacket() = %d, want %d", got, i)
		}
	}

	// Should wrap around
	got := jc.nextPacket()
	if got != 0 {
		t.Errorf("nextPacket() after 16 = %d, want 0", got)
	}
}

func TestEnqueueRumble(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	seq1 := []rumbleCmd{{[4]byte{1, 0, 0, 0}, 0}}
	seq2 := []rumbleCmd{{[4]byte{2, 0, 0, 0}, 0}}
	seq3 := []rumbleCmd{{[4]byte{3, 0, 0, 0}, 0}}

	// Fill queue
	jc.enqueueRumble(seq1)
	jc.enqueueRumble(seq2)

	// Queue full (cap=2), enqueue should drop oldest
	jc.enqueueRumble(seq3)

	// Drain and check: should get seq2 then seq3 (seq1 was dropped)
	got1 := <-jc.rumbleCh
	got2 := <-jc.rumbleCh

	if got1[0].data[0] != 2 {
		t.Errorf("first dequeued = %v, want seq2 (data[0]=2)", got1[0].data[0])
	}
	if got2[0].data[0] != 3 {
		t.Errorf("second dequeued = %v, want seq3 (data[0]=3)", got2[0].data[0])
	}
}

func TestEnqueueRumbleNonBlocking(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Should not block even when queue is full
	done := make(chan struct{})
	go func() {
		for i := 0; i < 10; i++ {
			jc.enqueueRumble([]rumbleCmd{{[4]byte{byte(i), 0, 0, 0}, 0}})
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("enqueueRumble blocked")
	}
}

func TestKnownMACsPersistence(t *testing.T) {
	// Use a temp directory
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	// Ensure config dir exists
	configDir := filepath.Join(tmpDir, ".config", "hapjcon")
	os.MkdirAll(configDir, 0755)

	// Reset global state
	knownMACsMu.Lock()
	knownMACs = nil
	knownMACsMu.Unlock()

	// Save some MACs
	knownMACsMu.Lock()
	knownMACs = append(knownMACs,
		struct{ mac, name string }{"AA:BB:CC:DD:EE:01", "Joy-Con (L)"},
		struct{ mac, name string }{"AA:BB:CC:DD:EE:02", "Joy-Con (R)"},
	)
	saveKnownMACs()
	knownMACsMu.Unlock()

	// Verify file exists
	p := filepath.Join(configDir, "known_devices")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("known_devices not created: %v", err)
	}
	if !strings.Contains(string(data), "AA:BB:CC:DD:EE:01") {
		t.Error("file should contain first MAC")
	}

	// Reset and reload
	knownMACsMu.Lock()
	knownMACs = nil
	knownMACsMu.Unlock()

	loadKnownMACs()

	knownMACsMu.Lock()
	defer knownMACsMu.Unlock()

	if len(knownMACs) != 2 {
		t.Fatalf("loaded %d MACs, want 2", len(knownMACs))
	}
	if knownMACs[0].mac != "AA:BB:CC:DD:EE:01" || knownMACs[0].name != "Joy-Con (L)" {
		t.Errorf("MAC[0] = %+v", knownMACs[0])
	}
	if knownMACs[1].mac != "AA:BB:CC:DD:EE:02" || knownMACs[1].name != "Joy-Con (R)" {
		t.Errorf("MAC[1] = %+v", knownMACs[1])
	}
}

func TestLoadKnownMACsDedup(t *testing.T) {
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	configDir := filepath.Join(tmpDir, ".config", "hapjcon")
	os.MkdirAll(configDir, 0755)

	// Write file with duplicate
	p := filepath.Join(configDir, "known_devices")
	os.WriteFile(p, []byte("AA:BB:CC:DD:EE:01 Joy-Con (L)\nAA:BB:CC:DD:EE:01 Joy-Con (L)\n"), 0644)

	knownMACsMu.Lock()
	knownMACs = nil
	knownMACsMu.Unlock()

	loadKnownMACs()

	knownMACsMu.Lock()
	defer knownMACsMu.Unlock()
	if len(knownMACs) != 1 {
		t.Errorf("loaded %d MACs, want 1 (dedup)", len(knownMACs))
	}
}

func TestLoadKnownMACsSkipsBadLines(t *testing.T) {
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	configDir := filepath.Join(tmpDir, ".config", "hapjcon")
	os.MkdirAll(configDir, 0755)

	p := filepath.Join(configDir, "known_devices")
	os.WriteFile(p, []byte("bad-line-no-space\n\nAA:BB:CC:DD:EE:01 Joy-Con (R)\n"), 0644)

	knownMACsMu.Lock()
	knownMACs = nil
	knownMACsMu.Unlock()

	loadKnownMACs()

	knownMACsMu.Lock()
	defer knownMACsMu.Unlock()
	if len(knownMACs) != 1 {
		t.Errorf("loaded %d MACs, want 1", len(knownMACs))
	}
}

// --- decodeStick 追加テスト ---

func TestDecodeStickMaxValues(t *testing.T) {
	// 12-bit max: x=0xFFF, y=0xFFF
	// d0=0xFF, d1 low=0xF → d1=0xFF (y low=0xF), d2=0xFF (y high=0xFF)
	// x = 0xFF | (0x0F << 8) = 0xFFF
	// y = (0xFF >> 4) | (0xFF << 4) = 0x0F | 0xFF0 = 0xFFF
	x, y := decodeStick(0xFF, 0xFF, 0xFF)
	if x != 0xFFF || y != 0xFFF {
		t.Errorf("max values: got (%v, %v), want (4095, 4095)", x, y)
	}
}

func TestDecodeStickMinNonZero(t *testing.T) {
	// d0=1, d1=0, d2=0 → x=1, y=0
	x, y := decodeStick(1, 0, 0)
	if x != 1 || y != 0 {
		t.Errorf("min non-zero: got (%v, %v), want (1, 0)", x, y)
	}
	// d0=0, d1=0, d2=1 → x=0, y=16 (1<<4)
	x, y = decodeStick(0, 0, 1)
	if x != 0 || y != 16 {
		t.Errorf("min y non-zero: got (%v, %v), want (0, 16)", x, y)
	}
}

func TestDecodeStickOnlyD1(t *testing.T) {
	// d1 carries bits for both X (low nibble) and Y (high nibble)
	// d1=0xAB → X high nibble = 0xB, Y low nibble = 0xA
	x, y := decodeStick(0, 0xAB, 0)
	wantX := float64(0x0B << 8) // 0xB00
	wantY := float64(0x0A)      // 0xA
	if x != wantX || y != wantY {
		t.Errorf("d1=0xAB: got (%v, %v), want (%v, %v)", x, y, wantX, wantY)
	}
}

// --- encodeRumble 追加テスト ---

func TestEncodeRumbleNeutralAmplitude(t *testing.T) {
	// Zero amplitude should give known neutral-like encoding
	r := encodeRumble(320.0, 160.0, 0.0, 0.0)
	// LF amp at 0 → lfAmpVal = 0x0040, so b3 = 0x40
	if r[3] != 0x40 {
		t.Errorf("zero lfAmp: b3=0x%02X, want 0x40", r[3])
	}
}

func TestEncodeRumbleAmplitudeBranches(t *testing.T) {
	// Test all HF amplitude branches: 0, <0.12, 0.12-0.23, >=0.23
	branches := []struct {
		name  string
		hfAmp float64
	}{
		{"zero", 0.0},
		{"very low (<0.12)", 0.05},
		{"low boundary (0.12)", 0.12},
		{"mid (0.15)", 0.15},
		{"mid boundary (0.23)", 0.23},
		{"high (0.5)", 0.5},
		{"max (1.0)", 1.0},
	}

	prev := [4]byte{}
	for _, b := range branches {
		t.Run(b.name, func(t *testing.T) {
			r := encodeRumble(320.0, 160.0, b.hfAmp, b.hfAmp)
			// Just verify no panic and output changes with amplitude
			if b.hfAmp > 0 && r == prev && b.hfAmp != 0.12 {
				t.Logf("warning: same output as previous amplitude")
			}
			prev = r
		})
	}
}

func TestEncodeRumbleLFAmplitudeBranches(t *testing.T) {
	// Test all LF amplitude branches independently
	for _, amp := range []float64{0.0, 0.05, 0.12, 0.15, 0.23, 0.5, 1.0} {
		r := encodeRumble(320.0, 160.0, 0.5, amp)
		_ = r // should not panic
	}
}

func TestEncodeRumbleFrequencyVariation(t *testing.T) {
	// Different frequencies should produce different byte 0 / byte 2 values
	r1 := encodeRumble(160.0, 80.0, 0.5, 0.5)
	r2 := encodeRumble(320.0, 160.0, 0.5, 0.5)
	r3 := encodeRumble(640.0, 320.0, 0.5, 0.5)

	if r1 == r2 {
		t.Error("different HF freq should produce different output")
	}
	if r2 == r3 {
		t.Error("different HF freq should produce different output")
	}
}

func TestEncodeRumbleDeterministic(t *testing.T) {
	// Same input should always produce same output
	for range 10 {
		r := encodeRumble(320.0, 160.0, 0.5, 0.5)
		r2 := encodeRumble(320.0, 160.0, 0.5, 0.5)
		if r != r2 {
			t.Fatal("encodeRumble is not deterministic")
		}
	}
}

// --- CheckButtonEvent 追加テスト ---

func TestCheckButtonEventAllThreeBytes(t *testing.T) {
	// Press in byte 4 (second button byte)
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}
	data := []byte{0x30, 0, 0, 0x00, 0x00, 0x00, 0, 0, 0, 0, 0, 0}
	jc.CheckButtonEvent(data) // initialize prevButton

	data[4] = 0x40 // press in second byte
	if got := jc.CheckButtonEvent(data); got != ButtonPressed {
		t.Errorf("byte4 press = %v, want ButtonPressed", got)
	}

	// Press in byte 5 (third button byte)
	data[4] = 0x40 // keep
	data[5] = 0x20
	if got := jc.CheckButtonEvent(data); got != ButtonPressed {
		t.Errorf("byte5 press = %v, want ButtonPressed", got)
	}

	// Release in byte 5 only
	data[5] = 0x00
	if got := jc.CheckButtonEvent(data); got != ButtonReleased {
		t.Errorf("byte5 release = %v, want ButtonReleased", got)
	}
}

func TestCheckButtonEventMultipleSimultaneousPress(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}
	data := []byte{0x30, 0, 0, 0x00, 0x00, 0x00, 0, 0, 0, 0, 0, 0}
	jc.CheckButtonEvent(data) // init

	// Press multiple buttons at once
	data[3] = 0xFF
	data[4] = 0xFF
	data[5] = 0xFF
	if got := jc.CheckButtonEvent(data); got != ButtonPressed {
		t.Errorf("multi press = %v, want ButtonPressed", got)
	}

	// Release all at once
	data[3] = 0x00
	data[4] = 0x00
	data[5] = 0x00
	if got := jc.CheckButtonEvent(data); got != ButtonReleased {
		t.Errorf("multi release = %v, want ButtonReleased", got)
	}
}

func TestCheckButtonEvent0x3FSequence(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// 0x3F uses bytes 1-3 instead of 3-5
	data := []byte{0x3F, 0x00, 0x00, 0x00, 0, 0}
	jc.CheckButtonEvent(data) // init

	data[1] = 0x01
	if got := jc.CheckButtonEvent(data); got != ButtonPressed {
		t.Errorf("0x3F press = %v, want ButtonPressed", got)
	}

	data[1] = 0x00
	if got := jc.CheckButtonEvent(data); got != ButtonReleased {
		t.Errorf("0x3F release = %v, want ButtonReleased", got)
	}
}

func TestCheckButtonEventEmptyData(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}
	if got := jc.CheckButtonEvent(nil); got != ButtonNone {
		t.Errorf("nil data = %v, want ButtonNone", got)
	}
	if got := jc.CheckButtonEvent([]byte{}); got != ButtonNone {
		t.Errorf("empty data = %v, want ButtonNone", got)
	}
}

func TestCheckButtonEventPrevButtonState(t *testing.T) {
	// Verify prevButton is correctly updated
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}
	data := []byte{0x30, 0, 0, 0xAA, 0xBB, 0xCC, 0, 0, 0, 0, 0, 0}
	jc.CheckButtonEvent(data)
	if jc.prevButton != [3]byte{0xAA, 0xBB, 0xCC} {
		t.Errorf("prevButton = %v, want [0xAA, 0xBB, 0xCC]", jc.prevButton)
	}
}

// --- Calibrate 追加テスト ---

func TestCalibrateWithZeroStick(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Left stick all zero (decodeStick returns -1,-1), right stick has data
	data := make([]byte, 12)
	data[0] = 0x30
	data[6], data[7], data[8] = 0, 0, 0    // L: zero
	data[9], data[10], data[11] = 0x00, 0x08, 0x80 // R: valid

	jc.Calibrate(data)
	if !jc.calibrated {
		t.Error("should be calibrated")
	}
	// Left center should remain at default (0,0) since zero stick is skipped
	if jc.stickCenterL != [2]float64{0, 0} {
		t.Errorf("left center = %v, want [0, 0]", jc.stickCenterL)
	}
	// Right center should be set
	if jc.stickCenterR[0] == 0 && jc.stickCenterR[1] == 0 {
		t.Error("right center should be non-zero")
	}
}

func TestCalibrateOverwrite(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// First calibration
	data1 := make([]byte, 12)
	data1[0] = 0x30
	data1[6], data1[7], data1[8] = 0x00, 0x08, 0x80
	data1[9], data1[10], data1[11] = 0x00, 0x08, 0x80
	jc.Calibrate(data1)
	center1L := jc.stickCenterL

	// Second calibration with different values
	data2 := make([]byte, 12)
	data2[0] = 0x30
	data2[6], data2[7], data2[8] = 0x10, 0x08, 0x80
	data2[9], data2[10], data2[11] = 0x10, 0x08, 0x80
	jc.Calibrate(data2)

	if jc.stickCenterL == center1L {
		t.Error("calibration should overwrite previous values")
	}
}

func TestCalibrateExactly12Bytes(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}
	data := make([]byte, 12)
	data[0] = 0x30
	data[6], data[7], data[8] = 0x00, 0x08, 0x80
	data[9], data[10], data[11] = 0x00, 0x08, 0x80
	jc.Calibrate(data)
	if !jc.calibrated {
		t.Error("exactly 12 bytes should calibrate")
	}
}

func TestCalibrate11Bytes(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}
	data := make([]byte, 11)
	data[0] = 0x30
	jc.Calibrate(data)
	if jc.calibrated {
		t.Error("11 bytes should not calibrate")
	}
}

// --- CheckStickEvent 追加テスト ---

func TestCheckStickEventRightStickOnly(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	center := make([]byte, 12)
	center[0] = 0x30
	center[6], center[7], center[8] = 0x00, 0x08, 0x80
	center[9], center[10], center[11] = 0x00, 0x08, 0x80
	jc.Calibrate(center)

	// Move only right stick
	moved := make([]byte, 12)
	copy(moved, center)
	moved[9] = 0xBC
	moved[10] = 0x0A

	rx, _ := decodeStick(moved[9], moved[10], moved[11])
	cx, _ := decodeStick(center[9], center[10], center[11])
	dx := (rx - cx) / 2048.0
	if math.Abs(dx) <= stickThreshold {
		t.Fatal("test setup: right stick should exceed threshold")
	}

	if got := jc.CheckStickEvent(moved); got != StickEngaged {
		t.Errorf("right stick engage = %v, want StickEngaged", got)
	}

	if got := jc.CheckStickEvent(center); got != StickReleased {
		t.Errorf("right stick release = %v, want StickReleased", got)
	}
}

func TestCheckStickEventBothSticksEngaged(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	center := make([]byte, 12)
	center[0] = 0x30
	center[6], center[7], center[8] = 0x00, 0x08, 0x80
	center[9], center[10], center[11] = 0x00, 0x08, 0x80
	jc.Calibrate(center)

	// Move both sticks
	moved := make([]byte, 12)
	copy(moved, center)
	moved[6] = 0xBC
	moved[7] = 0x0A
	moved[9] = 0xBC
	moved[10] = 0x0A

	if got := jc.CheckStickEvent(moved); got != StickEngaged {
		t.Errorf("both sticks = %v, want StickEngaged", got)
	}

	// Release left only, right still engaged → StickNone (still engaged)
	partial := make([]byte, 12)
	copy(partial, center)
	partial[9] = 0xBC
	partial[10] = 0x0A
	if got := jc.CheckStickEvent(partial); got != StickNone {
		t.Errorf("one still engaged = %v, want StickNone", got)
	}

	// Release right too → StickReleased
	if got := jc.CheckStickEvent(center); got != StickReleased {
		t.Errorf("both released = %v, want StickReleased", got)
	}
}

func TestCheckStickEventThresholdBoundary(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	center := make([]byte, 12)
	center[0] = 0x30
	center[6], center[7], center[8] = 0x00, 0x08, 0x80
	center[9], center[10], center[11] = 0x00, 0x08, 0x80
	jc.Calibrate(center)

	// Move just below threshold (0.3 * 2048 = 614.4)
	// Move X by +600: X = 2048+600 = 2648 = 0xA58
	// d0 = 0x58, d1 low nibble = 0xA → d1 = 0x0A, d2 = 0x80
	belowThresh := make([]byte, 12)
	copy(belowThresh, center)
	belowThresh[6] = 0x58
	belowThresh[7] = 0x0A
	belowThresh[8] = 0x80

	// Verify distance is below threshold
	lx, ly := decodeStick(belowThresh[6], belowThresh[7], belowThresh[8])
	cx, cy := decodeStick(center[6], center[7], center[8])
	dx := (lx - cx) / 2048.0
	dy := (ly - cy) / 2048.0
	dist := math.Sqrt(dx*dx + dy*dy)
	if dist > stickThreshold {
		t.Skipf("test setup: distance %v exceeds threshold %v, adjust test values", dist, stickThreshold)
	}

	if got := jc.CheckStickEvent(belowThresh); got != StickNone {
		t.Errorf("below threshold = %v, want StickNone (dist=%v)", got, dist)
	}
}

func TestCheckStickEventWrongReportType(t *testing.T) {
	jc := &JoyCon{calibrated: true, rumbleCh: make(chan []rumbleCmd, 2)}
	data := make([]byte, 12)
	data[0] = 0x3F // not 0x30
	if got := jc.CheckStickEvent(data); got != StickNone {
		t.Errorf("wrong report = %v, want StickNone", got)
	}
}

// --- nextPacket 追加テスト ---

func TestNextPacketMultipleWraps(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Run through multiple full cycles
	for cycle := range 3 {
		for i := range byte(16) {
			got := jc.nextPacket()
			if got != i {
				t.Errorf("cycle %d: nextPacket() = %d, want %d", cycle, got, i)
			}
		}
	}
}

func TestNextPacketStartsAtZero(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}
	if got := jc.nextPacket(); got != 0 {
		t.Errorf("first packet = %d, want 0", got)
	}
}

// --- enqueueRumble 追加テスト ---

func TestEnqueueRumbleEmptyQueue(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}
	seq := []rumbleCmd{{[4]byte{0x42, 0, 0, 0}, 10 * time.Millisecond}}
	jc.enqueueRumble(seq)

	select {
	case got := <-jc.rumbleCh:
		if got[0].data[0] != 0x42 {
			t.Errorf("data = 0x%02X, want 0x42", got[0].data[0])
		}
		if got[0].duration != 10*time.Millisecond {
			t.Errorf("duration = %v, want 10ms", got[0].duration)
		}
	default:
		t.Fatal("queue should not be empty")
	}
}

func TestEnqueueRumbleMultiStepSequence(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Enqueue a multi-step sequence (like ClickDown)
	seq := []rumbleCmd{
		{[4]byte{0x80, 0xC8, 0xC0, 0x72}, 35 * time.Millisecond},
		{[4]byte{0x80, 0x60, 0xC0, 0x58}, 15 * time.Millisecond},
		{rumbleNeutral, 0},
	}
	jc.enqueueRumble(seq)

	got := <-jc.rumbleCh
	if len(got) != 3 {
		t.Fatalf("sequence length = %d, want 3", len(got))
	}
	if got[0].data != [4]byte{0x80, 0xC8, 0xC0, 0x72} {
		t.Errorf("step 0 data = %v", got[0].data)
	}
	if got[2].data != rumbleNeutral {
		t.Errorf("step 2 data = %v, want neutral %v", got[2].data, rumbleNeutral)
	}
}

func TestEnqueueRumbleConcurrent(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	var wg sync.WaitGroup
	// Multiple goroutines enqueue concurrently
	for i := range 10 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 20 {
				jc.enqueueRumble([]rumbleCmd{{[4]byte{byte(id), byte(j), 0, 0}, 0}})
			}
		}(i)
	}

	// Drain in parallel to avoid blocking
	drainDone := make(chan struct{})
	go func() {
		for {
			select {
			case <-jc.rumbleCh:
			case <-drainDone:
				return
			}
		}
	}()

	// All goroutines should complete without deadlock
	ch := make(chan struct{})
	go func() {
		wg.Wait()
		close(ch)
	}()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent enqueueRumble deadlocked")
	}
	close(drainDone)
}

func TestEnqueueRumbleOverflowMultipleTimes(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Overflow many times
	for i := range 20 {
		jc.enqueueRumble([]rumbleCmd{{[4]byte{byte(i), 0, 0, 0}, 0}})
	}

	// Should have the last 2 (or at least the latest)
	count := 0
	for {
		select {
		case <-jc.rumbleCh:
			count++
		default:
			goto done
		}
	}
done:
	if count == 0 {
		t.Error("queue should not be empty after enqueue")
	}
	if count > 2 {
		t.Errorf("queue should have at most 2 items, got %d", count)
	}
}

// --- knownMACs 追加テスト ---

func TestLoadKnownMACsNoFile(t *testing.T) {
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	knownMACsMu.Lock()
	knownMACs = nil
	knownMACsMu.Unlock()

	// No file exists → should not panic or error
	loadKnownMACs()

	knownMACsMu.Lock()
	defer knownMACsMu.Unlock()
	if len(knownMACs) != 0 {
		t.Errorf("loaded %d MACs from non-existent file", len(knownMACs))
	}
}

func TestSaveKnownMACsCreatesDir(t *testing.T) {
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	knownMACsMu.Lock()
	knownMACs = []struct{ mac, name string }{
		{"11:22:33:44:55:66", "Joy-Con (L)"},
	}
	saveKnownMACs()
	knownMACsMu.Unlock()

	// Verify directory was created
	configDir := filepath.Join(tmpDir, ".config", "hapjcon")
	info, err := os.Stat(configDir)
	if err != nil {
		t.Fatalf("config dir not created: %v", err)
	}
	if !info.IsDir() {
		t.Error("config path is not a directory")
	}
}

func TestKnownMACsNameWithSpaces(t *testing.T) {
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	knownMACsMu.Lock()
	knownMACs = nil
	knownMACs = append(knownMACs, struct{ mac, name string }{"AA:BB:CC:DD:EE:FF", "Nintendo Switch Pro Controller"})
	saveKnownMACs()
	knownMACsMu.Unlock()

	knownMACsMu.Lock()
	knownMACs = nil
	knownMACsMu.Unlock()

	loadKnownMACs()

	knownMACsMu.Lock()
	defer knownMACsMu.Unlock()
	if len(knownMACs) != 1 {
		t.Fatalf("loaded %d MACs, want 1", len(knownMACs))
	}
	if knownMACs[0].name != "Nintendo Switch Pro Controller" {
		t.Errorf("name = %q, want 'Nintendo Switch Pro Controller'", knownMACs[0].name)
	}
}

func TestKnownMACsRoundTripMultiple(t *testing.T) {
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	entries := []struct{ mac, name string }{
		{"AA:BB:CC:DD:EE:01", "Joy-Con (L)"},
		{"AA:BB:CC:DD:EE:02", "Joy-Con (R)"},
		{"AA:BB:CC:DD:EE:03", "Pro Controller"},
	}

	knownMACsMu.Lock()
	knownMACs = entries
	saveKnownMACs()
	knownMACsMu.Unlock()

	knownMACsMu.Lock()
	knownMACs = nil
	knownMACsMu.Unlock()

	loadKnownMACs()

	knownMACsMu.Lock()
	defer knownMACsMu.Unlock()
	if len(knownMACs) != 3 {
		t.Fatalf("loaded %d MACs, want 3", len(knownMACs))
	}
	for i, want := range entries {
		if knownMACs[i].mac != want.mac || knownMACs[i].name != want.name {
			t.Errorf("MAC[%d] = %+v, want %+v", i, knownMACs[i], want)
		}
	}
}

func TestLoadKnownMACsPreservesExisting(t *testing.T) {
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	configDir := filepath.Join(tmpDir, ".config", "hapjcon")
	os.MkdirAll(configDir, 0755)
	p := filepath.Join(configDir, "known_devices")
	os.WriteFile(p, []byte("AA:BB:CC:DD:EE:02 Joy-Con (R)\n"), 0644)

	// Pre-populate knownMACs with one entry
	knownMACsMu.Lock()
	knownMACs = []struct{ mac, name string }{
		{"AA:BB:CC:DD:EE:01", "Joy-Con (L)"},
	}
	knownMACsMu.Unlock()

	loadKnownMACs()

	knownMACsMu.Lock()
	defer knownMACsMu.Unlock()
	if len(knownMACs) != 2 {
		t.Fatalf("loaded %d MACs, want 2", len(knownMACs))
	}
}

func TestLoadKnownMACsEmptyFile(t *testing.T) {
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	configDir := filepath.Join(tmpDir, ".config", "hapjcon")
	os.MkdirAll(configDir, 0755)
	p := filepath.Join(configDir, "known_devices")
	os.WriteFile(p, []byte(""), 0644)

	knownMACsMu.Lock()
	knownMACs = nil
	knownMACsMu.Unlock()

	loadKnownMACs()

	knownMACsMu.Lock()
	defer knownMACsMu.Unlock()
	if len(knownMACs) != 0 {
		t.Errorf("empty file: loaded %d MACs, want 0", len(knownMACs))
	}
}

func TestSaveKnownMACsFileContent(t *testing.T) {
	tmpDir := t.TempDir()
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	knownMACsMu.Lock()
	knownMACs = []struct{ mac, name string }{
		{"AA:BB:CC:DD:EE:01", "Joy-Con (L)"},
		{"AA:BB:CC:DD:EE:02", "Joy-Con (R)"},
	}
	saveKnownMACs()
	knownMACsMu.Unlock()

	data, err := os.ReadFile(filepath.Join(tmpDir, ".config", "hapjcon", "known_devices"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	lines := strings.Split(strings.TrimSpace(content), "\n")
	if len(lines) != 2 {
		t.Fatalf("file has %d lines, want 2: %q", len(lines), content)
	}
	if lines[0] != "AA:BB:CC:DD:EE:01 Joy-Con (L)" {
		t.Errorf("line 0 = %q", lines[0])
	}
	if lines[1] != "AA:BB:CC:DD:EE:02 Joy-Con (R)" {
		t.Errorf("line 1 = %q", lines[1])
	}
}

// --- ButtonEvent / StickEvent 定数テスト ---

func TestButtonEventConstants(t *testing.T) {
	if ButtonNone != 0 {
		t.Error("ButtonNone should be 0")
	}
	if ButtonPressed != 1 {
		t.Error("ButtonPressed should be 1")
	}
	if ButtonReleased != 2 {
		t.Error("ButtonReleased should be 2")
	}
}

func TestStickEventConstants(t *testing.T) {
	if StickNone != 0 {
		t.Error("StickNone should be 0")
	}
	if StickEngaged != 1 {
		t.Error("StickEngaged should be 1")
	}
	if StickReleased != 2 {
		t.Error("StickReleased should be 2")
	}
}

// --- rumbleNeutral テスト ---

func TestRumbleNeutralValue(t *testing.T) {
	expected := [4]byte{0x00, 0x01, 0x40, 0x40}
	if rumbleNeutral != expected {
		t.Errorf("rumbleNeutral = %v, want %v", rumbleNeutral, expected)
	}
}

// --- controllerTypes テスト ---

func TestControllerTypes(t *testing.T) {
	if len(controllerTypes) != 3 {
		t.Fatalf("controllerTypes has %d entries, want 3", len(controllerTypes))
	}

	found := map[uint16]string{}
	for _, ct := range controllerTypes {
		found[ct.pid] = ct.name
	}

	if found[productIDL] != "Joy-Con (L)" {
		t.Errorf("L name = %q", found[productIDL])
	}
	if found[productIDR] != "Joy-Con (R)" {
		t.Errorf("R name = %q", found[productIDR])
	}
	if found[productIDPro] != "Pro Controller" {
		t.Errorf("Pro name = %q", found[productIDPro])
	}
}

func TestProductIDs(t *testing.T) {
	if vendorID != 0x057E {
		t.Errorf("vendorID = 0x%04X, want 0x057E", vendorID)
	}
	if productIDL != 0x2006 {
		t.Errorf("productIDL = 0x%04X, want 0x2006", productIDL)
	}
	if productIDR != 0x2007 {
		t.Errorf("productIDR = 0x%04X, want 0x2007", productIDR)
	}
	if productIDPro != 0x2009 {
		t.Errorf("productIDPro = 0x%04X, want 0x2009", productIDPro)
	}
}

// --- 複合シナリオテスト ---

func TestButtonAndStickInteraction(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	// Full 0x30 report: calibrate
	data := make([]byte, 12)
	data[0] = 0x30
	data[6], data[7], data[8] = 0x00, 0x08, 0x80
	data[9], data[10], data[11] = 0x00, 0x08, 0x80
	jc.Calibrate(data)
	jc.CheckButtonEvent(data) // init prevButton

	// Press button AND move stick simultaneously
	data[3] = 0x01   // button press
	data[6] = 0xBC   // stick moved
	data[7] = 0x0A

	btnEvt := jc.CheckButtonEvent(data)
	stickEvt := jc.CheckStickEvent(data)

	if btnEvt != ButtonPressed {
		t.Errorf("button = %v, want ButtonPressed", btnEvt)
	}
	if stickEvt != StickEngaged {
		t.Errorf("stick = %v, want StickEngaged", stickEvt)
	}
}

func TestRapidButtonPressRelease(t *testing.T) {
	jc := &JoyCon{rumbleCh: make(chan []rumbleCmd, 2)}

	data := []byte{0x30, 0, 0, 0x00, 0x00, 0x00, 0, 0, 0, 0, 0, 0}
	jc.CheckButtonEvent(data) // init

	// Rapid press/release cycles
	for range 100 {
		data[3] = 0x01
		if got := jc.CheckButtonEvent(data); got != ButtonPressed {
			t.Fatalf("rapid press = %v, want ButtonPressed", got)
		}
		data[3] = 0x00
		if got := jc.CheckButtonEvent(data); got != ButtonReleased {
			t.Fatalf("rapid release = %v, want ButtonReleased", got)
		}
	}
}

func TestStickThresholdConstant(t *testing.T) {
	if stickThreshold != 0.3 {
		t.Errorf("stickThreshold = %v, want 0.3", stickThreshold)
	}
}
