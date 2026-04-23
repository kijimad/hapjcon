package main

import (
	"fmt"
	"math"
	"os"
	"os/signal"
	"sync"
	"time"

	"github.com/sstallion/go-hid"
)

const (
	vendorID     = 0x057E
	productIDL   = 0x2006 // Joy-Con (L)
	productIDR   = 0x2007 // Joy-Con (R)
	productIDPro = 0x2009 // Pro Controller
)

var rumbleNeutral = [4]byte{0x00, 0x01, 0x40, 0x40}

// スティックの閾値 (中心からの距離、0.0-1.0)
const stickThreshold = 0.4

type JoyCon struct {
	dev          *hid.Device
	name         string
	packetNum    byte
	prevButton   [3]byte
	stickEngaged bool
	stickCenterL [2]float64
	stickCenterR [2]float64
	calibrated   bool
}

var controllerTypes = []struct {
	pid  uint16
	name string
}{
	{productIDR, "Joy-Con (R)"},
	{productIDL, "Joy-Con (L)"},
	{productIDPro, "Pro Controller"},
}

func tryOpen(pid uint16) *hid.Device {
	dev, err := hid.OpenFirst(vendorID, pid)
	if err == nil && dev != nil {
		return dev
	}
	return nil
}

func (jc *JoyCon) nextPacket() byte {
	n := jc.packetNum
	jc.packetNum = (jc.packetNum + 1) & 0x0F
	return n
}

func (jc *JoyCon) sendSubcommand(subcmd byte, args ...byte) error {
	buf := make([]byte, 64)
	buf[0] = 0x01
	buf[1] = jc.nextPacket()
	copy(buf[2:6], rumbleNeutral[:])
	copy(buf[6:10], rumbleNeutral[:])
	buf[10] = subcmd
	copy(buf[11:], args)
	_, err := jc.dev.Write(buf)
	return err
}

func (jc *JoyCon) EnableVibration() error {
	err := jc.sendSubcommand(0x48, 0x01)
	time.Sleep(20 * time.Millisecond)
	return err
}

func (jc *JoyCon) SetInputMode(mode byte) error {
	err := jc.sendSubcommand(0x03, mode)
	time.Sleep(20 * time.Millisecond)
	return err
}

func encodeRumble(hfFreq, lfFreq, hfAmp, lfAmp float64) [4]byte {
	hfEnc := int(math.Round(math.Log2(hfFreq/10.0) * 32.0))
	hfFreqVal := (hfEnc - 0x60) * 4

	lfFreqVal := int(math.Round(math.Log2(lfFreq/10.0)*32.0)) - 0x40

	var hfAmpVal int
	if hfAmp <= 0 {
		hfAmpVal = 0
	} else if hfAmp >= 0.23 {
		hfAmpVal = int(math.Round(math.Log2(hfAmp*8.7)*32.0)) * 2
	} else if hfAmp >= 0.12 {
		hfAmpVal = int(math.Round(math.Log2(hfAmp*17.0)*16.0))*2 + 0x40
	} else {
		hfAmpVal = int(math.Round(math.Log2(hfAmp*17.0) * 16.0))
	}

	var lfAmpVal int
	if lfAmp <= 0 {
		lfAmpVal = 0x0040
	} else if lfAmp >= 0.23 {
		enc := int(math.Round(math.Log2(lfAmp*8.7) * 32.0))
		lfAmpVal = (enc << 1) + 0x0040
	} else if lfAmp >= 0.12 {
		enc := int(math.Round(math.Log2(lfAmp*17.0) * 16.0))
		lfAmpVal = (enc << 1) + 0x0040
	} else {
		enc := int(math.Round(math.Log2(lfAmp*17.0) * 16.0))
		lfAmpVal = enc + 0x0040
	}

	b0 := byte(hfFreqVal & 0xFF)
	b1 := byte((hfAmpVal & 0xFE) | ((hfFreqVal >> 8) & 0x01))
	b2 := byte((lfFreqVal & 0x7F) | (((lfAmpVal >> 8) & 0x01) << 7))
	b3 := byte(lfAmpVal & 0xFF)

	return [4]byte{b0, b1, b2, b3}
}

func (jc *JoyCon) SendRumble(hfFreq, lfFreq, hfAmp, lfAmp float64) error {
	rumble := encodeRumble(hfFreq, lfFreq, hfAmp, lfAmp)
	buf := make([]byte, 64)
	buf[0] = 0x10
	buf[1] = jc.nextPacket()
	copy(buf[2:6], rumble[:])
	copy(buf[6:10], rumble[:])
	_, err := jc.dev.Write(buf)
	return err
}

func (jc *JoyCon) sendRumbleRaw(data [4]byte) {
	buf := make([]byte, 64)
	buf[0] = 0x10
	buf[1] = jc.nextPacket()
	copy(buf[2:6], data[:])
	copy(buf[6:10], data[:])
	jc.dev.Write(buf)
}

func (jc *JoyCon) ClickDown() {
	jc.sendRumbleRaw([4]byte{0x80, 0xC8, 0xC0, 0x72})
	time.Sleep(35 * time.Millisecond)
	jc.sendRumbleRaw([4]byte{0x80, 0x60, 0xC0, 0x58})
	time.Sleep(15 * time.Millisecond)
	jc.sendRumbleRaw(rumbleNeutral)
}

func (jc *JoyCon) ClickUp() {
	jc.sendRumbleRaw([4]byte{0xA0, 0x88, 0xC6, 0x66})
	time.Sleep(25 * time.Millisecond)
	jc.sendRumbleRaw(rumbleNeutral)
}

func (jc *JoyCon) StickClick() {
	jc.sendRumbleRaw([4]byte{0x80, 0x90, 0xC0, 0x66})
	time.Sleep(25 * time.Millisecond)
	jc.sendRumbleRaw(rumbleNeutral)
}

func (jc *JoyCon) ReadInput() ([]byte, error) {
	buf := make([]byte, 64)
	n, err := jc.dev.ReadWithTimeout(buf, 50)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	return buf[:n], nil
}

type ButtonEvent int

const (
	ButtonNone     ButtonEvent = 0
	ButtonPressed  ButtonEvent = 1
	ButtonReleased ButtonEvent = 2
)

func (jc *JoyCon) CheckButtonEvent(data []byte) ButtonEvent {
	if len(data) < 6 {
		return ButtonNone
	}

	var buttons [3]byte
	switch data[0] {
	case 0x30:
		copy(buttons[:], data[3:6])
	case 0x3F:
		copy(buttons[:], data[1:4])
	default:
		return ButtonNone
	}

	pressed := false
	released := false
	for i := 0; i < 3; i++ {
		newPress := buttons[i] & ^jc.prevButton[i]
		newRelease := jc.prevButton[i] & ^buttons[i]
		if newPress != 0 {
			pressed = true
		}
		if newRelease != 0 {
			released = true
		}
	}
	jc.prevButton = buttons

	if pressed {
		return ButtonPressed
	}
	if released {
		return ButtonReleased
	}
	return ButtonNone
}

type StickEvent int

const (
	StickNone     StickEvent = 0
	StickEngaged  StickEvent = 1
	StickReleased StickEvent = 2
)

func decodeStick(d0, d1, d2 byte) (float64, float64) {
	if d0 == 0 && d1 == 0 && d2 == 0 {
		return -1, -1
	}
	x := float64(uint16(d0) | uint16(d1&0x0F)<<8)
	y := float64(uint16(d1>>4) | uint16(d2)<<4)
	return x, y
}

func (jc *JoyCon) Calibrate(data []byte) {
	if len(data) < 12 || data[0] != 0x30 {
		return
	}
	lx, ly := decodeStick(data[6], data[7], data[8])
	if lx >= 0 {
		jc.stickCenterL = [2]float64{lx, ly}
	}
	rx, ry := decodeStick(data[9], data[10], data[11])
	if rx >= 0 {
		jc.stickCenterR = [2]float64{rx, ry}
	}
	jc.calibrated = true
}

func (jc *JoyCon) CheckStickEvent(data []byte) StickEvent {
	if len(data) < 12 || data[0] != 0x30 || !jc.calibrated {
		return StickNone
	}

	engaged := false

	if lx, ly := decodeStick(data[6], data[7], data[8]); lx >= 0 {
		dx := (lx - jc.stickCenterL[0]) / 2048.0
		dy := (ly - jc.stickCenterL[1]) / 2048.0
		if math.Sqrt(dx*dx+dy*dy) > stickThreshold {
			engaged = true
		}
	}

	if rx, ry := decodeStick(data[9], data[10], data[11]); rx >= 0 {
		dx := (rx - jc.stickCenterR[0]) / 2048.0
		dy := (ry - jc.stickCenterR[1]) / 2048.0
		if math.Sqrt(dx*dx+dy*dy) > stickThreshold {
			engaged = true
		}
	}

	prev := jc.stickEngaged
	jc.stickEngaged = engaged

	if engaged && !prev {
		return StickEngaged
	}
	if !engaged && prev {
		return StickReleased
	}
	return StickNone
}

func (jc *JoyCon) Close() {
	jc.dev.Close()
}

// initController は1台のJoy-Conを初期化する
func initController(jc *JoyCon) error {
	if err := jc.EnableVibration(); err != nil {
		return fmt.Errorf("振動有効化失敗: %w", err)
	}
	if err := jc.SetInputMode(0x30); err != nil {
		return fmt.Errorf("入力モード設定失敗: %w", err)
	}

	// キャリブレーション
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 10; i++ {
		data, err := jc.ReadInput()
		if err == nil && data != nil {
			jc.Calibrate(data)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

// runController は1台のJoy-Conのイベントループを実行する。切断時にreturnする。
func runController(jc *JoyCon, done <-chan struct{}) {
	errStart := time.Time{}
	for {
		select {
		case <-done:
			return
		default:
		}

		data, err := jc.ReadInput()
		if err != nil {
			now := time.Now()
			if errStart.IsZero() {
				errStart = now
			}
			// 3秒間連続でエラーが続いたら切断と判定
			if now.Sub(errStart) > 3*time.Second {
				fmt.Printf("切断: %s\n", jc.name)
				jc.Close()
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		errStart = time.Time{}
		if data == nil {
			continue
		}
		switch jc.CheckButtonEvent(data) {
		case ButtonPressed:
			jc.ClickDown()
		case ButtonReleased:
			jc.ClickUp()
		}
		switch jc.CheckStickEvent(data) {
		case StickEngaged:
			jc.StickClick()
		case StickReleased:
			jc.StickClick()
		}
	}
}

func main() {
	fmt.Println("Joy-Con Haptic Click Feedback")
	fmt.Println("========================================")

	if err := hid.Init(); err != nil {
		fmt.Fprintf(os.Stderr, "HID初期化失敗: %v\n", err)
		os.Exit(1)
	}
	defer hid.Exit()

	fmt.Println("Joy-Conを探しています... (Ctrl+C で終了)")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	done := make(chan struct{})

	// 各product IDごとに接続中かどうか管理
	var mu sync.Mutex
	active := make(map[uint16]bool) // pid -> running

	go func() {
		<-sig
		fmt.Println("\n終了")
		close(done)
	}()

	// 定期的にデバイスをスキャンし、未接続のものがあれば接続する
	for {
		select {
		case <-done:
			return
		default:
		}

		for _, ct := range controllerTypes {
			mu.Lock()
			running := active[ct.pid]
			mu.Unlock()
			if running {
				continue
			}

			dev := tryOpen(ct.pid)
			if dev == nil {
				continue
			}

			jc := &JoyCon{dev: dev, name: ct.name}
			if err := initController(jc); err != nil {
				fmt.Printf("%s: %v\n", ct.name, err)
				jc.Close()
				continue
			}

			cal := "スキップ"
			if jc.calibrated {
				cal = "OK"
			}
			fmt.Printf("接続: %s (キャリブレーション: %s)\n", ct.name, cal)
			jc.ClickDown()

			mu.Lock()
			active[ct.pid] = true
			mu.Unlock()

			go func(jc *JoyCon, pid uint16) {
				runController(jc, done)
				mu.Lock()
				active[pid] = false
				mu.Unlock()
			}(jc, ct.pid)
		}

		// 1秒ごとにスキャン
		select {
		case <-done:
			return
		case <-time.After(1 * time.Second):
		}
	}
}
