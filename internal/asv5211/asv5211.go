// SPDX-License-Identifier: MIT
// Copyright (c) 2026 waya0125
// Copyright (c) 2026 Till0196
// Copyright (c) 2026 musemugi1980
//
// このファイルは、次の 2 つの公開実装を HZ2W 用に組み合わせたものである。
//   - waya0125/recfriio の internal/asv5211/asv5211.go（MIT）：
//     ベンダーリクエストの番号と、レジスタ読み書き・GPIO・I2C 溜め送り・
//     フィルター・ストリーム開始/停止の形。
//   - Till0196/coax の internal/coaxd/usb/bridge/asv5211/asv5211.go・card.go
//     （Apache-2.0 OR GPL-2.0-or-later）：
//     要求 0x1a/0x1b/0x1c のガード付き読み書きと、生 I2C（0x0d/0x0e/0x19）の形。
// HZ2W 固有の部分（生 I2C の論理ターゲット 0xf0、要求 0x13/0x16/0x17/0x18/0x21/0x22/0x23）は
// maimainoue/px4_drv の docs/devices/hz2w.md と、
// IODATA_GV-MVP-HZ2W_HDTV_BDA.sys（v1.07.01.36）の静的解析
// （~/workspace/hz2w-bda-analysis/UNLOCK_ANALYSIS.md）による。

// Package asv5211 は ASICEN ASV5211（GV-MVP/HZ2W の USB ブリッジ）の
// ベンダーリクエストを送る。制御転送は 1 か所の送信関数に集約し、
// 先頭の 5 バイトが「要求番号、wValue、wIndex」になる（.sys 解析の記録と同じ形）。
package asv5211

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// ベンダーリクエスト
const (
	ReqRegRead      = 0x02 // レジスタ読み出し。wValue = addr | reg<<8、wIndex = mode
	ReqRegWrite     = 0x03 // レジスタ書き込み。wValue = addr | reg<<8、wIndex = value。wLength は 2 にする
	ReqFilterRead   = 0x04 // TS フィルターのレジスタ読み出し
	ReqFilterWrite  = 0x05 // TS フィルターのレジスタ書き込み
	ReqStreamStart  = 0x06 // TS の開始後の状態読み。ベンダーでは初回 BULK の後に送る（NOTES.md）
	ReqStreamStop   = 0x07 // TS を止める
	ReqGPIO         = 0x08 // wValue = value | mask<<8
	ReqFilterReset  = 0x09 // TS フィルターのリセット。wValue = channel | mode<<8
	ReqHighSpeed    = 0x0a // USB が高速かを問い合わせるだけ
	ReqCustomerInfo = 0x0c // GetCusInfo
	ReqI2CFill      = 0x0d // I2C の送るバイトを 3 つずつ溜める
	ReqI2CSend      = 0x0e // 溜めたものを送る
	ReqGPIOEx       = 0x10 // 2 つ目の GPIO
	ReqRawI2CRead   = 0x19 // 生 I2C の読み出し。wValue = 論理ターゲット
	ReqNonce        = 0x1a // ガード付き書き込みの使い捨ての値（nonce）16 バイト
	ReqGuardedRead  = 0x1b // ガード付き読み出し。応答は状態・b1・b2 の 3 バイト
	ReqGuardedWrite = 0x1c // ガード付き書き込み
	ReqSysCtrlRead  = 0x17 // システム制御の領域を読む

	// HZ2W の .sys 解析で確認した要求（hz2w.md の記録と照合済み）。
	ReqWrite13  = 0x13 // 1 バイト書き込み。解除関数が使う
	ReqWrite16  = 0x16 // 3 バイトずつの書き込み。解除関数が使う
	ReqWrite18  = 0x18 // 書き込み。初期化時に wValue 下位 0x06 で送られる
	ReqReq21    = 0x21 // カード側の開く・閉じるに使う
	ReqWatchdog = 0x22 // 6.25 秒ごとの keepalive。wValue = 0、続けて 1
	ReqReq23    = 0x23 // カード側のリセットに使う。wValue = 0x004a / 0x004c
)

// requestTypeIn は制御転送の受け取り側の型（ベンダー・機器あて・IN）。
const requestTypeIn = 0xc0

// requestTypeOut は制御転送の送り側の型（ベンダー・機器あて・OUT）。
const requestTypeOut = 0x40

// Timeout は制御転送の待ち時間（ms）。
const Timeout = 1000

// Transport は制御転送を送る先（usbfs.Device。試験では usbdev.Mock）。
type Transport interface {
	Control(requestType, request byte, value, index uint16, data []byte, timeoutMS uint32) (int, error)
}

// Bridge は ASV5211 にリクエストを送る。
type Bridge struct {
	t Transport
	// Trace に書く先があれば、送ったリクエストと答えの先頭 2 バイトを書く。
	Trace io.Writer

	mu    sync.Mutex // 制御転送を直列化する（ファームウェアのメールボックスは 1 つ）
	i2cMu sync.Mutex // 1 回の I2C のやり取りをまとめる（0x0d の溜め送りと 0x0e の間）
}

// New は t に送る Bridge を作る。環境変数 RECHZ2W_USB_TRACE があれば、
// 標準エラーに送ったリクエストの記録を書く。
func New(t Transport) *Bridge {
	b := &Bridge{t: t}
	if os.Getenv("RECHZ2W_USB_TRACE") != "" {
		b.Trace = os.Stderr
	}
	return b
}

// command はリクエストを 1 つ送り、状態バイトを除いた答えを返す。
// 答えの先頭（状態）が 1 でなければ失敗にする。
func (b *Bridge) command(request byte, value, index uint16, dataLength int) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	response := make([]byte, dataLength+1)
	n, err := b.t.Control(requestTypeIn, request, value, index, response, Timeout)
	if err != nil {
		return nil, fmt.Errorf("ASV5211 のリクエスト %#02x（val %#04x idx %#04x）: %w", request, value, index, err)
	}
	if n != len(response) {
		return nil, fmt.Errorf("ASV5211 のリクエスト %#02x は %d バイト返した；%d バイト欲しい", request, n, len(response))
	}
	if b.Trace != nil {
		var d1 byte
		if len(response) > 1 {
			d1 = response[1]
		}
		fmt.Fprintf(b.Trace, "usb req=%02x val=%04x idx=%04x len=%d -> %02x %02x\n", request, value, index, dataLength, response[0], d1)
	}
	if response[0] != 1 {
		return nil, fmt.Errorf("ASV5211 のリクエスト %#02x は状態 %#02x を返した", request, response[0])
	}
	return response[1:], nil
}

// rawCommand はリクエストを 1 つ送り、答えをそのまま返す（状態バイトの検査なし）。
// nonce（0x1a）のように、状態バイトを持たない答えに使う。
func (b *Bridge) rawCommand(request byte, value, index uint16, responseLength int) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	response := make([]byte, responseLength)
	n, err := b.t.Control(requestTypeIn, request, value, index, response, Timeout)
	if err != nil {
		return nil, fmt.Errorf("ASV5211 のリクエスト %#02x（val %#04x idx %#04x）: %w", request, value, index, err)
	}
	if n != len(response) {
		return nil, fmt.Errorf("ASV5211 のリクエスト %#02x は %d バイト返した；%d バイト欲しい", request, n, len(response))
	}
	return response, nil
}

// Send は command の公開版。board・card・frontend から、
// .sys 解析で確認した要求番号を直接送るときに使う。
func (b *Bridge) Send(request byte, value, index uint16, dataLength int) ([]byte, error) {
	return b.command(request, value, index, dataLength)
}

// RawSend は rawCommand の公開版。
func (b *Bridge) RawSend(request byte, value, index uint16, responseLength int) ([]byte, error) {
	return b.rawCommand(request, value, index, responseLength)
}

// RegRead は I2C の機器 addr のレジスタ reg を読む。ok は答えの先頭（状態）が 1 だったか。
func (b *Bridge) RegRead(addr, reg uint8) (value uint8, ok bool, err error) {
	data, err := b.command(ReqRegRead, uint16(addr)|uint16(reg)<<8, 0, 1)
	if err != nil {
		return 0, false, err
	}
	return data[0], true, nil
}

// RegReadMode は RegRead に wIndex の mode を付けたもの（.sys 解析の 0x02、mode=1 の読み出し用）。
func (b *Bridge) RegReadMode(addr, reg uint8, mode uint16) (value uint8, err error) {
	data, err := b.command(ReqRegRead, uint16(addr)|uint16(reg)<<8, mode, 1)
	if err != nil {
		return 0, err
	}
	return data[0], nil
}

// RegWrite は I2C の機器 addr のレジスタ reg に value を書く。
// wLength を 2 にする（hz2w.md：wLength を 1 にすると、書き込みは成功と
// 応答されるがカードの電源が入らない）。
func (b *Bridge) RegWrite(addr, reg, value uint8) error {
	_, err := b.command(ReqRegWrite, uint16(addr)|uint16(reg)<<8, uint16(value), 1)
	return err
}

// RegWrite16 は I2C の機器 addr のレジスタ reg（上位）と reg+1（下位）に
// 16 ビットの値 value を書く（ビッグエンディアン）。
func (b *Bridge) RegWrite16(addr, reg uint8, value uint16) error {
	if err := b.RegWrite(addr, reg, byte(value>>8)); err != nil {
		return err
	}
	return b.RegWrite(addr, reg+1, byte(value))
}

// RegWriteMulti は I2C の機器 addr のレジスタ reg から data を続けて書く
// （レジスタは自動で進む）。coax の writeRegisters と同じ形。
func (b *Bridge) RegWriteMulti(addr, reg uint8, data []byte) error {
	payload := make([]byte, 0, len(data)+1)
	payload = append(payload, reg)
	payload = append(payload, data...)
	return b.I2CWrite(addr, payload)
}

// GPIO は 1 つ目の GPIO の mask のビットを value にする。
func (b *Bridge) GPIO(mask, value uint8) error {
	_, err := b.rawCommand(ReqGPIO, uint16(value)|uint16(mask)<<8, 0, 1)
	return err
}

// GPIOEx は 2 つ目の GPIO の mask のビットを value にする。
func (b *Bridge) GPIOEx(mask, value uint8) error {
	_, err := b.rawCommand(ReqGPIOEx, uint16(value)|uint16(mask)<<8, 0, 1)
	return err
}

// CustomerInfo は状態 1 バイトと 0x39 バイトの基板の情報を読む。
func (b *Bridge) CustomerInfo() ([]byte, error) { return b.command(ReqCustomerInfo, 0, 0, 0x39) }

// SysCtrlRead はシステム制御の領域 addr から読む（状態 1 バイト + 2 バイト）。
func (b *Bridge) SysCtrlRead(addr uint16) ([]byte, error) {
	return b.command(ReqSysCtrlRead, addr, 0, 2)
}

// HighSpeed は USB が高速でつながっているかを問い合わせる。
func (b *Bridge) HighSpeed() ([]byte, error) { return b.command(ReqHighSpeed, 0, 0, 1) }

// I2CWrite は I2C の機器 addr に bytes を送る。ASV5211 に 3 バイトずつ溜めてから送らせる。
// recfriio の asv5211.go と同じ形。
func (b *Bridge) I2CWrite(addr uint8, bytes []byte) error {
	b.i2cMu.Lock()
	defer b.i2cMu.Unlock()
	p := bytes
	offset := 0
	for ; len(p) >= 3; p = p[3:] {
		if _, err := b.command(ReqI2CFill, uint16(p[0])<<8|uint16(offset), uint16(p[2])<<8|uint16(p[1]), len(p[:3])); err != nil {
			return err
		}
		offset += 3
	}
	switch len(p) {
	case 2:
		if _, err := b.command(ReqI2CFill, uint16(p[0])<<8|uint16(offset), uint16(p[1]), 2); err != nil {
			return err
		}
		offset += 2
	case 1:
		if _, err := b.command(ReqI2CFill, uint16(p[0])<<8|uint16(offset), 0, 1); err != nil {
			return err
		}
		offset++
	}
	_, err := b.command(ReqI2CSend, uint16(addr), 0, offset)
	return err
}

// I2CWriteNoStop は I2CWrite と同じだが、送るときに stop を付けない。
// 読み出しの前に [addr, reg] を書くときに使う（coax の bus.write noStop と同じ）。
func (b *Bridge) I2CWriteNoStop(addr uint8, bytes []byte) error {
	b.i2cMu.Lock()
	defer b.i2cMu.Unlock()
	p := bytes
	offset := 0
	for ; len(p) >= 3; p = p[3:] {
		if _, err := b.command(ReqI2CFill, uint16(p[0])<<8|uint16(offset), uint16(p[2])<<8|uint16(p[1]), len(p[:3])); err != nil {
			return err
		}
		offset += 3
	}
	switch len(p) {
	case 2:
		if _, err := b.command(ReqI2CFill, uint16(p[0])<<8|uint16(offset), uint16(p[1]), 2); err != nil {
			return err
		}
		offset += 2
	case 1:
		if _, err := b.command(ReqI2CFill, uint16(p[0])<<8|uint16(offset), 0, 1); err != nil {
			return err
		}
		offset++
	}
	_, err := b.command(ReqI2CSend, uint16(addr)|1<<8, 0, offset)
	return err
}

// RawI2CRead は生 I2C の論理ターゲット target から length バイト読む（要求 0x19）。
// HZ2W では target = 0xf0 で、書き込みの先頭バイトが I2C の 8 ビットアドレスになる。
func (b *Bridge) RawI2CRead(target uint8, length int) ([]byte, error) {
	b.i2cMu.Lock()
	defer b.i2cMu.Unlock()
	return b.command(ReqRawI2CRead, uint16(target), 0, length)
}

// RawI2CWriteRead は生 I2C で write を stop なしで書き、続けて length バイト読む。
// 復調器のレジスタ読み出し（[addr, reg] を書いて 0x19 で読む）に使う。
func (b *Bridge) RawI2CWriteRead(target uint8, write []byte, length int) ([]byte, error) {
	if err := b.I2CWriteNoStop(target, write); err != nil {
		return nil, err
	}
	return b.RawI2CRead(target, length)
}

// FilterReset は TS フィルターのチャンネル channel を mode でリセットする。
func (b *Bridge) FilterReset(channel, mode uint8) error {
	_, err := b.rawCommand(ReqFilterReset, uint16(channel)|uint16(mode)<<8, 0, 1)
	return err
}

// FilterRead は TS フィルター（チャンネル 0）のレジスタ reg を読む。
func (b *Bridge) FilterRead(reg uint8) (uint8, error) {
	data, err := b.command(ReqFilterRead, uint16(reg), 0, 1)
	if err != nil {
		return 0, err
	}
	return data[0], nil
}

// FilterWrite8 は TS フィルターの 8 ビットのレジスタ reg に value を書く。
func (b *Bridge) FilterWrite8(reg, value uint8) error {
	_, err := b.command(ReqFilterWrite, uint16(reg)|uint16(value)<<8, 0, 1)
	return err
}

// FilterWrite16 は TS フィルターの 16 ビットのレジスタ reg（上位）と reg+1（下位）に value を書く。
func (b *Bridge) FilterWrite16(reg uint8, value uint16) error {
	if err := b.FilterWrite8(reg, byte(value>>8)); err != nil {
		return err
	}
	return b.FilterWrite8(reg+1, byte(value))
}

// FilterTableRead は TS フィルターの表を 66B 読む（ストリーム開始時の 0x04）。
// wValue はチャンネル番号を 0x80 ビットで表す（0 が 0x0000、1 が 0x0080）。
// FilterReadChannel と同じ慣習。チューナー0 の 0x0000 は、ログがチューナー1
// （0x0080）のみのため、0x80 ビットを外した推論である。
// 答えは状態 1 バイトを除いた 65 バイト（末尾は 0x0f）。
func (b *Bridge) FilterTableRead(channel int) ([]byte, error) {
	return b.command(ReqFilterRead, uint16(channel)<<7, 0, 65)
}

// FilterWriteIndexed は TS フィルターの 8 ビットのレジスタ reg に value を書く。
// FilterWrite8 と違い、wIndex と 3B の応答（状態＋2 バイト）を送る。
// ベンダーのフィルタ書き込み（0x05）は、wIndex 0x000f / 0x00ff・3B 応答の
// ものがあるため、こちらを使う。wIndex の意味は未確定（§8.5）。
// 答えは状態を除いた 2 バイト（value と wIndex の下位の反響）。
func (b *Bridge) FilterWriteIndexed(reg, value uint8, index uint16) ([]byte, error) {
	return b.command(ReqFilterWrite, uint16(reg)|uint16(value)<<8, index, 2)
}

// FilterWriteChannelIndexed はチャンネル channel のフィルターのレジスタ reg に
// value を、wIndex 付きで書く。チャンネル 1 ではレジスタ番号に 0x80 を立てる。
func (b *Bridge) FilterWriteChannelIndexed(channel int, reg, value uint8, index uint16) ([]byte, error) {
	if channel == 1 {
		reg |= 0x80
	}
	return b.FilterWriteIndexed(reg, value, index)
}

// FilterReadChannel はチャンネル channel のフィルターのレジスタ reg を読む。
// チャンネル 1 ではレジスタ番号に 0x80 を立てる（coax の readCF と同じ）。
func (b *Bridge) FilterReadChannel(channel int, reg uint8) (uint8, error) {
	if channel == 1 {
		reg |= 0x80
	}
	return b.FilterRead(reg)
}

// FilterWriteChannel はチャンネル channel のフィルターのレジスタ reg に value を書く。
func (b *Bridge) FilterWriteChannel(channel int, reg, value uint8) error {
	if channel == 1 {
		reg |= 0x80
	}
	return b.FilterWrite8(reg, value)
}

// StreamStart は TS のチャンネル channel の状態を要求 0x06 で読む。
// ベンダーでは初回 BULK の後に 1 回だけ送っているため、開始命令ではなく
// 開始後の状態読みとみられる（MTV_START_CAPTURE_ANALYSIS.md §6、NOTES.md）。
// ストリーム開始の本体はフィルタ経路（stream.Starter の filterPathStart）で、
// こちらはフィルタ経路の直後に ConfirmStart から 1 回だけ呼ぶ
// （ベンダーでは初回 BULK のあとだが、rechz2w は初回 BULK を受け取った
// ことがないため）。
func (b *Bridge) StreamStart(channel uint8) error {
	_, err := b.rawCommand(ReqStreamStart, uint16(channel), 0, 1)
	return err
}

// StreamStop は TS のチャンネル channel を止める（要求 0x07）。
func (b *Bridge) StreamStop(channel uint8) error {
	_, err := b.rawCommand(ReqStreamStop, uint16(channel), 0, 1)
	return err
}

// guardTable は要求 0x1c のガード付き書き込みで使う固定の表。
// coax の asv5211/card.go と同じ値で、HZ2W の .sys（ファイルオフセット 0x205d0）の
// 値とも完全一致することが静的解析で確認されている。
var guardTable = [16]byte{0x39, 0x72, 0x30, 0xc3, 0xad, 0xd4, 0x46, 0x36, 0xba, 0xe5, 0x5f, 0x48, 0xae, 0x14, 0x06, 0xc1}

// GuardTable はガード表のコピー（試験用）。
func GuardTable() [16]byte { return guardTable }

// Nonce は要求 0x1a でガード付き書き込みの使い捨ての値（nonce）16 バイトを取る。
// 答えに状態バイトは付かない。
func (b *Bridge) Nonce() ([]byte, error) {
	return b.rawCommand(ReqNonce, 0, 0, len(guardTable))
}

// GuardEncodeByte はガード付き書き込みの 1 バイトの符号化をする。
// rechz2w では e = value ^ guard[r&15] ^ nonce[r>>4] を「e」と呼ぶが、
// ベンダーの用語では e は guard ^ nonce のほうで、こちらは masked
// （= plain ^ e）にあたる。MTV_START_CAPTURE_ANALYSIS.md §7.1 参照。
// r は呼び出し側が決める 1 バイト
// （coax では r = offset*0x3b ^ 0xcd、ベンダーはタイマーの値 ^ 0xcd）。
func GuardEncodeByte(value, r byte, nonce []byte) byte {
	return value ^ guardTable[r&0x0f] ^ nonce[r>>4]
}

// GuardDecodeByte はガード付き読み出し（0x1b）の答え b1・b2 から元の値を戻す。
// c = b1 ^ b2、値 = b2 ^ guard[c&15] ^ nonce[c>>4]。
func GuardDecodeByte(b1, b2 byte, nonce []byte) byte {
	c := b1 ^ b2
	return b2 ^ guardTable[c&0x0f] ^ nonce[c>>4]
}

// GuardedWrite は ASIE5606 のレジスタ reg から data を、要求 0x1c で
// 1 バイトずつガード付きで書く。nonce は呼び出しごとに取り直す
// （coax の CardBus.WriteGuarded と同じ）。
// 平文で書いただけでは読むと書いた通り返るが、ストリーム変換は設定されない
// レジスタ（0x10〜0x1f）には、こちらを使わなければならない。
func (b *Bridge) GuardedWrite(addr, reg uint8, data []byte) error {
	b.i2cMu.Lock()
	defer b.i2cMu.Unlock()
	nonce, err := b.rawCommand(ReqNonce, 0, 0, len(guardTable))
	if err != nil {
		return fmt.Errorf("ガード付き書き込みの nonce が取れない: %w", err)
	}
	for offset, value := range data {
		r := byte(offset*0x3b) ^ 0xcd
		e := GuardEncodeByte(value, r, nonce)
		register := reg + byte(offset)
		if _, err := b.command(ReqGuardedWrite, uint16(addr)|uint16(register)<<8,
			uint16(e)|uint16(r^e)<<8, 1); err != nil {
			return fmt.Errorf("ガード付き書き込み（%#02x のレジスタ %#02x）: %w", addr, register, err)
		}
	}
	return nil
}

// GuardedRead は ASIE5606 のレジスタ reg を 1 バイト、要求 0x1b でガード付きで読む。
// パケットの形（wValue = addr | reg<<8）は要求 0x1c からの推測で、実機での確認が要る。
// 応答は 3 バイトで、状態、b1、b2。
func (b *Bridge) GuardedRead(addr, reg uint8) (byte, error) {
	b.i2cMu.Lock()
	defer b.i2cMu.Unlock()
	nonce, err := b.rawCommand(ReqNonce, 0, 0, len(guardTable))
	if err != nil {
		return 0, fmt.Errorf("ガード付き読み出しの nonce が取れない: %w", err)
	}
	data, err := b.command(ReqGuardedRead, uint16(addr)|uint16(reg)<<8, 0, 2)
	if err != nil {
		return 0, err
	}
	return GuardDecodeByte(data[0], data[1], nonce), nil
}

// BlockWrite は ASIE5606 のコマンドブロック書き込み（ドライバーの 0x1e1e7 相当）。
// data をワイヤ形式のまま、reg 0x40〜へ 1 バイトずつガード付きで書く。
// 手順：0x02=長さ（下位バイト）、0x38=(長さ>>8)&1、データ
// （64B ページの先頭では先に 0x3a にページ番号を書く）、0x00=0x0a。
// 0x1e1e7 の末尾の 100ms スリープは、呼び出し側で行う。
// 呼び出し側は、この前に 0x00=0x0c（ガード付き）を書く
// （5B/9B 呼び出しのログの順序。MTV_START_CAPTURE_ANALYSIS.md §5.2）。
// data は 1〜255 バイト。
func (b *Bridge) BlockWrite(addr byte, data []byte) error {
	if len(data) == 0 || len(data) > 255 {
		return fmt.Errorf("ブロック書き込みは 1〜255 バイト（%d バイト）", len(data))
	}
	if err := b.GuardedWrite(addr, 0x02, []byte{byte(len(data))}); err != nil {
		return fmt.Errorf("ブロック書き込みのレジスタ 0x02: %w", err)
	}
	if err := b.GuardedWrite(addr, 0x38, []byte{byte(len(data) >> 8 & 1)}); err != nil {
		return fmt.Errorf("ブロック書き込みのレジスタ 0x38: %w", err)
	}
	page := -1
	for i, v := range data {
		p := i / 64
		if p != page {
			if err := b.GuardedWrite(addr, 0x3a, []byte{byte(p)}); err != nil {
				return fmt.Errorf("ブロック書き込みのページ切り替え（%d）: %w", p, err)
			}
			page = p
		}
		if err := b.GuardedWrite(addr, 0x40+byte(i%64), []byte{v}); err != nil {
			return fmt.Errorf("ブロック書き込み（%d バイト目）: %w", i, err)
		}
	}
	if err := b.GuardedWrite(addr, 0x00, []byte{0x0a}); err != nil {
		return fmt.Errorf("ブロック書き込みのレジスタ 0x00 = 0x0a: %w", err)
	}
	return nil
}

// ReadResponse は ASIE5606 のコマンド応答の読み返し（ドライバーの 0x1e308 相当）。
// reg 0x39/0x03/0x04 を 50ms 間隔で最大 40 回ポーリングし、応答長
// （((0x39&1)<<8)|0x03）が expected 以上で 0x04 の bit0 が 1 になったら、
// reg 0x40〜から応答長バイトをガード付きで読み返す（64B ページ切り替えは
// reg 0x3a。BlockWrite と同じ規則）。
// 読み返した値はワイヤ形式のまま返す（ビット反転はしない。応答の意味が
// 未確定のため、ログの値と同じ形で残す）。
func (b *Bridge) ReadResponse(addr byte, expected int) ([]byte, error) {
	var respLen int
	var r04 byte
	for i := 0; i < 40; i++ {
		r39, err := b.GuardedRead(addr, 0x39)
		if err != nil {
			return nil, fmt.Errorf("応答のポーリング（0x39）: %w", err)
		}
		r03, err := b.GuardedRead(addr, 0x03)
		if err != nil {
			return nil, fmt.Errorf("応答のポーリング（0x03）: %w", err)
		}
		r04, err = b.GuardedRead(addr, 0x04)
		if err != nil {
			return nil, fmt.Errorf("応答のポーリング（0x04）: %w", err)
		}
		respLen = int(r39&1)<<8 | int(r03)
		if r04&1 == 1 && respLen >= expected {
			break
		}
		if i == 39 {
			return nil, fmt.Errorf("応答がそろわない（最後の長さ %d、0x04 は %#02x）", respLen, r04)
		}
		time.Sleep(50 * time.Millisecond)
	}
	out := make([]byte, 0, respLen)
	page := -1
	for i := 0; i < respLen; i++ {
		p := i / 64
		if p != page {
			if err := b.GuardedWrite(addr, 0x3a, []byte{byte(p)}); err != nil {
				return nil, fmt.Errorf("応答のページ切り替え（%d）: %w", p, err)
			}
			page = p
		}
		v, err := b.GuardedRead(addr, 0x40+byte(i%64))
		if err != nil {
			return nil, fmt.Errorf("応答の読み出し（%d バイト目）: %w", i, err)
		}
		out = append(out, v)
	}
	return out, nil
}
