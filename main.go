package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"strings"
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

// logf は -log 指定時だけ動く診断ログ。既定では何もしない。
var logf = func(string, ...any) {}

// 出力レポート長: ID 1バイト + 本体48バイト (Joy-Con の HID レポートディスクリプタの宣言どおり)。
// 64バイトで送ると無駄な15バイトぶん BT の帯域を食う。
const outputReportLen = 49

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

	// 中心の取り直し。スティックは離しても起動時の中心にぴったりは戻らず、戻し閾値より外で
	// 止まると「倒したまま」扱いになり、次に倒しても鳴らなくなる (実測で数十秒続いた)。
	// そこで「止まっている」かつ「中心付近」なら、その位置を新しい中心とみなす。
	stickRestFrames = 15 // この入力フレーム数 (約225ms) 動かなければ止まっているとみなす
	// 静止の起点からこれ以内なら「動いていない」 (約12カウント、ノイズ込み)。
	// 1フレームごとの差で見ると、ゆっくり倒す動きも「静止」に見えてしまうので起点からの距離で見る。
	stickStillEps = 0.006
	stickRestMax  = 0.12 // 中心から最大これまでの静止位置を「戻った」とみなせる
	// 倒した後の最大距離が静止位置のこの倍以上なら、バネで戻ってきたとみなす。
	// 少しだけ倒して保持している場合 (最大距離 ≒ 静止位置) を「戻した」と誤判定しないため。
	stickSpringRatio = 2.0
	// 小さく倒して離した場合は最大距離が小さく上の比で判定できない。
	// 中心付近でこれだけ (約2秒) 止まっていれば、比に関係なく「戻した」とみなす。
	stickLongRestFrames = 130
	// 静止で中心を取り直した直後は、本当は保持していただけ (後で離して元の中心へ戻る) かもしれない。
	// その疑いがある間、元の中心へ向かう動きは最大この入力フレーム数だけ判定を待ち、
	// 元の中心に戻りきったら中心を元に戻して何も鳴らさない (離したのに押しクリックが鳴るのを防ぐ)。
	stickHomeWaitFrames = 3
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
	stickAnchor   [4]float64 // 静止判定の起点 (左右スティック位置)
	stickStill    int        // 動いていないフレーム数
	stickPeak     float64    // 倒してからの最大距離
	// 静止で取り直す前の中心。stickProvisional の間だけ有効
	stickOldCenterL, stickOldCenterR [2]float64
	stickProvisional                 bool
	stickHomeWait                    int
	calibrated                       bool
	rumbleMu                         sync.Mutex // 他のコントローラの入力からも再生予約されるので保護する
	rumbleSeq                        [][4]byte  // 再生中のシーケンス。1入力レポートごとに1つずつ送る
	rumbleNext                       [][4]byte  // 再生中・休止中に来た次のシーケンス (最新の1つだけ残す)
	lastWrite                        time.Time
	wake                             chan struct{} // 再生予約を入力ループに知らせる (容量1)
	stats                            linkStats     // 診断ログ用の1秒ごとの集計 (入力ループ専用)
	tokens                           float64       // 書き込みに使えるトークン (writeBurst まで)
	tokensAt                         time.Time     // tokens を最後に補充した時刻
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
	buf := make([]byte, outputReportLen)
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

func (jc *JoyCon) sendRumbleRaw(data [4]byte) error {
	buf := make([]byte, outputReportLen)
	buf[0] = 0x10
	buf[1] = jc.nextPacket()
	copy(buf[2:6], data[:])
	copy(buf[6:10], data[:])
	_, err := jc.dev.Write(buf)
	return err
}

// 振動送信のタイミング。
// 基本は入力レポート受信直後に送る (hid-nintendo.c: 受信直後が最も通りやすい)。
// ただし BT はレポートが 30〜50ms 途切れることが頻繁にあり、レポート待ちだと
// 停止が遅れて「長く続く振動」になる。そこで期限が来たらレポートを待たずに送る。
const (
	// 一打の長さ。この時間が経ったらレポートを待たずに停止を送る
	clickStep = 15 * time.Millisecond
	// 書き込み同士の最小間隔。レポートは塊で届くことがあり、その中で書き込みが連続しないようにする
	minWriteInterval = 12 * time.Millisecond
	// 書き込み頻度の上限 (トークンバケット)。BTへの書き込みが詰まると Joy-Con が切断され、
	// 同じアダプタのヘッドホンも途切れる (hid-nintendo も BT では出力間隔を空けている:
	// JC_SUBCMD_RATE_LIMITER_BT_MS)。平均は writeRefill に1回までに抑えつつ、
	// 「押す→すぐ離す」の2クリック (4書き込み) は待たせずに送れるよう writeBurst 回までは貯められる。
	// 固定の休み (旧 45ms) だと素早い離しが最大約60ms遅れていた。
	writeBurst  = 4
	writeRefill = 30 * time.Millisecond
)

// playRumble はシーケンスを再生予約する。空いていれば次の送信機会に即再生し、
// 再生中・休止中なら終わってから鳴らす (間に来たものは最新の1つだけ残す)。
func (jc *JoyCon) playRumble(seq [][4]byte) {
	jc.rumbleMu.Lock()
	defer jc.rumbleMu.Unlock()
	jc.rumbleNext = seq
	// 入力ループを起こす (既に起こしてあれば何もしない)
	select {
	case jc.wake <- struct{}{}:
	default:
	}
}

// nextRumble は時刻 now に送るべき振動データを取り出す。
func (jc *JoyCon) nextRumble(now time.Time) ([4]byte, bool) {
	jc.rumbleMu.Lock()
	defer jc.rumbleMu.Unlock()
	if now.Sub(jc.lastWrite) < minWriteInterval {
		return [4]byte{}, false
	}
	jc.refill(now)
	if len(jc.rumbleSeq) == 0 {
		// 新しいクリックは最後 (停止) まで送れるだけのトークンがあるときだけ始める
		if jc.rumbleNext == nil || jc.tokens < float64(len(jc.rumbleNext)) {
			return [4]byte{}, false
		}
		jc.rumbleSeq, jc.rumbleNext = jc.rumbleNext, nil
	}
	d := jc.rumbleSeq[0]
	jc.rumbleSeq = jc.rumbleSeq[1:]
	jc.lastWrite = now
	jc.tokens--
	return d, true
}

// tokensAt は時刻 now 時点のトークン数を返す (状態は変えない)。ゼロ値の JoyCon は満タン。
// refill と nextDue で計算を共有し、タイマーの予測と実際の判定がずれないようにする。
func (jc *JoyCon) tokensAtTime(now time.Time) float64 {
	if jc.tokensAt.IsZero() {
		return writeBurst
	}
	return min(writeBurst, jc.tokens+float64(now.Sub(jc.tokensAt))/float64(writeRefill))
}

// refill は経過時間ぶんトークンを補充する
func (jc *JoyCon) refill(now time.Time) {
	jc.tokens, jc.tokensAt = jc.tokensAtTime(now), now
}

// dropRumble は予約中の振動を捨てる (届かない相手に溜めないため)
func (jc *JoyCon) dropRumble() {
	jc.rumbleMu.Lock()
	defer jc.rumbleMu.Unlock()
	if len(jc.rumbleSeq) > 0 || jc.rumbleNext != nil {
		logf("%s drop rumble (stalled)", jc.name)
	}
	jc.rumbleSeq, jc.rumbleNext = nil, nil
}

// nextDue は次の送信をレポートを待たずに行うべきまでの時間を返す。予定が無ければ false。
func (jc *JoyCon) nextDue(now time.Time) (time.Duration, bool) {
	jc.rumbleMu.Lock()
	defer jc.rumbleMu.Unlock()
	switch {
	case len(jc.rumbleSeq) > 0:
		return jc.lastWrite.Add(clickStep).Sub(now), true
	case jc.rumbleNext != nil:
		at := jc.lastWrite.Add(minWriteInterval)
		// トークンが足りるまで待つ。切り捨てるとわずかに早く起きて空回りするので切り上げる
		if short := float64(len(jc.rumbleNext)) - jc.tokensAtTime(now); short > 0 {
			at = latest(at, now.Add(time.Duration(math.Ceil(short*float64(writeRefill)))))
		}
		return at.Sub(now), true
	}
	return 0, false
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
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
	pressClick   = [][4]byte{encodeRumble(320, 160, 0.35, 0.28), rumbleNeutral}
	releaseClick = [][4]byte{encodeRumble(320, 160, 0.18, 0.0), rumbleNeutral}
)

// ClickPress はボタン押下・スティックを倒したときのクリック。
func (jc *JoyCon) ClickPress() {
	jc.playRumble(pressClick)
}

// ClickRelease はボタンを離す・スティックを戻したときの軽いクリック。
func (jc *JoyCon) ClickRelease() {
	jc.playRumble(releaseClick)
}

// 入力レポートを待つ最長時間
const readTimeout = 50 * time.Millisecond

// ReadInput は入力レポートを最長 timeout 待つ。タイムアウトは (nil, nil) で、エラー扱いしない。
func (jc *JoyCon) ReadInput(timeout time.Duration) ([]byte, error) {
	buf := make([]byte, 64)
	// timeout は time.Duration。素の 50 だと 50ns = 0ms の非ブロッキング読みになる。
	n, err := jc.dev.ReadWithTimeout(buf, timeout)
	if errors.Is(err, hid.ErrTimeout) {
		return nil, nil
	}
	// Go ランタイムのシグナル (プリエンプション等) で poll が中断されただけなので、エラーにしない。
	// エラー扱いにすると 50ms 寝てしまい、レポート欠落と停止の遅れを招いていた。
	if err != nil && strings.Contains(err.Error(), "Interrupted system call") {
		return nil, nil
	}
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
	if pressed || released {
		logf("%s button % x -> % x", jc.name, jc.prevButton, buttons)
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
	lx, ly := decodeStick(data[6], data[7], data[8])
	rx, ry := decodeStick(data[9], data[10], data[11])
	distOf := func(x, y float64, c [2]float64) float64 {
		if x < 0 {
			return 0 // このスティックは無い (Joy-Con 単体の反対側)
		}
		return math.Hypot((x-c[0])/2048.0, (y-c[1])/2048.0)
	}
	dl, dr := distOf(lx, ly, jc.stickCenterL), distOf(rx, ry, jc.stickCenterR)
	dist := math.Max(dl, dr)

	pos := [4]float64{lx, ly, rx, ry}
	move := math.Max(math.Hypot(pos[0]-jc.stickAnchor[0], pos[1]-jc.stickAnchor[1]),
		math.Hypot(pos[2]-jc.stickAnchor[2], pos[3]-jc.stickAnchor[3])) / 2048.0
	if move <= stickStillEps {
		jc.stickStill++
	} else {
		jc.stickAnchor, jc.stickStill = pos, 0
	}
	if jc.stickEngaged {
		jc.stickPeak = math.Max(jc.stickPeak, dist)
	}

	recenter := func() {
		if lx >= 0 && dl <= stickRestMax {
			jc.stickCenterL = [2]float64{lx, ly}
		}
		if rx >= 0 && dr <= stickRestMax {
			jc.stickCenterR = [2]float64{rx, ry}
		}
	}
	rested := jc.stickStill >= stickRestFrames && dist <= stickRestMax

	if jc.stickCooldown > 0 {
		// 直前に切り替わったばかりなら保留。保留明けに状態が違っていれば、そこで1回だけ鳴らす。
		jc.stickCooldown--
		return StickNone
	}

	sprang := jc.stickPeak >= stickSpringRatio*dist || jc.stickStill >= stickLongRestFrames
	if jc.stickEngaged && rested && dist > stickReleaseThreshold && sprang {
		// 戻し閾値の外で止まった: バネで戻ってきたので「戻した」とし、そこを新しい中心にする
		logf("%s stick recenter dist=%.3f peak=%.3f", jc.name, dist, jc.stickPeak)
		jc.stickOldCenterL, jc.stickOldCenterR = jc.stickCenterL, jc.stickCenterR
		jc.stickProvisional, jc.stickHomeWait = true, 0
		recenter()
		jc.stickEngaged = false
		jc.stickCooldown = stickCooldownFrames
		return StickReleased
	}
	if !jc.stickEngaged && rested && dist > 0 && dist < stickReleaseThreshold {
		// 倒していない間の中心付近のずれを追従する。戻し閾値より外は「倒しかけ」かもしれないので追わない
		recenter()
	}

	if jc.stickProvisional && !jc.stickEngaged {
		distOld := math.Max(distOf(lx, ly, jc.stickOldCenterL), distOf(rx, ry, jc.stickOldCenterR))
		switch {
		case distOld <= stickReleaseThreshold:
			// 元の中心に戻りきった: 取り直しは保持中の誤判定だった。中心を戻し、何も鳴らさない
			logf("%s stick restore center (was held, now released)", jc.name)
			jc.stickCenterL, jc.stickCenterR = jc.stickOldCenterL, jc.stickOldCenterR
			jc.stickProvisional = false
			return StickNone
		case dist > stickEngageThreshold && distOld <= dist && jc.stickHomeWait < stickHomeWaitFrames:
			// 元の中心へ向かっている途中かもしれないので、倒し判定を少しだけ待つ
			jc.stickHomeWait++
			return StickNone
		}
	}

	threshold := stickEngageThreshold
	if jc.stickEngaged {
		threshold = stickReleaseThreshold
	}
	engaged := dist > threshold
	if engaged == jc.stickEngaged {
		return StickNone
	}
	logf("%s stick engaged=%v dist=%.3f", jc.name, engaged, dist)
	jc.stickEngaged = engaged
	jc.stickCooldown = stickCooldownFrames
	if engaged {
		jc.stickPeak = dist
		jc.stickProvisional = false // 新しい中心から実際に倒した: 取り直しは正しかった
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
		data, err := jc.ReadInput(readTimeout)
		if err == nil && data != nil {
			jc.Calibrate(data)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

// 読み込みエラーがこの回数続いたら切断とみなす (約50ms間隔なので約1秒)
const maxReadErrors = 20

// hub は接続中の全コントローラを持ち、どれかの操作で全台にクリックを配る。
// 実際の送信は各コントローラ自身の入力ループが自分のレポート周期に合わせて行う。
type hub struct {
	mu  sync.Mutex
	jcs map[*JoyCon]struct{}
}

func newHub() *hub { return &hub{jcs: map[*JoyCon]struct{}{}} }

func (h *hub) add(jc *JoyCon) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.jcs[jc] = struct{}{}
}

func (h *hub) remove(jc *JoyCon) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.jcs, jc)
}

func (h *hub) play(seq [][4]byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	logf("play %s -> %d controllers", seqName(seq), len(h.jcs))
	for jc := range h.jcs {
		jc.playRumble(seq)
	}
}

func seqName(seq [][4]byte) string {
	if len(seq) == 0 {
		return "empty"
	}
	return stepName(seq[0])
}

func stepName(d [4]byte) string {
	switch d {
	case pressClick[0]:
		return "press"
	case releaseClick[0]:
		return "release"
	case rumbleNeutral:
		return "stop"
	}
	return fmt.Sprintf("% x", d)
}

// この時間入力レポートが来なければ、リンクが止まっているとみなして書き込まない。
// OS が切断と判定するまで (BT の監視タイムアウト) 最大20秒ほどかかり、その間に書き込んでも
// 届かないうえ、アダプタの送信待ちを増やして他の機器 (ヘッドホン等) を巻き込みうる。
const stallTimeout = time.Second

// stalled は入力レポートが stallTimeout 以上途絶えているか
func (jc *JoyCon) stalled(now time.Time) bool {
	return !jc.stats.last.IsZero() && now.Sub(jc.stats.last) > stallTimeout
}

// sendNextRumble は今回のレポートで送るべきものがあれば送る
func (jc *JoyCon) sendNextRumble() {
	now := time.Now()
	if jc.stalled(now) {
		jc.dropRumble()
		return
	}
	d, ok := jc.nextRumble(now)
	if !ok {
		return
	}
	err := jc.sendRumbleRaw(d)
	jc.stats.writes++
	logf("%s write %s err=%v", jc.name, stepName(d), err)
}

// runController は1台のJoy-Conのイベントループを実行する。
// 操作を検出したら h 経由で接続中の全台を鳴らす。
// done が閉じられるか、読み込みエラーが続いて切断とみなすまで動き続ける。
func runController(jc *JoyCon, h *hub, done <-chan struct{}) error {
	// 読み込みは専用 goroutine に任せ、このループは「レポート到着・他台からの再生予約・送信期限」の
	// どれでも即座に動けるようにする。読み込みで最大50ms止まっていると、他台の操作で予約された
	// クリックが次のレポートまで (最大約60ms) 送られず、台ごとに鳴るタイミングがずれていた。
	reports := make(chan readResult, 8)
	stop := make(chan struct{})
	exited := make(chan struct{})
	go jc.readLoop(reports, stop, exited)
	defer func() {
		close(stop)
		<-exited // 読み込み中に Close するとデバイスを解放済みで触ることになるので待つ
	}()

	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	statsTick := time.NewTicker(time.Second)
	defer statsTick.Stop()
	readErrors := 0
	for {
		// 次の送信期限にタイマーを合わせる (Go 1.23+ の Reset は古い発火を捨てる)
		var due <-chan time.Time
		if d, ok := jc.nextDue(time.Now()); ok {
			timer.Reset(max(d, 0))
			due = timer.C
		}

		select {
		case <-done:
			return nil
		case <-jc.wake:
			// 他台 (または自分) の操作で再生予約された: 送れるなら今すぐ送る
			jc.sendNextRumble()
		case <-statsTick.C:
			if jc.stalled(time.Now()) {
				logf("%s stalled (no report for %v)", jc.name, time.Since(jc.stats.last).Round(time.Millisecond))
			}
			jc.stats.flush(jc.name)
		case <-due:
			// 期限が来た送信 (停止など) はレポートを待たずに送る
			jc.sendNextRumble()
		case r := <-reports:
			if r.err != nil {
				logf("%s read error: %v", jc.name, r.err)
				readErrors++
				if readErrors >= maxReadErrors {
					return r.err
				}
				continue
			}
			readErrors = 0
			jc.stats.observe(jc.name, r.data, time.Now())
			jc.handleReport(r.data, h)
			// 入力レポートを受け取った直後は送信が最も通りやすい (hid-nintendo.c のコメント)
			jc.sendNextRumble()
		}
	}
}

// linkStats は入力レポートの届き方を集計する。
// レポート先頭の timer バイト (data[1]) は Joy-Con 側で 5ms ごとに進み、0x30 モードでは
// 1レポートあたり +3 (=15ms)。これで「Joy-Con が送らなかった/届かなかった (欠落)」と
// 「送られたが遅れて届いた (遅延)」を区別できる。
type linkStats struct {
	reports, lost, late, writes int
	maxGap                      time.Duration
	last                        time.Time
	lastTimer                   byte
}

const reportTicks = 3 // 0x30 モードの1レポートあたりの timer 増分

func (s *linkStats) observe(name string, data []byte, now time.Time) {
	if len(data) < 2 || data[0] != 0x30 {
		return
	}
	if !s.last.IsZero() {
		gap := now.Sub(s.last)
		missed := (int(data[1]-s.lastTimer) - reportTicks) / reportTicks
		if missed > 0 {
			s.lost += missed
		}
		if gap > 30*time.Millisecond {
			if missed <= 0 {
				s.late++
			}
			logf("%s report gap %v timer+%d", name, gap.Round(time.Millisecond), data[1]-s.lastTimer)
		}
		s.maxGap = max(s.maxGap, gap)
	}
	s.reports++
	s.last, s.lastTimer = now, data[1]
}

// flush は1秒分の集計をログに出してリセットする。reports=0 なら無音 (レポート途絶)。
func (s *linkStats) flush(name string) {
	logf("%s stats reports=%d lost=%d late=%d maxgap=%v writes=%d",
		name, s.reports, s.lost, s.late, s.maxGap.Round(time.Millisecond), s.writes)
	s.reports, s.lost, s.late, s.writes, s.maxGap = 0, 0, 0, 0, 0
}

type readResult struct {
	data []byte
	err  error
}

// readLoop は入力レポートを読み続けて out に流す。stop で終了し、終了時に exited を閉じる。
func (jc *JoyCon) readLoop(out chan<- readResult, stop <-chan struct{}, exited chan<- struct{}) {
	defer close(exited)
	for {
		select {
		case <-stop:
			return
		default:
		}
		data, err := jc.ReadInput(readTimeout)
		if data == nil && err == nil {
			continue // タイムアウト
		}
		select {
		case out <- readResult{data, err}:
		case <-stop:
			return
		}
		if err != nil {
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// handleReport は入力レポートから操作を検出し、全台にクリックを配る
func (jc *JoyCon) handleReport(data []byte, h *hub) {
	// 未キャリブレーションなら最初の有効データでキャリブレーション
	if !jc.calibrated && len(data) >= 12 && data[0] == 0x30 {
		jc.Calibrate(data)
	}
	// 押す/倒す は重めの一打、離す/戻す は軽い一打
	switch jc.CheckButtonEvent(data) {
	case ButtonPressed:
		h.play(pressClick)
	case ButtonReleased:
		h.play(releaseClick)
	}
	switch jc.CheckStickEvent(data) {
	case StickEngaged:
		h.play(pressClick)
	case StickReleased:
		h.play(releaseClick)
	}
}

// 未接続のコントローラを探しに行く間隔
const scanInterval = time.Second

var errNotFound = errors.New("not found")

// isPresent は指定PIDのデバイスが列挙されるか (開かずに) 調べる
func isPresent(pid uint16) bool {
	found := false
	hid.Enumerate(vendorID, pid, func(*hid.DeviceInfo) error {
		found = true
		return nil
	})
	return found
}

// openController は指定PIDのコントローラを開いて初期化する。見つからなければ errNotFound。
func openController(pid uint16, name string) (*JoyCon, error) {
	dev := tryOpen(pid)
	if dev == nil {
		return nil, errNotFound
	}
	jc := &JoyCon{dev: dev, name: name, wake: make(chan struct{}, 1)}
	if err := initController(jc); err != nil {
		jc.Close()
		return nil, err
	}
	cal := "スキップ"
	if jc.calibrated {
		cal = "OK"
	}
	fmt.Printf("接続: %s (キャリブレーション: %s)\n", name, cal)
	logf("connect %s calibrated=%v", name, jc.calibrated)
	jc.ClickPress()
	return jc, nil
}

// activeSet は動作中のコントローラ(PID)を記録し、同じ種類を二重に開かないようにする
type activeSet struct {
	mu   sync.Mutex
	pids map[uint16]bool
}

func newActiveSet() *activeSet { return &activeSet{pids: map[uint16]bool{}} }

// acquire は未使用なら確保して true を返す
func (a *activeSet) acquire(pid uint16) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pids[pid] {
		return false
	}
	a.pids[pid] = true
	return true
}

func (a *activeSet) release(pid uint16) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.pids, pid)
}

func main() {
	logPath := flag.String("log", "", "診断ログの出力先ファイル (操作検出・振動送信・レポート欠落を記録)")
	flag.Parse()
	if *logPath != "" {
		f, err := os.Create(*logPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ログファイルを開けません: %v\n", err)
			os.Exit(1)
		}
		defer f.Close()
		l := log.New(f, "", log.Ltime|log.Lmicroseconds)
		logf = func(format string, args ...any) { l.Printf(format, args...) }
		fmt.Printf("診断ログ: %s\n", *logPath)
	}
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

	// 後から接続されたJoy-Conも拾えるよう、未接続の種類だけ定期的に開きに行く
	var wg sync.WaitGroup
	active := newActiveSet()
	h := newHub()
	// 接続直後はカーネル(hid_nintendo)も初期化の送信をしている。そこへ重ねて送ると
	// 送信過多でBTが切れうるので、新しく現れたものは次のスキャンまで待ってから開く。
	seen := map[uint16]bool{}
	scan := func(settled bool) {
		for _, ct := range controllerTypes {
			present := isPresent(ct.pid)
			if !present || (!settled && !seen[ct.pid]) {
				seen[ct.pid] = present
				continue
			}
			if !active.acquire(ct.pid) {
				continue // 既に動作中
			}
			jc, err := openController(ct.pid, ct.name)
			if err != nil {
				if err != errNotFound {
					fmt.Printf("%s: %v\n", ct.name, err)
				}
				active.release(ct.pid)
				continue
			}
			wg.Add(1)
			go func(jc *JoyCon, pid uint16) {
				defer wg.Done()
				defer active.release(pid)
				h.add(jc)
				defer h.remove(jc)
				err := runController(jc, h, done)
				jc.Close()
				if err != nil {
					fmt.Printf("切断: %s (%v)\n", jc.name, err)
				}
				logf("disconnect %s err=%v", jc.name, err)
			}(jc, ct.pid)
		}
	}

	scan(true) // 起動時に既に繋がっているものは落ち着いているので即開く
	fmt.Println("動作中... Joy-Conは後から接続しても認識します (Ctrl+C で終了)")
	ticker := time.NewTicker(scanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-sig:
			fmt.Println("\n終了")
			close(done)
			wg.Wait()
			return
		case <-ticker.C:
			scan(false)
		}
	}
}
