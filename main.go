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

// スティックの閾値 (中心からの距離、2048で正規化)。
// 微弱な倒しでも鳴るよう低めにし、中心付近のノイズでバタつかないよう
// 倒し判定と戻し判定を分けるヒステリシスを持たせる。
const (
	stickEngageThreshold  = 0.04 // これを超えたら「倒した」 (約82カウント)
	stickReleaseThreshold = 0.02 // これを下回ったら「戻した」 (約41カウント)

	// 判定が切り替わった後、この入力フレーム数は次の切り替えを保留する。
	// 境界付近のノイズで倒し/戻しが連打されるのを防ぐ (0x30モードは約15ms/フレーム)。
	stickCooldownFrames = 5
)

type JoyCon struct {
	dev           *hid.Device
	name          string
	packetNum     byte
	prevButton    [3]byte
	stickEngaged  bool
	stickCooldown int // 残りの保留フレーム数
	stickCenterL  [2]float64
	stickCenterR  [2]float64
	calibrated    bool
	rumbleSeq     [][4]byte // これから1入力レポートごとに1つずつ送る振動データ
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

// rumbleAmpTable は振幅インデックス(0-100)に対応する実振幅。
// dekuNukem/Nintendo_Switch_Reverse_Engineering rumble_data_table.md の
// 「安全な範囲」の表 (HA 0x00-0xC8) をそのまま写したもの。これより上は LRA を傷めうる。
var rumbleAmpTable = [...]float64{
	0.000000, 0.007843, 0.011823, 0.014061, 0.016720, 0.019885,
	0.023648, 0.028123, 0.033442, 0.039771, 0.047296, 0.056246,
	0.066886, 0.079542, 0.094592, 0.112491, 0.117471, 0.122671,
	0.128102, 0.133774, 0.139697, 0.145882, 0.152341, 0.159085,
	0.166129, 0.173484, 0.181166, 0.189185, 0.197561, 0.206308,
	0.215442, 0.224982, 0.229908, 0.234943, 0.240087, 0.245345,
	0.250715, 0.256206, 0.261816, 0.267549, 0.273407, 0.279394,
	0.285514, 0.291765, 0.298154, 0.304681, 0.311353, 0.318171,
	0.325138, 0.332258, 0.339534, 0.346969, 0.354566, 0.362331,
	0.370265, 0.378372, 0.386657, 0.395124, 0.403777, 0.412619,
	0.421652, 0.430885, 0.440321, 0.449964, 0.459817, 0.469885,
	0.480174, 0.490689, 0.501433, 0.512413, 0.523633, 0.535100,
	0.546816, 0.558790, 0.571027, 0.583530, 0.596307, 0.609365,
	0.622708, 0.636344, 0.650279, 0.664518, 0.679069, 0.693939,
	0.709133, 0.724662, 0.740529, 0.756745, 0.773316, 0.790249,
	0.807554, 0.825237, 0.843307, 0.861772, 0.880643, 0.899928,
	0.919633, 0.939771, 0.960348, 0.981378, 1.002867,
}

// ampIndex は振幅(0.0-1.0)に最も近い表のインデックスを返す。
func ampIndex(amp float64) int {
	if amp <= 0 {
		return 0
	}
	best := 0
	for i, v := range rumbleAmpTable {
		if math.Abs(v-amp) < math.Abs(rumbleAmpTable[best]-amp) {
			best = i
		}
	}
	return best
}

func encodeRumble(hfFreq, lfFreq, hfAmp, lfAmp float64) [4]byte {
	hfEnc := int(math.Round(math.Log2(hfFreq/10.0) * 32.0))
	hfFreqVal := (hfEnc - 0x60) * 4

	lfFreqVal := int(math.Round(math.Log2(lfFreq/10.0)*32.0)) - 0x40

	// 振幅は同じインデックスを HF/LF それぞれの形式で書き込む:
	//   HF: idx*2 (byte1 の上位7bit)
	//   LF: idx の最下位bit → byte2 の最上位bit、idx/2 + 0x40 → byte3
	hi := ampIndex(hfAmp)
	li := ampIndex(lfAmp)

	b0 := byte(hfFreqVal & 0xFF)
	b1 := byte(hi*2) | byte((hfFreqVal>>8)&0x01)
	b2 := byte(lfFreqVal&0x7F) | byte(li&1)<<7
	b3 := byte(li/2 + 0x40)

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

func (jc *JoyCon) sendRumbleRaw(data [4]byte) error {
	buf := make([]byte, 64)
	buf[0] = 0x10
	buf[1] = jc.nextPacket()
	copy(buf[2:6], data[:])
	copy(buf[6:10], data[:])
	_, err := jc.dev.Write(buf)
	return err
}

// playRumble はシーケンスを再生予約する。再生中のものは待たせず上書きする。
func (jc *JoyCon) playRumble(seq [][4]byte) {
	jc.rumbleSeq = seq
}

// nextRumble は今回の入力レポートで送るべき振動データを取り出す。
// 入力ループから1レポートにつき1回だけ呼ぶので、送信は入力レポート周期に揃い、
// 書き込み頻度もレポート周期を超えない。
func (jc *JoyCon) nextRumble() ([4]byte, bool) {
	if len(jc.rumbleSeq) == 0 {
		return [4]byte{}, false
	}
	d := jc.rumbleSeq[0]
	jc.rumbleSeq = jc.rumbleSeq[1:]
	return d, true
}

// Magic Trackpad 風のクリック。
// Joy-ConのLRAは160Hz/320Hz付近で最もよく振れるので、その2つだけを使う。
//
// 各ステップは入力レポート1周期(約15ms)ぶん鳴る。弱い尾を足すとブーンと伸びて
// クリック感が鈍るので、強い1ステップだけ鳴らして即停止し、立ち上がりの急さで衝撃感を出す。
// 長さを詰められないぶん振幅を上げ、余韻が短く聞こえる320Hzをやや強めにする。
//
//	押し込み: 320Hz(輪郭) + 160Hz(胴鳴り) で「コトッ」と芯のある一打
//	離し    : 320Hzだけで「カッ」と軽い一打
var (
	pressClick   = [][4]byte{encodeRumble(320, 160, 0.5, 0.4), rumbleNeutral}
	releaseClick = [][4]byte{encodeRumble(320, 160, 0.25, 0.0), rumbleNeutral}
)

// ClickPress はボタン押下・スティックを倒したときのクリック。
func (jc *JoyCon) ClickPress() {
	jc.playRumble(pressClick)
}

// ClickRelease はボタンを離す・スティックを戻したときの軽いクリック。
func (jc *JoyCon) ClickRelease() {
	jc.playRumble(releaseClick)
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

	// 左右スティックのうち、中心から遠い方の距離で判定する
	dist := 0.0
	if lx, ly := decodeStick(data[6], data[7], data[8]); lx >= 0 {
		dist = math.Max(dist, math.Hypot((lx-jc.stickCenterL[0])/2048.0, (ly-jc.stickCenterL[1])/2048.0))
	}
	if rx, ry := decodeStick(data[9], data[10], data[11]); rx >= 0 {
		dist = math.Max(dist, math.Hypot((rx-jc.stickCenterR[0])/2048.0, (ry-jc.stickCenterR[1])/2048.0))
	}

	threshold := stickEngageThreshold
	if jc.stickEngaged {
		threshold = stickReleaseThreshold
	}
	engaged := dist > threshold

	// 直前に切り替わったばかりなら保留。保留明けに状態が違っていれば、そこで1回だけ鳴らす。
	if jc.stickCooldown > 0 {
		jc.stickCooldown--
		return StickNone
	}
	if engaged == jc.stickEngaged {
		return StickNone
	}
	jc.stickEngaged = engaged
	jc.stickCooldown = stickCooldownFrames
	if engaged {
		return StickEngaged
	}
	return StickReleased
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

// runController は1台のJoy-Conのイベントループを実行する。
// done が閉じられるまで動き続ける (切断検知・再接続はしない)。
func runController(jc *JoyCon, done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		default:
		}

		data, err := jc.ReadInput()
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if data == nil {
			// レポートが途切れても停止データは送り切る
			if d, ok := jc.nextRumble(); ok {
				jc.sendRumbleRaw(d)
			}
			continue
		}
		// 未キャリブレーションなら最初の有効データでキャリブレーション
		if !jc.calibrated && len(data) >= 12 && data[0] == 0x30 {
			jc.Calibrate(data)
		}
		// 押す/倒す は重めの一打、離す/戻す は軽い一打
		switch jc.CheckButtonEvent(data) {
		case ButtonPressed:
			jc.ClickPress()
		case ButtonReleased:
			jc.ClickRelease()
		}
		switch jc.CheckStickEvent(data) {
		case StickEngaged:
			jc.ClickPress()
		case StickReleased:
			jc.ClickRelease()
		}
		// 入力レポートを受け取った直後は送信が最も通りやすい (hid-nintendo.c のコメント)。
		// 検出したその場で送るので、押下からの遅れもほぼ無い。
		if d, ok := jc.nextRumble(); ok {
			jc.sendRumbleRaw(d)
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

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	done := make(chan struct{})

	// 起動時に一度だけ、接続済みのJoy-Conを開く (再接続・再スキャンはしない)
	var wg sync.WaitGroup
	connected := 0
	for _, ct := range controllerTypes {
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

		jc.ClickPress()

		wg.Add(1)
		go func(jc *JoyCon) {
			defer wg.Done()
			runController(jc, done)
			jc.Close()
		}(jc)
		connected++
	}

	if connected == 0 {
		fmt.Println("Joy-Conが見つかりません。先に接続してから起動してください。")
		return
	}

	fmt.Println("動作中... (Ctrl+C で終了)")
	<-sig
	fmt.Println("\n終了")
	close(done)
	wg.Wait()
}
