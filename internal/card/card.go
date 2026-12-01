// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// このファイルは新規のコードである。手順と値は、maimainoue/px4_drv の
// docs/devices/hz2w.md（「カードインターフェース (ASIE5606B)」）と、
// IODATA_GV-MVP-HZ2W_HDTV_BDA.sys（v1.07.01.36）の静的解析
// （~/workspace/hz2w-bda-analysis/UNLOCK_ANALYSIS.md）による。
// T=1 のフレームの形は ISO 7816-3 による。

// Package card は ASIE5606B（GV-MVP/HZ2W の B-CAS カードの IC）の
// T=1 カード操作を扱う。1 系統目（0x4a）のみが B-CAS スロットに
// つながっているとみられる。2 系統目（0x4c）は版は読めるが、
// カードの検出も電源も得られない。
package card

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"time"

	"rechz2w/internal/asv5211"
)

// ASIE5606 のレジスタ
const (
	regCtrl     = 0x00 // 制御
	regLen      = 0x02 // 命令のフレーム長（送信時）
	regRespLen  = 0x03 // 応答の長さ
	regStatus   = 0x04 // カードの有無と電源
	regTSMode   = 0x05 // TS の暗号の方式
	regIdentity = 0x09 // 版
	regBuffer   = 0x40 // カードのバッファ（0x40〜0x7f が 1 ページ）
	regPage     = 0x3a // バッファのページ切り替え
	reg38       = 0x38 // 命令の送信で 0 にする
	reg39       = 0x39 // ポーリングで読む
	reg80       = 0x80 // 閉じるときに 0 にする
	reg01       = 0x01 // 命令の送信で 0x01（平文で書く）
)

// Card は ASIE5606 の 1 系統。
type Card struct {
	bridge *asv5211.Bridge
	// Addr は ASIE5606 の I2C アドレス（1 系統目 0x4a、2 系統目 0x4c）。
	Addr byte
	// ResetMask はリセットの GPIO の mask（1 系統目 0x11、2 系統目 0x80）。
	ResetMask byte

	// Sleep は待つ関数（試験で差し替える）。
	Sleep func(time.Duration)
	// Log に書く先があれば、経過を書く。
	Log io.Writer

	// seqMu は N(S) の順序番号を守る。
	seqMu sync.Mutex
	// seq は次に送る I ブロックの N(S)（0 か 1）。
	// PCB は 0x00（N(S)=0）か 0x40（N(S)=1）になる。
	seq uint8
}

// New は Card を作る。
func New(bridge *asv5211.Bridge, addr, resetMask byte) *Card {
	return &Card{bridge: bridge, Addr: addr, ResetMask: resetMask, Log: io.Discard}
}

func (c *Card) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

// BitReverse は 1 バイトのビット順を反転する（LSB 先頭と MSB 先頭の変換）。
// ASIE5606 のバッファには、ビット順が反転したバイトが入る。
func BitReverse(b byte) byte {
	b = (b&0x55)<<1 | (b&0xaa)>>1
	b = (b&0x33)<<2 | (b&0xcc)>>2
	b = (b&0x0f)<<4 | (b&0xf0)>>4
	return b
}

// BitReverseBytes は各バイトのビット順を反転する。
func BitReverseBytes(in []byte) []byte {
	out := make([]byte, len(in))
	for i, b := range in {
		out[i] = BitReverse(b)
	}
	return out
}

func (c *Card) regRead(reg uint8) (uint8, error) {
	v, _, err := c.bridge.RegRead(c.Addr, reg)
	return v, err
}

func (c *Card) regWrite(reg, value uint8) error {
	return c.bridge.RegWrite(c.Addr, reg, value)
}

func (c *Card) guardedWrite(reg uint8, data []byte) error {
	return c.bridge.GuardedWrite(c.Addr, reg, data)
}

func (c *Card) guardedRead(reg uint8) (uint8, error) {
	return c.bridge.GuardedRead(c.Addr, reg)
}

// Detect はカードがあるかを返す。レジスタ 0x04 が 0x01（カードあり、電源 off）ならある。
func (c *Card) Detect() (bool, error) {
	v, err := c.regRead(regStatus)
	if err != nil {
		return false, err
	}
	return v&0x01 != 0, nil
}

// ResetPulse は ASIE5606 のリセットのパルスを出し、要求 0x23 と 0x21 を送る。
// 電源の入れ直しのときに使う。
func (c *Card) ResetPulse() error {
	for _, step := range []struct {
		value uint8
		wait  time.Duration
	}{
		{0xff, 25 * time.Millisecond},
		{0x00, 25 * time.Millisecond},
		{0xff, 50 * time.Millisecond},
	} {
		if err := c.bridge.GPIO(c.ResetMask, step.value); err != nil {
			return fmt.Errorf("ASIE5606 のリセットのパルス: %w", err)
		}
		c.sleep(step.wait)
	}
	if _, err := c.bridge.Send(asv5211.ReqReq23, uint16(c.Addr), 0, 0); err != nil {
		return fmt.Errorf("要求 0x23: %w", err)
	}
	if _, err := c.bridge.Send(asv5211.ReqReq21, 0x0100, 0, 0); err != nil {
		return fmt.Errorf("要求 0x21: %w", err)
	}
	return nil
}

// channel はこのカードのチューナー番号（1 系統目 0x4a が 0、2 系統目 0x4c が 1）。
func (c *Card) channel() int {
	if c.Addr == 0x4c {
		return 1
	}
	return 0
}

// filterSetup はカード初期化時のフィルタ設定（mAgicTV 起動時の USB キャプチャの記録、
// MTV_START_CAPTURE_ANALYSIS.md §7.2(f)）。
// 0x04 読み・0x05×3・0x0a。チューナー0：(0x0040)→(0x0f40,0x0000)、
// (0x1f41,0x00ff)、(0x1f43,0x00ff)。チューナー1：(0x00c0)→(0x0fc0,0x0000)、
// (0x1fc1,0x00ff)、(0x1fc3,0x00ff)。その後に req 0x0a
// （wValue=0x0000、wLength=1、resp=01）。0x0a の意味は未確定のため、
// まずは値の再現から。0x0a の応答は 1 バイトのため RawSend で読む。
// 0x05 の 1 回目は wIndex=0・2B 応答のため FilterWriteChannel、
// 2・3 回目は wIndex 付きの FilterWriteChannelIndexed を使う。
func (c *Card) filterSetup() error {
	ch := c.channel()
	if _, err := c.bridge.FilterReadChannel(ch, 0x40); err != nil {
		return fmt.Errorf("フィルタの読み出し（0x04）: %w", err)
	}
	if err := c.bridge.FilterWriteChannel(ch, 0x40, 0x0f); err != nil {
		return fmt.Errorf("フィルタの書き込み（0x05、reg 0x40）: %w", err)
	}
	if _, err := c.bridge.FilterWriteChannelIndexed(ch, 0x41, 0x1f, 0x00ff); err != nil {
		return fmt.Errorf("フィルタの書き込み（0x05、reg 0x41）: %w", err)
	}
	if _, err := c.bridge.FilterWriteChannelIndexed(ch, 0x43, 0x1f, 0x00ff); err != nil {
		return fmt.Errorf("フィルタの書き込み（0x05、reg 0x43）: %w", err)
	}
	if _, err := c.bridge.RawSend(asv5211.ReqHighSpeed, 0, 0, 1); err != nil {
		return fmt.Errorf("要求 0x0a: %w", err)
	}
	return nil
}

// PowerOn はカードの電源を入れ、ATR を返す。
// 手順（hz2w.md「カードインターフェース」）：
//  1. 主 GPIO を mask 0xd5 で 0x00、続けて 0xff にする。リセットのパルスを出す。
//     要求 0x23（値 0x004a）・0x21（値 0x0100）を送る。
//     続けてフィルタ設定（0x04 読み・0x05×3・0x0a）をする（キャプチャの記録）。
//  2. レジスタ 0x05 = 0xa0、0x04 = 0x00、0x00 = 0x00 を書き、約 100 ms 待って
//     0x04 を読む（0x01、カードあり）。
//  3. GPIO を値 0xff、mask 0x01 で書く。0x00 = 0x08、0x04 = 0x80 を書き、
//     約 200 ms 待つ。0x00 = 0x09 を書き、約 60 ms 待つ。
//  4. レジスタ 0x39・0x03・0x04 をポーリングする。0x04 が 0x81 になり、
//     0x03 に応答の長さ（ATR は 0x0d）が入る。
//  5. レジスタ 0x40 から 13 バイトを読み、ビットを反転すると ATR になる。
func (c *Card) PowerOn() ([]byte, error) {
	// 1. GPIO とリセット。
	if err := c.bridge.GPIO(0xd5, 0x00); err != nil {
		return nil, fmt.Errorf("GPIO（mask 0xd5、値 0x00）: %w", err)
	}
	if err := c.bridge.GPIO(0xd5, 0xff); err != nil {
		return nil, fmt.Errorf("GPIO（mask 0xd5、値 0xff）: %w", err)
	}
	if err := c.ResetPulse(); err != nil {
		return nil, err
	}
	// 1b. フィルタ設定（0x04 読み・0x05×3・0x0a）。
	if err := c.filterSetup(); err != nil {
		return nil, err
	}
	// 2. 電源投入までの書き込みは、通常の書き込み（0x03）を使う。
	if err := c.regWrite(regTSMode, 0xa0); err != nil {
		return nil, fmt.Errorf("レジスタ 0x05: %w", err)
	}
	if err := c.regWrite(regStatus, 0x00); err != nil {
		return nil, fmt.Errorf("レジスタ 0x04: %w", err)
	}
	if err := c.regWrite(regCtrl, 0x00); err != nil {
		return nil, fmt.Errorf("レジスタ 0x00: %w", err)
	}
	c.sleep(100 * time.Millisecond)
	v, err := c.regRead(regStatus)
	if err != nil {
		return nil, fmt.Errorf("レジスタ 0x04 の読み出し: %w", err)
	}
	if v != 0x01 {
		return nil, fmt.Errorf("カードが検出できない（レジスタ 0x04 は %#02x；0x01 が要る）", v)
	}
	// 3. 電源を入れる。
	if err := c.bridge.GPIO(0x01, 0xff); err != nil {
		return nil, fmt.Errorf("GPIO（mask 0x01、値 0xff）: %w", err)
	}
	if err := c.regWrite(regCtrl, 0x08); err != nil {
		return nil, fmt.Errorf("レジスタ 0x00 = 0x08: %w", err)
	}
	if err := c.regWrite(regStatus, 0x80); err != nil {
		return nil, fmt.Errorf("レジスタ 0x04 = 0x80: %w", err)
	}
	c.sleep(200 * time.Millisecond)
	if err := c.regWrite(regCtrl, 0x09); err != nil {
		return nil, fmt.Errorf("レジスタ 0x00 = 0x09: %w", err)
	}
	c.sleep(60 * time.Millisecond)
	// 4. ATR の長さが入るまでポーリングする。
	atrLen, err := c.waitResponseLength(2 * time.Second)
	if err != nil {
		return nil, fmt.Errorf("ATR の待ち: %w", err)
	}
	// 5. ATR を読む。バッファの読み出しはガード付き。
	atr, err := c.readBuffer(atrLen)
	if err != nil {
		return nil, fmt.Errorf("ATR の読み出し: %w", err)
	}
	return atr, nil
}

// waitResponseLength は、レジスタ 0x04 が 0x81（カードあり、電源 on）に
// なってから、レジスタ 0x03（応答の長さ）が 0 になるまで待つ。
// 電源投入の直後は 0x03 が 0x01、中間の値、ATR の長さの順に増えるため、
// 長さが安定しているだけでは完成を判定できない。ここでは 0x04 が 0x81 で
// 0x03 が 0 ではなく、続けて読んだ 0x03 が同じ値のときに長さとみなす。
func (c *Card) waitResponseLength(timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	var last int = -1
	for {
		v04, err := c.regRead(regStatus)
		if err != nil {
			return 0, err
		}
		if v04 == 0x81 {
			v03, err := c.regRead(regRespLen)
			if err != nil {
				return 0, err
			}
			if v03 != 0 && int(v03) == last {
				return int(v03), nil
			}
			last = int(v03)
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("応答の長さが決まらない（最後の 0x04 は %#02x、0x03 は %d）", v04, last)
		}
		c.sleep(50 * time.Millisecond)
	}
}

// readBuffer はレジスタ 0x40 から n バイトを、ページを切り替えながら読む。
// 64 バイトが 1 ページで、レジスタ 0x3a で切り替える（0 が先頭、1 が次の 64 バイト）。
// 読み出しはガード付きで、読んだ値は 1 バイトごとにビットを反転する。
func (c *Card) readBuffer(n int) ([]byte, error) {
	out := make([]byte, 0, n)
	page := -1
	for i := 0; i < n; i++ {
		p := i / 64
		if p != page {
			if err := c.guardedWrite(regPage, []byte{byte(p)}); err != nil {
				return nil, fmt.Errorf("バッファのページ切り替え（%d）: %w", p, err)
			}
			page = p
		}
		v, err := c.guardedRead(regBuffer + byte(i%64))
		if err != nil {
			return nil, fmt.Errorf("バッファの読み出し（%d バイト目）: %w", i, err)
		}
		out = append(out, BitReverse(v))
	}
	return out, nil
}

// writeBuffer は data をレジスタ 0x40 から、ページを切り替えながら書く。
// 書く値は 1 バイトごとにビットを反転する。書き込みはガード付き。
func (c *Card) writeBuffer(data []byte) error {
	page := -1
	for i, b := range data {
		p := i / 64
		if p != page {
			if err := c.guardedWrite(regPage, []byte{byte(p)}); err != nil {
				return fmt.Errorf("バッファのページ切り替え（%d）: %w", p, err)
			}
			page = p
		}
		if err := c.guardedWrite(regBuffer+byte(i%64), []byte{BitReverse(b)}); err != nil {
			return fmt.Errorf("バッファの書き込み（%d バイト目）: %w", i, err)
		}
	}
	return nil
}

// BuildT1Frame は T=1 のブロック（NAD、PCB、LEN、INF、EDC）を作る。
// EDC は LRC で、NAD から INF までの XOR。
func BuildT1Frame(nad, pcb byte, inf []byte) []byte {
	frame := make([]byte, 0, len(inf)+4)
	frame = append(frame, nad, pcb, byte(len(inf)))
	frame = append(frame, inf...)
	lrc := byte(0)
	for _, b := range frame {
		lrc ^= b
	}
	return append(frame, lrc)
}

// ValidateT1Frame は T=1 のブロックの LRC が合うかを確かめる。
func ValidateT1Frame(frame []byte) bool {
	if len(frame) < 4 {
		return false
	}
	if int(frame[2])+4 != len(frame) {
		return false
	}
	lrc := byte(0)
	for _, b := range frame[:len(frame)-1] {
		lrc ^= b
	}
	return lrc == frame[len(frame)-1]
}

// Exchange は T=1 のブロックを 1 つ送り、応答のブロックを返す。
// 手順（hz2w.md）：0x00 = 0x0c、0x01 = 0x01、0x02 = フレーム長、
// 0x38 = 0、0x3a = 0、0x40 からフレーム（ビットを反転して書く）、
// 最後に 0x00 = 0x0a。0x01 = 0x01 だけは通常の書き込みで、ほかはガード付き。
func (c *Card) Exchange(frame []byte) ([]byte, error) {
	if len(frame) > 128 {
		return nil, fmt.Errorf("T=1 のブロックは 128 バイトまで（%d バイト）", len(frame))
	}
	if err := c.guardedWrite(regCtrl, []byte{0x0c}); err != nil {
		return nil, fmt.Errorf("レジスタ 0x00 = 0x0c: %w", err)
	}
	// 0x01 = 0x01 だけは通常の書き込み。
	if err := c.regWrite(reg01, 0x01); err != nil {
		return nil, fmt.Errorf("レジスタ 0x01 = 0x01: %w", err)
	}
	if err := c.guardedWrite(regLen, []byte{byte(len(frame))}); err != nil {
		return nil, fmt.Errorf("レジスタ 0x02: %w", err)
	}
	if err := c.guardedWrite(reg38, []byte{0x00}); err != nil {
		return nil, fmt.Errorf("レジスタ 0x38: %w", err)
	}
	if err := c.guardedWrite(regPage, []byte{0x00}); err != nil {
		return nil, fmt.Errorf("レジスタ 0x3a: %w", err)
	}
	if err := c.writeBuffer(frame); err != nil {
		return nil, err
	}
	if err := c.guardedWrite(regCtrl, []byte{0x0a}); err != nil {
		return nil, fmt.Errorf("レジスタ 0x00 = 0x0a: %w", err)
	}
	// 応答の長さが入るまで、ベンダーの待ち（約 100〜150 ms）を入れてから読む。
	c.sleep(120 * time.Millisecond)
	respLen, err := c.waitResponseLength(5 * time.Second)
	if err != nil {
		return nil, fmt.Errorf("応答の待ち: %w", err)
	}
	resp, err := c.readBuffer(respLen)
	if err != nil {
		return nil, fmt.Errorf("応答の読み出し: %w", err)
	}
	if !ValidateT1Frame(resp) {
		return resp, fmt.Errorf("応答の LRC が合わない（% x）", resp)
	}
	return resp, nil
}

// IFSRequest は T=1 の S ブロック（IFS の要求、INF = FE）を送る。
func (c *Card) IFSRequest() ([]byte, error) {
	return c.Exchange(BuildT1Frame(0x00, 0xc1, []byte{0xfe}))
}

// nextPCB は次に送る I ブロックの PCB を返す。
// N(S) は 0 と 1 を交互に進む。T=1 では、応答の PCB が
// 送った I ブロックの N(S) と合う（キャプチャで 27/27 確認）。
func (c *Card) nextPCB() byte {
	c.seqMu.Lock()
	defer c.seqMu.Unlock()
	pcb := c.seq << 6
	c.seq ^= 1
	return pcb
}

// SetNextNS は、次に送る I ブロックの N(S) を決める。
// GetSystemKey が INT を送るとき、カウンタはカードの期待する N(S) に
// 合わせてある（成功すれば次はその反対、却下されれば送った N(S) のまま）。
// CW 交換はそのカウンタをそのまま使う（startCWExchange はもう
// SetNextNS(0) を呼ばない）。
func (c *Card) SetNextNS(ns int) {
	c.seqMu.Lock()
	defer c.seqMu.Unlock()
	if ns&1 == 1 {
		c.seq = 1
	} else {
		c.seq = 0
	}
}

// ecmFrame は ECM の APDU（90 34 00 00 1e <30B ECM> 00）を
// T=1 の I ブロックにする。pcb は nextPCB の返す値。
// APDU は 36 バイト（LEN 0x24）で、ブロック全体は 40 バイトになる。
func ecmFrame(ecm []byte, pcb byte) []byte {
	apdu := make([]byte, 0, len(ecm)+6)
	apdu = append(apdu, 0x90, 0x34, 0x00, 0x00, byte(len(ecm)))
	apdu = append(apdu, ecm...)
	apdu = append(apdu, 0x00)
	return BuildT1Frame(0x00, pcb, apdu)
}

// ProcessECM は ECM（30B）をカードに渡し、復号した CW（16B、奇数鍵が先）を返す。
// T=1 の I ブロックで 90 34 の APDU を送る。応答は 29B の I ブロックで、
// INF が `00 15 00 00 08 00` + CW1（奇数、8B）+ CW2（偶数、8B）+ `01` +
// SW `90 00`。CW は recfriio の r[6:22]（INF の 6〜21 バイト目）にあたる。
// SW が 90 00 でない、応答が短い・形がおかしい、PCB が送った N(S) と
// 合わないときはエラーを返す（ゼロの CW を黙って返さない）。
func (c *Card) ProcessECM(ecm []byte) ([16]byte, error) {
	var cw [16]byte
	if len(ecm) != 30 {
		return cw, fmt.Errorf("ECM は 30 バイトのはずが %d バイト", len(ecm))
	}
	pcb := c.nextPCB()
	resp, err := c.Exchange(ecmFrame(ecm, pcb))
	if err != nil {
		return cw, fmt.Errorf("ECM の交換: %w", err)
	}
	if len(resp) != 29 {
		return cw, fmt.Errorf("ECM の応答は 29 バイトのはずが %d バイト（% x）", len(resp), resp)
	}
	if resp[1] != pcb {
		return cw, fmt.Errorf("ECM の応答の PCB が送った N(S) と合わない（送ったのは %#02x、応答は %#02x）", pcb, resp[1])
	}
	if resp[2] != 0x19 {
		return cw, fmt.Errorf("ECM の応答の LEN が 0x19 ではない（%#02x）", resp[2])
	}
	inf := resp[3 : 3+int(resp[2])] // INF は 25 バイト。
	if !bytes.Equal(inf[:6], []byte{0x00, 0x15, 0x00, 0x00, 0x08, 0x00}) {
		return cw, fmt.Errorf("ECM の応答の見出しがおかしい（% x）", inf[:6])
	}
	if inf[22] != 0x01 {
		return cw, fmt.Errorf("ECM の応答の 22 バイト目が 0x01 ではない（%#02x）", inf[22])
	}
	if inf[23] != 0x90 || inf[24] != 0x00 {
		return cw, fmt.Errorf("ECM の応答の SW が 90 00 ではない（%02x %02x）", inf[23], inf[24])
	}
	copy(cw[:], inf[6:22])
	return cw, nil
}

// CardInfo はカード情報の問い合わせ（I ブロック、INF = 90 32 00 00 00）を送る。
// リセット直後の最初の I ブロックで、PCB は 0x00（N(S)=0）に固定する。
// N(S) のカウンタは進めない。解除ラウンドの INT（N(S)=1）のあと、
// カードは次に N(S)=0 を待っている。GetSystemKey がその N(S)=0 で
// INT を送り、成功すればカウンタは N(S)=1 に進む。CW 交換はその
// カウンタをそのまま使う。
func (c *Card) CardInfo() ([]byte, error) {
	return c.Exchange(BuildT1Frame(0x00, 0x00, []byte{0x90, 0x32, 0x00, 0x00, 0x00}))
}

// SystemKeyInfo は INT（90 30）の応答から読んだ初期設定の値。
type SystemKeyInfo struct {
	// SystemKey はシステム鍵（32 バイト）。MULTI2 の鍵スケジュールに入れる。
	SystemKey [32]byte
	// InitCBC は CBC の初期値（8 バイト）。TS パケットごとの CBC の起点。
	InitCBC [8]byte
	// CardID はカードの番号（6 バイト）。診断用。
	CardID uint64
}

// intFrame は INT の APDU（90 30 00 00 00）を T=1 の I ブロックにする。
// pcb は nextPCB の返す値（送る N(S)）。GetSystemKey は、カードの
// 期待する N(S) をカウンタから取る。
func intFrame(pcb byte) []byte {
	return BuildT1Frame(0x00, pcb, []byte{0x90, 0x30, 0x00, 0x00, 0x00})
}

// isRBlock は、ブロックが R ブロック（受信準備・再送の要求）かどうかを返す。
// R ブロックの PCB は 0x80（N(R)=0）か 0x90（N(R)=1）に、
// 下位 2 ビットのエラーコード（00=なし、01=EDC エラー、10=その他の
// エラー）が付いたもの。I ブロック（0x00/0x40、チェイン付きは
// 0x20/0x60）や S ブロック（0xc1 など）とは PCB の上位 2 ビットで区別する。
func isRBlock(frame []byte) bool {
	return len(frame) >= 2 && frame[1]&0xc0 == 0x80
}

// GetSystemKey は INT（90 30）をカードに送り、システム鍵と CBC 初期値を返す。
// 応答の読み方（recfriio internal/bcas/bcas.go connect() と同じ）：
// INF が 57 バイト以上で、r[4:6] が 0x2100、システム鍵が r[16:48]（32B）、
// CBC 初期値が r[48:56]（8B）、カード番号が r[8:14]（6B）。
// T=1 の N(S) について。GetSystemKey を呼ぶ時点の順序は、カード情報の
// 問い合わせ（N(S)=0）→解除ラウンドの INT（BlockWrite、N(S)=1）で、
// カードは次に N(S)=0 を待っている。カウンタも 0 のまま（CardInfo も
// BlockWrite も進めない）なので、nextPCB() で N(S)=0 の INT を送る。
// 成功すればカードは次に N(S)=1 を待ち、カウンタも 1 に進んでいるため、
// 続く CW 交換の最初の ECM は N(S)=1 になる。
// 以前の実装は PCB を 0x40（N(S)=1）に固定し、「再送とみなされて前回の
// INT 応答が返ってくるはず」としていたが、2026-12-01 の実機では
// カードは R ブロック `00 82 00 82`（N(R)=0、エラーコード 2「その他」）
// を返して INT を却下した。このカードは、重複した N(S) を再送ではなく
// 順序エラーとして R ブロックで返す。却下された INT はカードの期待を
// 動かさないので、カウンタを R ブロックの N(R) に戻し、CW 交換が
// カードの期待する N(S) から始まるようにする。チェインは要らない：
// IFS の応答 `00 e1 01 fe 1e` でカードの IFSD は 254 バイトと分かり、
// INT の応答の INF（57 バイト程度）は 1 ブロックに収まる。
// 応答が R ブロックのとき、交換自体が失敗したとき、応答が短い・
// PCB が送った N(S) と合わない・番号が 0x2100 でないときはエラーを返す。
// I ブロックの応答が返ってきた場合（内容の検査で失敗しても）、カードは
// INT を処理したのでカウンタは進んだままにする。失敗しても、呼び出し側は
// 警告だけで MULTI2 なしの録画にすればよい（録画そのものは止めない）。
func (c *Card) GetSystemKey() (SystemKeyInfo, error) {
	var info SystemKeyInfo
	pcb := c.nextPCB()
	resp, err := c.Exchange(intFrame(pcb))
	if err != nil {
		// カードが INT を処理しなかった可能性がある（R ブロックでの
		// 却下を含む）。カウンタを送った N(S) に戻す。
		c.SetNextNS(int(pcb >> 6))
		return info, fmt.Errorf("INT の交換: %w", err)
	}
	if isRBlock(resp) {
		// カードが I ブロックを却下した。R ブロックの N(R) が、カードの
		// 期待する次の N(S)。カウンタをそこに合わせる。
		nr := int((resp[1] >> 4) & 1)
		c.SetNextNS(nr)
		return info, fmt.Errorf("INT をカードが R ブロックで却下した（% x、N(R)=%d、エラーコード %d）", resp, nr, resp[1]&0x03)
	}
	if len(resp) < 4+57 {
		return info, fmt.Errorf("INT の応答は 61 バイト以上のはずが %d バイト（% x）", len(resp), resp)
	}
	if resp[1] != pcb {
		return info, fmt.Errorf("INT の応答の PCB が送った N(S) と合わない（送ったのは %#02x、応答は %#02x）", pcb, resp[1])
	}
	if int(resp[2])+4 != len(resp) {
		return info, fmt.Errorf("INT の応答の LEN（%#02x）と長さ（%d バイト）が合わない", resp[2], len(resp))
	}
	inf := resp[3 : 3+int(resp[2])] // INF は 57 バイト以上。
	if inf[4] != 0x21 || inf[5] != 0x00 {
		return info, fmt.Errorf("INT の応答の番号が 0x2100 ではない（%02x %02x）", inf[4], inf[5])
	}
	copy(info.SystemKey[:], inf[16:48])
	copy(info.InitCBC[:], inf[48:56])
	info.CardID = uint64(inf[8])<<40 | uint64(inf[9])<<32 | uint64(inf[10])<<24 |
		uint64(inf[11])<<16 | uint64(inf[12])<<8 | uint64(inf[13])
	return info, nil
}

// PowerCycle は、電源を入れ直しても ATR が正しく受け取れないときの手順。
// リセットのパルス、要求 0x23、要求 0x21 を送り直してから、もう一度 PowerOn する。
func (c *Card) PowerCycle() ([]byte, error) {
	if err := c.ResetPulse(); err != nil {
		return nil, err
	}
	return c.PowerOn()
}

// Close はカードを閉じる。最後に 0x00 = 0x0c（ガード付き）を書き、
// 約 100 ms 待って、通常の書き込みで 0x80 = 0x00、0x04 = 0x00、0x00 = 0x00 を順に書く。
// レジスタ 0x04 が 0x01（カードあり、電源 off）に戻る。
func (c *Card) Close() error {
	if err := c.guardedWrite(regCtrl, []byte{0x0c}); err != nil {
		return fmt.Errorf("レジスタ 0x00 = 0x0c: %w", err)
	}
	c.sleep(100 * time.Millisecond)
	if err := c.regWrite(reg80, 0x00); err != nil {
		return fmt.Errorf("レジスタ 0x80: %w", err)
	}
	if err := c.regWrite(regStatus, 0x00); err != nil {
		return fmt.Errorf("レジスタ 0x04: %w", err)
	}
	if err := c.regWrite(regCtrl, 0x00); err != nil {
		return fmt.Errorf("レジスタ 0x00: %w", err)
	}
	return nil
}
