package main

import (
	"bufio"
	"math"
	"os"
	"slices"
	"strings"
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
			jc := &JoyCon{prevButton: tt.prevBtn}
			got := jc.CheckButtonEvent(tt.data)
			if got != tt.want {
				t.Errorf("CheckButtonEvent() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCheckButtonEventSequence(t *testing.T) {
	jc := &JoyCon{}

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
	jc := &JoyCon{}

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
	jc := &JoyCon{}

	// Calibrate at center
	center := make([]byte, 12)
	center[0] = 0x30
	center[6], center[7], center[8] = 0x00, 0x08, 0x80   // L stick center
	center[9], center[10], center[11] = 0x00, 0x08, 0x80 // R stick center
	jc.Calibrate(center)

	// No movement → StickNone
	if got := jc.CheckStickEvent(center); got != StickNone {
		t.Errorf("center = %v, want StickNone", got)
	}

	// Not calibrated → StickNone
	jc2 := &JoyCon{}
	if got := jc2.CheckStickEvent(center); got != StickNone {
		t.Errorf("uncalibrated = %v, want StickNone", got)
	}

	// Too short → StickNone
	if got := jc.CheckStickEvent([]byte{0x30, 0}); got != StickNone {
		t.Errorf("short = %v, want StickNone", got)
	}
}

func TestCheckStickEventEngageRelease(t *testing.T) {
	jc := &JoyCon{}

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

	// Move left stick far from center (distance normalized by /2048)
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
	if dist <= stickEngageThreshold {
		t.Fatalf("test setup error: distance=%v should exceed threshold=%v", dist, stickEngageThreshold)
	}

	// Engage
	if got := jc.CheckStickEvent(moved); got != StickEngaged {
		t.Errorf("engage = %v, want StickEngaged", got)
	}

	// Stay engaged → StickNone
	if got := jc.CheckStickEvent(moved); got != StickNone {
		t.Errorf("stay engaged = %v, want StickNone", got)
	}

	holdStick(t, jc, moved)

	// Return to center → StickReleased
	if got := jc.CheckStickEvent(center); got != StickReleased {
		t.Errorf("release = %v, want StickReleased", got)
	}
}

func TestNextPacket(t *testing.T) {
	jc := &JoyCon{}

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
	jc := &JoyCon{}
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
	jc := &JoyCon{}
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
	jc := &JoyCon{}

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
	jc := &JoyCon{}
	if got := jc.CheckButtonEvent(nil); got != ButtonNone {
		t.Errorf("nil data = %v, want ButtonNone", got)
	}
	if got := jc.CheckButtonEvent([]byte{}); got != ButtonNone {
		t.Errorf("empty data = %v, want ButtonNone", got)
	}
}

func TestCheckButtonEventPrevButtonState(t *testing.T) {
	// Verify prevButton is correctly updated
	jc := &JoyCon{}
	data := []byte{0x30, 0, 0, 0xAA, 0xBB, 0xCC, 0, 0, 0, 0, 0, 0}
	jc.CheckButtonEvent(data)
	if jc.prevButton != [3]byte{0xAA, 0xBB, 0xCC} {
		t.Errorf("prevButton = %v, want [0xAA, 0xBB, 0xCC]", jc.prevButton)
	}
}

// --- Calibrate 追加テスト ---

func TestCalibrateWithZeroStick(t *testing.T) {
	jc := &JoyCon{}

	// Left stick all zero (decodeStick returns -1,-1), right stick has data
	data := make([]byte, 12)
	data[0] = 0x30
	data[6], data[7], data[8] = 0, 0, 0            // L: zero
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
	jc := &JoyCon{}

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
	jc := &JoyCon{}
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
	jc := &JoyCon{}
	data := make([]byte, 11)
	data[0] = 0x30
	jc.Calibrate(data)
	if jc.calibrated {
		t.Error("11 bytes should not calibrate")
	}
}

// --- CheckStickEvent 追加テスト ---

func TestCheckStickEventRightStickOnly(t *testing.T) {
	jc := &JoyCon{}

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
	if math.Abs(dx) <= stickEngageThreshold {
		t.Fatal("test setup: right stick should exceed threshold")
	}

	if got := jc.CheckStickEvent(moved); got != StickEngaged {
		t.Errorf("right stick engage = %v, want StickEngaged", got)
	}

	holdStick(t, jc, moved)
	if got := jc.CheckStickEvent(center); got != StickReleased {
		t.Errorf("right stick release = %v, want StickReleased", got)
	}
}

func TestCheckStickEventBothSticksEngaged(t *testing.T) {
	jc := &JoyCon{}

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
	holdStick(t, jc, moved)
	if got := jc.CheckStickEvent(partial); got != StickNone {
		t.Errorf("one still engaged = %v, want StickNone", got)
	}

	// Release right too → StickReleased
	if got := jc.CheckStickEvent(center); got != StickReleased {
		t.Errorf("both released = %v, want StickReleased", got)
	}
}

var (
	engageCounts  = int(math.Floor(stickEngageThreshold * 2048))
	releaseCounts = int(math.Floor(stickReleaseThreshold * 2048))
)

// stickFrame は中心(2048,2048)から左スティックXだけdxカウント動かしたフレームを返す
func stickFrame(dx int) []byte {
	x := 2048 + dx
	f := make([]byte, 12)
	f[0] = 0x30
	f[6] = byte(x & 0xFF)
	f[7] = byte(x>>8) & 0x0F
	f[8] = 0x80
	f[9], f[10], f[11] = 0x00, 0x08, 0x80
	return f
}

func TestCheckStickEventThresholdBoundary(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrame(0))

	// 倒し閾値のすぐ下では鳴らない
	if got := jc.CheckStickEvent(stickFrame(engageCounts - 3)); got != StickNone {
		t.Errorf("below engage threshold = %v, want StickNone", got)
	}
}

func TestCheckStickEventSlightTilt(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrame(0))

	// 可動域の5%程度 (約100カウント) の微弱な倒しで反応する
	if got := jc.CheckStickEvent(stickFrame(100)); got != StickEngaged {
		t.Errorf("slight tilt = %v, want StickEngaged", got)
	}
}

// holdStick は保留期間ぶん同じフレームを流し、その間イベントが出ないことを確認する
func holdStick(t *testing.T, jc *JoyCon, frame []byte) {
	t.Helper()
	for i := 0; i < stickCooldownFrames; i++ {
		if got := jc.CheckStickEvent(frame); got != StickNone {
			t.Fatalf("hold frame %d = %v, want StickNone", i, got)
		}
	}
}

func TestCheckStickEventHysteresis(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrame(0))

	if got := jc.CheckStickEvent(stickFrame(200)); got != StickEngaged {
		t.Fatalf("engage = %v, want StickEngaged", got)
	}
	holdStick(t, jc, stickFrame(200))
	// 倒し閾値と戻し閾値の間を行き来しても鳴らない
	for _, dx := range []int{engageCounts - 5, releaseCounts + 5, engageCounts - 2, releaseCounts + 2} {
		if got := jc.CheckStickEvent(stickFrame(dx)); got != StickNone {
			t.Errorf("dx=%d in hysteresis band = %v, want StickNone", dx, got)
		}
	}
	// 戻し閾値を下回ったら戻し判定
	if got := jc.CheckStickEvent(stickFrame(releaseCounts - 5)); got != StickReleased {
		t.Errorf("release = %v, want StickReleased", got)
	}
	holdStick(t, jc, stickFrame(releaseCounts-5))
	// 戻った後、帯域内に入っても再度は鳴らない
	if got := jc.CheckStickEvent(stickFrame(engageCounts - 5)); got != StickNone {
		t.Errorf("re-enter band = %v, want StickNone", got)
	}
}

func TestCheckStickEventChatterSuppressed(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrame(0))

	if got := jc.CheckStickEvent(stickFrame(200)); got != StickEngaged {
		t.Fatalf("engage = %v, want StickEngaged", got)
	}
	// 境界をまたいで激しく揺れても、保留中は1回も鳴らない
	events := 0
	for i := 0; i < stickCooldownFrames; i++ {
		dx := 200
		if i%2 == 0 {
			dx = 0
		}
		if jc.CheckStickEvent(stickFrame(dx)) != StickNone {
			events++
		}
	}
	if events != 0 {
		t.Errorf("chatter produced %d events during cooldown, want 0", events)
	}
	// 保留明けに中心で落ち着いていれば、戻しを1回だけ鳴らす
	if got := jc.CheckStickEvent(stickFrame(0)); got != StickReleased {
		t.Errorf("after cooldown = %v, want StickReleased", got)
	}
	holdStick(t, jc, stickFrame(0))
}

func TestCheckStickEventWrongReportType(t *testing.T) {
	jc := &JoyCon{calibrated: true}
	data := make([]byte, 12)
	data[0] = 0x3F // not 0x30
	if got := jc.CheckStickEvent(data); got != StickNone {
		t.Errorf("wrong report = %v, want StickNone", got)
	}
}

// --- nextPacket 追加テスト ---

func TestNextPacketMultipleWraps(t *testing.T) {
	jc := &JoyCon{}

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
	jc := &JoyCon{}
	if got := jc.nextPacket(); got != 0 {
		t.Errorf("first packet = %d, want 0", got)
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
	jc := &JoyCon{}

	// Full 0x30 report: calibrate
	data := make([]byte, 12)
	data[0] = 0x30
	data[6], data[7], data[8] = 0x00, 0x08, 0x80
	data[9], data[10], data[11] = 0x00, 0x08, 0x80
	jc.Calibrate(data)
	jc.CheckButtonEvent(data) // init prevButton

	// Press button AND move stick simultaneously
	data[3] = 0x01 // button press
	data[6] = 0xBC // stick moved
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
	jc := &JoyCon{}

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
	if stickReleaseThreshold >= stickEngageThreshold {
		t.Errorf("release threshold %v must be below engage threshold %v", stickReleaseThreshold, stickEngageThreshold)
	}
}

// ampOf はエンコード済み振動データから HF/LF の振幅インデックスを取り出す
func ampOf(d [4]byte) (hf, lf int) {
	return int(d[1] >> 1), int(d[3]-0x40)*2 + int(d[2]>>7)
}

func TestClickEnvelopes(t *testing.T) {
	for name, seq := range map[string][][4]byte{"press": pressClick, "release": releaseClick} {
		// 余韻のステップを足すとブーンと伸びるので、鳴らすのは1ステップ + 停止だけ
		if len(seq) != 2 || seq[1] != rumbleNeutral {
			t.Errorf("%s: want single step + neutral, got %v", name, seq)
		}
	}
	// 離しは押し込みより軽い: 160Hz(LF)を含まない
	if _, lf := ampOf(releaseClick[0]); lf != 0 {
		t.Errorf("release should have no LF amplitude, got idx %d", lf)
	}
	if _, lf := ampOf(pressClick[0]); lf == 0 {
		t.Error("press should have LF amplitude")
	}
}

var t0 = time.Unix(1000, 0)

func at(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

// 一打 → clickStep 後に停止。停止の期限はレポートを待たずに来る
func TestNextRumbleClickTiming(t *testing.T) {
	jc := &JoyCon{}
	if _, ok := jc.nextRumble(at(0)); ok {
		t.Fatal("idle controller should not send")
	}
	if _, ok := jc.nextDue(at(0)); ok {
		t.Fatal("idle controller should have nothing due")
	}
	jc.ClickPress()
	if got, ok := jc.nextRumble(at(0)); !ok || got != pressClick[0] {
		t.Fatalf("press step = %v,%v", got, ok)
	}
	// 停止の期限は一打から clickStep 後 (レポートが途切れてもタイマーで送れる)
	if due, ok := jc.nextDue(at(0)); !ok || due != clickStep {
		t.Errorf("stop due = %v,%v want %v", due, ok, clickStep)
	}
	// 塊で届いた直後のレポートでは送らない
	if _, ok := jc.nextRumble(at(1)); ok {
		t.Error("write within minWriteInterval should be held")
	}
	if got, ok := jc.nextRumble(at(15)); !ok || got != rumbleNeutral {
		t.Errorf("stop = %v,%v", got, ok)
	}
	if _, ok := jc.nextRumble(at(100)); ok {
		t.Error("should be idle after sequence ends")
	}
}

// 「押す→すぐ離す」は待たせずに送り、それ以上の連打はトークンが貯まるまで待たせる
func TestPlayRumbleBurstThenThrottle(t *testing.T) {
	jc := &JoyCon{}
	jc.ClickPress()
	jc.nextRumble(at(0)) // 一打
	jc.ClickRelease()    // 再生中に来た離し
	if got, _ := jc.nextRumble(at(15)); got != rumbleNeutral {
		t.Fatalf("current click should finish with neutral, got %v", got)
	}
	// 離しは休まずにすぐ鳴る (最小間隔だけ空ける)
	if got, ok := jc.nextRumble(at(27)); !ok || got != releaseClick[0] {
		t.Fatalf("release should play right away, got %v,%v", got, ok)
	}
	jc.nextRumble(at(42)) // 停止: ここでトークンを使い切る
	jc.ClickPress()
	jc.ClickRelease() // 間に来たものは最新だけ残る
	due, ok := jc.nextDue(at(42))
	// 4書き込みで使い切り、42ms で 1.4 個補充 → 2個まで残り 0.6 個 = 18ms 待ち
	// 待ち時間は切り上げるので、浮動小数の誤差で 18ms をわずかに超えることがある
	if !ok || due < 18*time.Millisecond || due > 18*time.Millisecond+time.Microsecond {
		t.Fatalf("3rd click should wait for tokens, due=%v,%v want ~18ms", due, ok)
	}
	if _, ok := jc.nextRumble(at(42).Add(due - time.Millisecond)); ok {
		t.Error("should not play before tokens refill")
	}
	if got, ok := jc.nextRumble(at(42).Add(due)); !ok || got != releaseClick[0] {
		t.Errorf("after refill = %v,%v want latest (release) step", got, ok)
	}
}

// 書き込み頻度の上限: 毎ms操作が来ても平均は writeRefill に1回 (+貯めておけるぶん) まで
func TestRumbleWriteRateBounded(t *testing.T) {
	jc := &JoyCon{}
	writes, span := 0, 1000
	for ms := 0; ms < span; ms++ {
		jc.ClickPress()
		if _, ok := jc.nextRumble(at(ms)); ok {
			writes++
		}
	}
	max := int(time.Duration(span)*time.Millisecond/writeRefill) + writeBurst
	if writes > max {
		t.Errorf("writes = %d in %dms, want <= %d", writes, span, max)
	}
}

// dekuNukem rumble_data_table.md の表の行と一致することを確認する
func TestEncodeRumbleMatchesTable(t *testing.T) {
	cases := []struct {
		amp float64
		ha  byte   // byte1 の振幅部分
		la  uint16 // byte2 最上位bit と byte3
	}{
		{0.0, 0x00, 0x0040},
		{0.007843, 0x02, 0x8040},
		{0.133774, 0x26, 0x8049},
		{0.256206, 0x4a, 0x8052},
		{0.596307, 0x98, 0x0066},
		{1.002867, 0xc8, 0x0072},
	}
	for _, c := range cases {
		r := encodeRumble(320, 160, c.amp, c.amp)
		if got := r[1] &^ 0x01; got != c.ha {
			t.Errorf("amp %v: HA=%#02x, want %#02x", c.amp, got, c.ha)
		}
		if got := uint16(r[2]&0x80)<<8 | uint16(r[3]); got != c.la {
			t.Errorf("amp %v: LA=%#04x, want %#04x", c.amp, got, c.la)
		}
	}
}

func TestEncodeRumbleMonotonic(t *testing.T) {
	// 振幅を上げたら、エンコード後の強さも下がってはならない
	prev := -1
	for a := 0.0; a <= 1.0; a += 0.01 {
		r := encodeRumble(320, 160, a, a)
		hi := int(r[1] >> 1)
		li := int(r[3]-0x40)*2 + int(r[2]>>7)
		if hi != li {
			t.Fatalf("amp %v: HF idx %d != LF idx %d", a, hi, li)
		}
		if hi < prev {
			t.Fatalf("amp %v: idx %d < previous %d", a, hi, prev)
		}
		if hi > 100 {
			t.Fatalf("amp %v: idx %d exceeds safe range", a, hi)
		}
		prev = hi
	}
}

func TestActiveSet(t *testing.T) {
	a := newActiveSet()
	if !a.acquire(productIDR) {
		t.Fatal("first acquire should succeed")
	}
	if a.acquire(productIDR) {
		t.Error("second acquire of running controller should fail")
	}
	if !a.acquire(productIDL) {
		t.Error("other controller type should be acquirable")
	}
	a.release(productIDR)
	if !a.acquire(productIDR) {
		t.Error("acquire after disconnect (release) should succeed")
	}
}

// どれか1台の操作で、接続中の全台にクリックが予約される
func TestHubPlaysAll(t *testing.T) {
	h := newHub()
	a, b, gone := &JoyCon{}, &JoyCon{}, &JoyCon{}
	h.add(a)
	h.add(b)
	h.add(gone)
	h.remove(gone) // 切断済み
	h.play(pressClick)
	for name, jc := range map[string]*JoyCon{"a": a, "b": b} {
		if got, ok := jc.nextRumble(at(0)); !ok || got != pressClick[0] {
			t.Errorf("%s: got %v,%v want press step", name, got, ok)
		}
	}
	if _, ok := gone.nextRumble(at(0)); ok {
		t.Error("removed controller should not be played")
	}
}

// 再生予約で入力ループが起こされる (他台の操作でもレポートを待たずに送れる)
func TestPlayRumbleWakesLoop(t *testing.T) {
	jc := &JoyCon{wake: make(chan struct{}, 1)}
	jc.ClickPress()
	jc.ClickRelease() // 2回目は既に起こしてあるので詰まらない
	select {
	case <-jc.wake:
	default:
		t.Fatal("playRumble should signal wake")
	}
}

// timer バイトで欠落と遅延を区別する
func TestLinkStatsLostVsLate(t *testing.T) {
	var s linkStats
	rep := func(timer byte, ms int) { s.observe("x", []byte{0x30, timer}, at(ms)) }
	rep(0, 0)
	rep(3, 15)   // 正常
	rep(6, 60)   // 遅延: timer は+3なのに45ms後に届いた
	rep(15, 75)  // 欠落: timer +9 = 2レポート抜け
	rep(254, 90) // 255 を跨ぐ: 15 -> 254 は byte 差で 239。ここでは欠落として数える
	if s.reports != 5 || s.late != 1 {
		t.Errorf("reports=%d late=%d, want 5, 1", s.reports, s.late)
	}
	if s.lost < 2 {
		t.Errorf("lost=%d, want >= 2", s.lost)
	}
	if s.maxGap != 45*time.Millisecond {
		t.Errorf("maxGap=%v", s.maxGap)
	}
}

// TestReplayLog は診断ログの操作 (play) の時刻を送信スケジューラに再生し、メトリクスを出す。
// 実機なしで送信方式の変更を比較するためのもの: HAPJCON_REPLAY=log go test -run TestReplayLog -v
func TestReplayLog(t *testing.T) {
	path := os.Getenv("HAPJCON_REPLAY")
	if path == "" {
		t.Skip("HAPJCON_REPLAY 未指定")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	type play struct {
		at  time.Time
		seq [][4]byte
	}
	var plays []play
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[1] != "play" {
			continue
		}
		ts, err := time.Parse("15:04:05.000000", fields[0])
		if err != nil {
			continue
		}
		seq := pressClick
		if fields[2] == "release" {
			seq = releaseClick
		}
		// 時刻だけのパースは0年になり、ゼロ値 (1年) より前になってしまうので年をずらす
		plays = append(plays, play{ts.AddDate(2000, 0, 0), seq})
	}
	if len(plays) == 0 {
		t.Fatal("play が見つからない")
	}

	// 1ms 刻みで時間を進め、毎ms 送信機会を与える (タイマー駆動のループに相当)
	jc := &JoyCon{}
	var lat []float64
	lost, writes, peak := 0, 0, 0
	var pendingAt time.Time
	secStart := plays[0].at
	pi := 0
	end := plays[len(plays)-1].at.Add(time.Second)
	for now := plays[0].at; now.Before(end); now = now.Add(time.Millisecond) {
		for pi < len(plays) && !plays[pi].at.After(now) {
			if !pendingAt.IsZero() {
				lost++
			}
			jc.playRumble(plays[pi].seq)
			pendingAt = plays[pi].at
			pi++
		}
		if now.Sub(secStart) >= time.Second {
			peak = max(peak, writes)
			writes, secStart = 0, now
		}
		if d, ok := jc.nextRumble(now); ok {
			writes++
			if d != rumbleNeutral && !pendingAt.IsZero() {
				lat = append(lat, float64(now.Sub(pendingAt).Milliseconds()))
				pendingAt = time.Time{}
			}
		}
	}
	slices.Sort(lat)
	q := func(p float64) float64 { return lat[min(len(lat)-1, int(p*float64(len(lat))))] }
	t.Logf("plays=%d latency p50=%.0fms p90=%.0fms p99=%.0fms max=%.0fms lost=%d (%.1f%%) peak writes/s=%d",
		len(plays), q(.5), q(.9), q(.99), lat[len(lat)-1], lost, 100*float64(lost)/float64(len(plays)), peak)
}

// 入力レポートが途絶えたリンクには書き込まず、予約も捨てる
func TestStalledLinkDropsRumble(t *testing.T) {
	jc := &JoyCon{}
	jc.stats.observe("x", []byte{0x30, 0}, at(0))
	if jc.stalled(at(500)) {
		t.Error("500ms silence should not be stalled yet")
	}
	if !jc.stalled(at(1500)) {
		t.Fatal("1.5s silence should be stalled")
	}
	jc.ClickPress()
	jc.dropRumble()
	if _, ok := jc.nextDue(at(1500)); ok {
		t.Error("pending rumble should be dropped")
	}
}

// stickFrameXY は左スティックを中心 (2048,2048) から (dx,dy) 動かしたフレーム
func stickFrameXY(dx, dy int) []byte {
	x, y := 2048+dx, 2048+dy
	f := make([]byte, 12)
	f[0] = 0x30
	f[6] = byte(x & 0xFF)
	f[7] = byte(x>>8)&0x0F | byte(y&0x0F)<<4
	f[8] = byte(y >> 4)
	f[9], f[10], f[11] = 0x00, 0x08, 0x80
	return f
}

func feed(jc *JoyCon, frame []byte, n int) []StickEvent {
	var evs []StickEvent
	for i := 0; i < n; i++ {
		if e := jc.CheckStickEvent(frame); e != StickNone {
			evs = append(evs, e)
		}
	}
	return evs
}

// 離したスティックが戻し閾値の外で止まっても「戻した」になり、次の倒しでまた鳴る
func TestStickRestsOffCenterThenReengages(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrameXY(0, 0))
	if evs := feed(jc, stickFrameXY(600, 0), 10); len(evs) != 1 || evs[0] != StickEngaged {
		t.Fatalf("flick = %v, want [engaged]", evs)
	}
	// バネで戻ったが 0.05 (約100カウント) ずれて止まる
	evs := feed(jc, stickFrameXY(100, 0), stickRestFrames+stickCooldownFrames+5)
	if len(evs) != 1 || evs[0] != StickReleased {
		t.Fatalf("rest off-center = %v, want [released]", evs)
	}
	// 新しい中心から倒せばまた鳴る
	if evs := feed(jc, stickFrameXY(600, 0), 10); len(evs) != 1 || evs[0] != StickEngaged {
		t.Errorf("re-tilt = %v, want [engaged]", evs)
	}
}

// 少しだけ倒して保持しているのは「戻した」にしない
func TestStickSlightHoldStaysEngaged(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrameXY(0, 0))
	evs := feed(jc, stickFrameXY(140, 0), stickLongRestFrames-1)
	if len(evs) != 1 || evs[0] != StickEngaged {
		t.Errorf("slight hold = %v, want only [engaged]", evs)
	}
	// ただし中心付近で約2秒止まっていれば、離したとみなして次の倒しに備える
	if evs := feed(jc, stickFrameXY(140, 0), 2); len(evs) != 1 || evs[0] != StickReleased {
		t.Errorf("long rest = %v, want [released]", evs)
	}
}

// ゆっくり倒しても、中心の追従に吸収されずに鳴る
func TestStickSlowTiltStillEngages(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrameXY(0, 0))
	var evs []StickEvent
	for dx := 0; dx <= 200; dx += 2 { // 1フレーム2カウントずつ (約1.5秒かけて倒す)
		evs = append(evs, feed(jc, stickFrameXY(dx, 0), 1)...)
	}
	if len(evs) != 1 || evs[0] != StickEngaged {
		t.Errorf("slow tilt = %v, want [engaged]", evs)
	}
}

// #1: 少し倒して2秒保持 → (戻し判定で中心を取り直す) → 離して元の中心へ戻る: 押しクリックは鳴らない
func TestStickHeldThenReleasedNoSpuriousPress(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrameXY(0, 0))
	feed(jc, stickFrameXY(140, 0), stickLongRestFrames+1) // engaged → long rest で released
	if evs := feed(jc, stickFrameXY(0, 0), 20); len(evs) != 0 {
		t.Errorf("release to true center = %v, want no events", evs)
	}
	// 中心は元に戻っているので、また倒せば鳴る
	if evs := feed(jc, stickFrameXY(300, 0), 5); len(evs) != 1 || evs[0] != StickEngaged {
		t.Errorf("re-tilt = %v, want [engaged]", evs)
	}
}

// #2: 大きく倒して少し戻した位置で保持 → 離して元の中心へ: 押しクリックは鳴らない
func TestStickEasedBackHoldThenReleased(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrameXY(0, 0))
	feed(jc, stickFrameXY(1600, 0), 10)
	feed(jc, stickFrameXY(200, 0), stickRestFrames+stickCooldownFrames+5)
	// 途中のフレームを経由して戻る (バネの戻り)
	evs := feed(jc, stickFrameXY(100, 0), 1)
	evs = append(evs, feed(jc, stickFrameXY(0, 0), 20)...)
	if len(evs) != 0 {
		t.Errorf("release to true center = %v, want no events", evs)
	}
}

// 取り直しが正しかった場合 (本当に離してずれた位置で止まった): 元の中心方向へ倒しても鳴る
func TestStickProvisionalTiltTowardOldCenterStillEngages(t *testing.T) {
	jc := &JoyCon{}
	jc.Calibrate(stickFrameXY(0, 0))
	feed(jc, stickFrameXY(600, 0), 10)
	feed(jc, stickFrameXY(100, 0), stickRestFrames+stickCooldownFrames+5) // 新しい中心 = 100
	var evs []StickEvent
	for _, x := range []int{60, 0, -100, -300, -600} { // 元の中心 (0) を通り越して倒す
		evs = append(evs, feed(jc, stickFrameXY(x, 0), 1)...)
	}
	evs = append(evs, feed(jc, stickFrameXY(-600, 0), 5)...)
	if len(evs) != 1 || evs[0] != StickEngaged {
		t.Errorf("tilt through old center = %v, want [engaged]", evs)
	}
}
