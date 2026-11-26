// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// このファイルは新規のコードである。手順と値は、次の資料による。
//   - maimainoue/px4_drv の docs/devices/hz2w.md（「選局 (ホストからの再現)」、
//     実機で 27ch のロックを再現した手順）。
//   - waya0125/recgvmvp の internal/sonylj/isdbt.go（MIT）：
//     TuneISDBT の 9 ステップ、FrequencyCode の丸め式、
//     InitISDBT の復調器初期化表、LockISDBT のロック判定、
//     CNApproxDB の C/N の換算式。復調器初期化表の値は、
//     recgvmvp の SMT-LJ100/101 用の表をそのまま写している。
//     HZ2W の SMT-MJ110 にそのまま使えるかは未検証のため、
//     既定では使うが --skip-demod-init で省略できる。
//   - waya0125/recfriio の internal/ut100b/tuner.go
//     （BSD-2-Clause AND MIT）：選局の前後の 0x1c/0x1e/0x1f の扱い。

// Package frontend は、TC90522 系と推定される復調器と
// Sony SMT-MJ110 チューナーの選局を扱う。
//
// 復調器の型番は未確定である（レジスタの値の読み出しで TC90522 の値と
// 確認できたものはない）。読み書きは、生 I2C（論理ターゲット 0xf0）経由で行う。
// 0x02 の論理ターゲットでは復調器は見えない。
//
// 注意：生 I2C の読み出しは、レジスタ番号と同じ値が返り、2 バイト目は常に
// 0xa2 になるという、通常のレジスタ表ではない応答が記録されている
// （hz2w.md「実機での応答」）。ただし起動時の GPIO にした条件での選局では、
// レジスタ 0x80 = 0x00、0xb0 = 0xa9 というロックの値が読めている。
// 読み出しの形式が未解明であることは、設計上の未解決点として NOTES.md に書いた。
package frontend

import (
	"fmt"
	"io"
	"time"

	"rechz2w/internal/asv5211"
)

// 生 I2C の論理ターゲット。書き込みの先頭バイトを I2C の 8 ビットアドレスとして扱う。
const rawI2CTarget = 0xf0

// チューナーの I2C アドレス（復調器レジスタ 0xfe の中継の先）。
const tunerAddr = 0xc0

// 復調器のレジスタ
const (
	regAGC1     = 0x01
	reg1C       = 0x1c
	reg1E       = 0x1e
	reg1F       = 0x1f
	regAGC23    = 0x23
	regAGC25    = 0x25
	regCNRaw    = 0x8b // C/N の生の値（0x8b〜0x8d の 24 ビット）
	regLock80   = 0x80
	regLockB0   = 0xb0
	regRepeater = 0xfe // ここに書くと、続くバイトがチューナーへ中継される
)

// チューナーのレジスタ
const (
	tunerControl = 0x11 // 0 にしてから周波数を書き、2 で選局を始める
	tuner13      = 0x13 // 選局のたびに 0x15
	tunerFreqLo  = 0x14 // 周波数（1/64 MHz 単位）の下位
	tunerFreqHi  = 0x15 // 上位
)

// Frontend は復調器＋チューナーの 1 系統。
type Frontend struct {
	bridge *asv5211.Bridge
	// DemodAddr は復調器の I2C アドレス（1 系統目 0x30、2 系統目 0x34）。
	DemodAddr uint8

	// SkipDemodInit が真なら、復調器初期化表を送らない。
	// recgvmvp の SMT-LJ100/101 用の表を HZ2W の SMT-MJ110 に使うことは
	// 未検証のため、省略できるようにしてある。
	SkipDemodInit bool

	// Sleep は待つ関数（試験で差し替える）。
	Sleep func(time.Duration)
	// Log に書く先があれば、経過を書く。
	Log io.Writer
}

// New は Frontend を作る。
func New(bridge *asv5211.Bridge, demodAddr uint8) *Frontend {
	return &Frontend{bridge: bridge, DemodAddr: demodAddr, Log: io.Discard}
}

func (f *Frontend) sleep(d time.Duration) {
	if f.Sleep != nil {
		f.Sleep(d)
		return
	}
	time.Sleep(d)
}

// demodWrite は復調器のレジスタ reg に value を書く（生 I2C 経由）。
func (f *Frontend) demodWrite(reg, value uint8) error {
	return f.bridge.I2CWrite(rawI2CTarget, []byte{f.DemodAddr, reg, value})
}

// demodRead は復調器のレジスタ reg から n バイト読む（生 I2C 経由）。
// [addr, reg] を stop なしで書き、続けて 0x19 で読む。
func (f *Frontend) demodRead(reg uint8, n int) ([]byte, error) {
	return f.bridge.RawI2CWriteRead(rawI2CTarget, []byte{f.DemodAddr, reg}, n)
}

// tunerWrite は復調器レジスタ 0xfe の中継経由で、チューナーのレジスタ reg に value を書く。
func (f *Frontend) tunerWrite(reg, value uint8) error {
	return f.bridge.I2CWrite(rawI2CTarget, []byte{f.DemodAddr, regRepeater, tunerAddr, reg, value})
}

// FrequencyCode は周波数（Hz）を、チューナーに書く 1/64 MHz 単位の値にする。
// recgvmvp の sonylj.FrequencyCode と同じ丸め方：(kHz*64 + 500) / 1000。
func FrequencyCode(hz uint32) uint16 {
	khz := uint64(hz) / 1000
	return uint16((khz*64 + 500) / 1000)
}

// UHFChannelHz は地デジの UHF の物理チャンネル（13〜62）の中心周波数。
// recgvmvp の sonylj.UHFChannelHz と同じ式：473.142857 MHz から 6 MHz おき。
func UHFChannelHz(ch int) (uint32, error) {
	if ch < 13 || ch > 62 {
		return 0, fmt.Errorf("UHF のチャンネルは 13〜62（%d）", ch)
	}
	return uint32(473000000 + 142857 + (ch-13)*6000000), nil
}

// demodInitTable は復調器の初期化表。recgvmvp の sonylj.InitISDBT の
// demodInit（SMT-LJ100/101 用）をそのまま写したもの。
// HZ2W の SMT-MJ110 にそのまま使えるかは未検証。
// 値の一部は HZ2W の BDA ドライバーの初期化とも重なる
// （0x25=0x00、0x23=0x4c、0x01=0x00、0x0f=0x34、0x1c=0x38、0x1e=0xaa、0x1f=0xa8）。
var demodInitTable = [][2]byte{
	{0x01, 0x00}, {0x02, 0x00}, {0x03, 0x00}, {0x04, 0x02},
	{0x05, 0x00}, {0x06, 0x80}, {0x07, 0x00}, {0x08, 0x00},
	{0x0c, 0x00}, {0x0f, 0x34}, {0x11, 0x27}, {0x12, 0x0c},
	{0x13, 0x33}, {0x14, 0x20}, {0x15, 0x40}, {0x16, 0x00},
	{0x17, 0x70}, {0x18, 0x31}, {0x19, 0x13}, {0x1a, 0x31},
	{0x1b, 0x13}, {0x1c, 0x38}, {0x1d, 0xa8}, {0x1e, 0xaa},
	{0x1f, 0xa8}, {0x20, 0x00}, {0x21, 0xff}, {0x22, 0x80},
	{0x23, 0x4c}, {0x24, 0x4c}, {0x25, 0x00}, {0x26, 0x00},
	{0x27, 0x0c}, {0x28, 0x60}, {0x29, 0x6b}, {0x2a, 0x40},
	{0x2b, 0x40}, {0x2c, 0x5a}, {0x2d, 0x05}, {0x2e, 0xff},
	{0x2f, 0x00}, {0x30, 0x20}, {0x31, 0x0d}, {0x32, 0x21},
	{0x34, 0x0f}, {0x38, 0x00}, {0x39, 0xaa}, {0x3a, 0x2d},
	{0x3b, 0x21}, {0x3c, 0x3f}, {0x3d, 0x10}, {0x3e, 0x08},
	{0x3f, 0x0c}, {0x40, 0x0c}, {0x41, 0x00}, {0x42, 0x00},
	{0x43, 0x4f}, {0x44, 0xff}, {0x46, 0x20}, {0x47, 0x00},
	{0x48, 0x90}, {0x49, 0xe6}, {0x4a, 0x02}, {0x4b, 0x80},
	{0x4c, 0x00}, {0x4f, 0x05}, {0x50, 0x00}, {0x51, 0x68},
	{0x52, 0x20}, {0x54, 0x57}, {0x55, 0xf1}, {0x56, 0x20},
	{0x57, 0x70}, {0x5c, 0x50}, {0x5d, 0x00}, {0x5f, 0x80},
	{0x70, 0x38}, {0x71, 0x00}, {0x72, 0x00}, {0x75, 0x02},
	{0x76, 0x00}, {0x77, 0x01}, {0x7c, 0x00}, {0x7d, 0xd2},
	{0xba, 0x00}, {0xbb, 0x00}, {0xbc, 0x00}, {0xc7, 0x00},
	{0xe4, 0xf4}, {0xec, 0x00}, {0xef, 0x01},
}

// DemodInitTable は復調器初期化表のコピー（試験用）。
func DemodInitTable() [][2]byte {
	out := make([][2]byte, len(demodInitTable))
	copy(out, demodInitTable)
	return out
}

// Init は復調器の初期化表を送り、地デジ側を起こす。
// recgvmvp の sonylj.InitISDBT のうち、HZ2W に当てはまる部分だけを使う。
// BS 側の復調・チューナーのスリープは、HZ2W には BS 側がないため送らない。
// チューナーの初期化表（recgvmvp の tunerInit、SMT-LJ100 用）は、
// HZ2W の選局の再現では要らなかったため送らない。
func (f *Frontend) Init() error {
	if f.SkipDemodInit {
		fmt.Fprintln(f.Log, "復調器初期化表を省略する（--skip-demod-init）")
		return nil
	}
	for _, kv := range demodInitTable {
		if err := f.demodWrite(kv[0], kv[1]); err != nil {
			return fmt.Errorf("復調器初期化（0x%02x）: %w", kv[0], err)
		}
	}
	// 地デジ側を起こす（recgvmvp の WakeISDBT の地デジ側だけ）。
	for _, kv := range [][2]byte{{0x0f, 0x34}, {0x1c, 0x38}, {0x1e, 0xa2}, {0x1f, 0x08}} {
		if err := f.demodWrite(kv[0], kv[1]); err != nil {
			return fmt.Errorf("地デジ復調の設定（0x%02x）: %w", kv[0], err)
		}
	}
	return nil
}

// Tune は周波数 hz に選局する。9 ステップは、HZ2W で実機ロックを再現した手順と、
// recgvmvp の sonylj.TuneISDBT の両方で同じものである。
func (f *Frontend) Tune(hz uint32) error {
	if hz < 90000000 || hz > 773000000 {
		return fmt.Errorf("周波数が範囲の外（%d Hz）", hz)
	}
	n := FrequencyCode(hz)
	steps := []struct {
		tuner    bool
		reg, val byte
	}{
		{false, 0x25, 0x00},
		{false, 0x23, 0x4d},
		{true, 0x11, 0x00},
		{true, 0x13, 0x15},
		{true, 0x14, byte(n)},
		{true, 0x15, byte(n >> 8)},
		{true, 0x11, 0x02},
		{false, 0x01, 0x40},
		{false, 0x23, 0x4c},
	}
	for _, s := range steps {
		var err error
		if s.tuner {
			err = f.tunerWrite(s.reg, s.val)
		} else {
			err = f.demodWrite(s.reg, s.val)
		}
		if err != nil {
			return fmt.Errorf("選局の書き込み（reg 0x%02x）: %w", s.reg, err)
		}
	}
	return nil
}

// Lock は復調器がロックしているかを返す（0x80 と 0xb0 を読む）。
// 0x80 は下位 6 ビットがすべて 0、0xb0 は下位 4 ビットが 8 以上のときロックとみなす。
// recgvmvp の sonylj.LockISDBT の現行の条件と同じ。
func (f *Frontend) Lock() (locked bool, r80, rb0 byte, err error) {
	v, err := f.demodRead(regLock80, 1)
	if err != nil {
		return false, 0, 0, err
	}
	r80 = v[0]
	w, err := f.demodRead(regLockB0, 1)
	if err != nil {
		return false, r80, 0, err
	}
	rb0 = w[0]
	return r80&0x3f == 0 && rb0&0x0f >= 8, r80, rb0, nil
}

// WaitLock はロックするまで、250 ms 間隔でポーリングする。
// timeout までにロックしなければ、最後の読み値を添えて失敗を返す。
func (f *Frontend) WaitLock(timeout time.Duration) (r80, rb0 byte, err error) {
	deadline := time.Now().Add(timeout)
	for {
		locked, v80, vb0, err := f.Lock()
		if err != nil {
			return 0, 0, err
		}
		r80, rb0 = v80, vb0
		if locked {
			return r80, rb0, nil
		}
		if time.Now().After(deadline) {
			return r80, rb0, fmt.Errorf("ロックしない（0x80=%#02x 0xb0=%#02x）", r80, rb0)
		}
		f.sleep(250 * time.Millisecond)
	}
}

// CNR は C/N の目安値（dB）と生の値を返す。
// 生値はレジスタ 0x8b〜0x8d の 24 ビットビッグエンディアン。
func (f *Frontend) CNR() (float64, uint32, error) {
	v, err := f.demodRead(regCNRaw, 3)
	if err != nil {
		return 0, 0, err
	}
	raw := uint32(v[0])<<16 | uint32(v[1])<<8 | uint32(v[2])
	return CNRFromRaw(raw), raw, nil
}

// CNRFromRaw は C/N の生の値を dB にする。
// recgvmvp の sonylj.CNApproxDB と同じ換算：32.0 - raw/2000.0、
// 5〜35 dB でクランプ、raw = 0 なら 25.0。
func CNRFromRaw(raw uint32) float64 {
	if raw == 0 {
		return 25.0
	}
	db := 32.0 - float64(raw)/2000.0
	if db < 5.0 {
		db = 5.0
	}
	if db > 35.0 {
		db = 35.0
	}
	return db
}
