// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// このファイルは新規のコードである。手順と値は、maimainoue/px4_drv の
// docs/devices/hz2w.md（「ベンダーのドライバーの起動時の通信」
// 「ASIE5606B の確認」「周期的な処理と、機器が消える現象」「閉じる手順」）と、
// IODATA_GV-MVP-HZ2W_HDTV_BDA.sys（v1.07.01.36）の静的解析
// （~/workspace/hz2w-bda-analysis/UNLOCK_ANALYSIS.md）による。

// Package board は GV-MVP/HZ2W の基板の起動・状態維持・終了を扱う。
//
// 手順の概略：cold の機器にファームウェアを送って warm へ再列挙させ、
// 起動時の GPIO を書き、両系統の ASIE5606 のリセットと版確認をし、
// 機器が USB から消えないよう周期的な処理（keepalive）を回し続ける。
// 閉じるときはベンダーのドライバーの閉じる手順を送ってから keepalive を止める。
package board

import (
	"fmt"
	"io"
	"sync"
	"time"

	"rechz2w/internal/asv5211"
	"github.com/musemugi1980/reccommon/usbfs"
)

// USB ID
const (
	// ColdVendor / ColdProduct は、ファームウェアを送る前の USB ID。
	ColdVendor  = 0x1738
	ColdProduct = 0x5211
	// WarmVendor / WarmProduct は、ファームウェアを送ったあとの USB ID。
	WarmVendor  = 0x04bb
	WarmProduct = 0x0526
)

// ColdID は cold の USB ID。
var ColdID = usbfs.ID{Vendor: ColdVendor, Product: ColdProduct}

// WarmID は warm の USB ID。
var WarmID = usbfs.ID{Vendor: WarmVendor, Product: WarmProduct}

// Tuner はチューナー系統の番号（0 か 1）。
type Tuner int

// Tuner ごとのアドレスとチャンネル。
func (t Tuner) cardAddr() uint8 {
	if t == 1 {
		return 0x4c
	}
	return 0x4a
}

func (t Tuner) demodAddr() uint8 {
	if t == 1 {
		return 0x34
	}
	return 0x30
}

func (t Tuner) resetMask() uint8 {
	if t == 1 {
		return 0x80
	}
	return 0x11
}

// CardAddr は ASIE5606 の I2C アドレス（1 系統目 0x4a、2 系統目 0x4c）。
func (t Tuner) CardAddr() uint8 { return t.cardAddr() }

// DemodAddr は復調器の I2C アドレス（1 系統目 0x30、2 系統目 0x34）。
func (t Tuner) DemodAddr() uint8 { return t.demodAddr() }

// ResetMask は ASIE5606 のリセットの GPIO の mask（1 系統目 0x11、2 系統目 0x80）。
func (t Tuner) ResetMask() uint8 { return t.resetMask() }

// Channel は TS のチャンネル番号（チューナー番号と同じ）。
func (t Tuner) Channel() int { return int(t) }

// BulkEndpoint は TS のバルク IN エンドポイント（1 系統目 0x81、2 系統目 0x82）。
func (t Tuner) BulkEndpoint() uint8 { return 0x81 + uint8(t) }

// Board は開いた HZ2W の基板。
type Board struct {
	dev    *usbfs.Device
	bridge *asv5211.Bridge
	tuner  Tuner

	// Sleep は待つ関数（試験で差し替える）。
	Sleep func(time.Duration)
	// Log に書く先があれば、経過を書く。
	Log io.Writer

	keepaliveStop chan struct{}
	keepaliveDone chan struct{}
	keepaliveOnce sync.Once
}

// Bridge は制御転送を送るブリッジ。
func (b *Board) Bridge() *asv5211.Bridge { return b.bridge }

// Device は開いた USB 機器。
func (b *Board) Device() *usbfs.Device { return b.dev }

// Tuner はこの基板で使うチューナー系統。
func (b *Board) Tuner() Tuner { return b.tuner }

func (b *Board) sleep(d time.Duration) {
	if b.Sleep != nil {
		b.Sleep(d)
		return
	}
	time.Sleep(d)
}

// OpenWarm は warm の機器ファイルを開き、インターフェースを取って Board を作る。
// まだ基板の起動はしていない（Open を呼ぶこと）。
func OpenWarm(path string, tuner Tuner) (*Board, error) {
	dev, err := usbfs.Open(path)
	if err != nil {
		return nil, err
	}
	if err := dev.Claim(0); err != nil {
		dev.Close()
		return nil, err
	}
	return &Board{dev: dev, bridge: asv5211.New(dev), tuner: tuner, Log: io.Discard}, nil
}

// UploadFirmware は cold の機器にファームウェアを送る。
// 送ったあと、機器は約 4 秒で再列挙して warm になる。
func UploadFirmware(path, firmwarePath string) error {
	fw, err := asv5211.ReadFirmware(firmwarePath)
	if err != nil {
		return err
	}
	if !fw.Known {
		return fmt.Errorf("ファームウェア %s は既知の版ではない（SHA-256 %s）。起動アドレスが分からないため送らない", firmwarePath, fw.Digest())
	}
	dev, err := usbfs.Open(path)
	if err != nil {
		return err
	}
	defer dev.Close()
	if err := asv5211.UploadFirmwareAt(dev, fw.Image, fw.Index); err != nil {
		return err
	}
	return nil
}

// WaitWarm は warm の機器が現れるのを、timeout まで待つ。
func WaitWarm(timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		paths, err := usbfs.Find(WarmID)
		if err != nil {
			return "", err
		}
		if len(paths) > 0 {
			return paths[0], nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("warm の機器（%s）が %s 待っても現れない", WarmID, timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// CustomerInfo は基板の情報（GetCusInfo、要求 0x0c の 58 バイト）。
// 位置 +0x00 は ae 36（意味は不明）、+0x02 は USB ID（ビッグエンディアン）、
// +0x06 はメーカー名・製品名（各 16 バイト）。
type CustomerInfo struct {
	Raw      []byte
	VendorID uint16
	Product  uint16
	// BoardName は +0x06 からの 3 つの 16 バイトの文字列をつないだもの。
	BoardName string
}

// Open は基板を起動する。起動時の GPIO、ASIE5606 のリセットと版確認まで行い、
// 成功したら keepalive を始める。keepalive を止めると約 20 秒で機器が
// USB から消えるため、Board を使っている間は止めてはいけない。
func (b *Board) Open() (*CustomerInfo, error) {
	br := b.bridge
	// 起動時の GPIO：主を値 0x07、mask 0xfb で、拡張を値 0x0d、mask 0x02 で書く。
	// ファームウェアを送った直後は主が 0xff、拡張が 0x0f。
	if err := br.GPIO(0xfb, 0x07); err != nil {
		return nil, fmt.Errorf("起動時の GPIO（主）: %w", err)
	}
	if err := br.GPIOEx(0x02, 0x0d); err != nil {
		return nil, fmt.Errorf("起動時の GPIO（拡張）: %w", err)
	}
	// GetCusInfo（要求 0x0c、58 バイト）。
	raw, err := br.CustomerInfo()
	if err != nil {
		return nil, fmt.Errorf("基板の情報（GetCusInfo）: %w", err)
	}
	info := &CustomerInfo{Raw: raw}
	if len(raw) >= 6 {
		info.VendorID = uint16(raw[2])<<8 | uint16(raw[3])
		info.Product = uint16(raw[4])<<8 | uint16(raw[5])
	}
	if len(raw) >= 0x36 {
		info.BoardName = string(raw[6:0x36])
	}
	// 要求 0x17（wValue = 2）。ドライバーが起動時に読む。応答は状態 1 に続けて 11 52。
	// .sys 解析では、この応答でデバイスタイプ（[0x15e3] = 0x16 または 0x11）が決まる。
	if _, err := br.SysCtrlRead(0x0002); err != nil {
		return nil, fmt.Errorf("要求 0x17: %w", err)
	}
	// 両系統の ASIE5606 のリセットと版確認。
	if err := b.resetCardIC(); err != nil {
		return nil, err
	}
	// keepalive を始める。
	b.startKeepalive()
	return info, nil
}

// resetCardIC は両系統の ASIE5606 のリセットのパルスを出し、レジスタ 0x09 を読んで
// 版（0x06、B 版）を確認する。選んだチューナーだけでなく両方をリセットする。
// 解除ラウンドは両方のカードにシードを書くため、選んでいない側のカードも
// 起動時に起こしておかないと、ガード付き書き込みが状態 0x00 で失敗する
// （解除を先にする順序では、選局の電源入れ直し・待ち時間がないため）。
func (b *Board) resetCardIC() error {
	for _, t := range []Tuner{0, 1} {
		if err := b.resetOneCardIC(t); err != nil {
			return err
		}
	}
	return nil
}

// resetOneCardIC は 1 系統の ASIE5606 のリセットのパルスを出し、レジスタ 0x09 を読んで
// 版（0x06、B 版）を確認する。
func (b *Board) resetOneCardIC(t Tuner) error {
	br := b.bridge
	mask := t.resetMask()
	for _, step := range []struct {
		value uint8
		wait  time.Duration
	}{
		{0xff, 25 * time.Millisecond},
		{0x00, 25 * time.Millisecond},
		{0xff, 50 * time.Millisecond},
	} {
		if err := br.GPIO(mask, step.value); err != nil {
			return fmt.Errorf("ASIE5606 のリセットのパルス: %w", err)
		}
		b.sleep(step.wait)
	}
	v, ok, err := br.RegRead(t.cardAddr(), 0x09)
	if err != nil {
		// 前回の閉じる手順の後の再オープンで、応答がないことがある（実機で毎回交互に起きた）。
		// 主 GPIO を mask 0xd5 で 0→0xff にしてからリセットのパルスをやり直す。
		if e := br.GPIO(0xd5, 0x00); e == nil && br.GPIO(0xd5, 0xff) == nil {
			for _, v := range []uint8{0xff, 0x00, 0xff} {
				_ = br.GPIO(mask, v)
				b.sleep(40 * time.Millisecond)
			}
			v, ok, err = br.RegRead(t.cardAddr(), 0x09)
		}
	}
	if err != nil {
		return fmt.Errorf("ASIE5606 の版の読み出し: %w", err)
	}
	if !ok {
		return fmt.Errorf("ASIE5606 の版の読み出しが成功と応答されない")
	}
	if v != 0x06 {
		return fmt.Errorf("ASIE5606 の版は %#02x；0x06（B 版）が要る", v)
	}
	return nil
}

// startKeepalive は周期的な処理をバックグラウンドで回し始める。
// 437.5 ms ごとに ASIE5606 のレジスタ 0x04 の読み出し（カードの状態）、
// 6.25 s ごとに要求 0x22 を送る。
func (b *Board) startKeepalive() {
	b.keepaliveStop = make(chan struct{})
	b.keepaliveDone = make(chan struct{})
	go func() {
		defer close(b.keepaliveDone)
		cardTick := time.NewTicker(437500 * time.Microsecond)
		defer cardTick.Stop()
		watchdogTick := time.NewTicker(6250 * time.Millisecond)
		defer watchdogTick.Stop()
		for {
			select {
			case <-b.keepaliveStop:
				return
			case <-cardTick.C:
				if _, _, err := b.bridge.RegRead(b.tuner.cardAddr(), 0x04); err != nil {
					fmt.Fprintf(b.Log, "keepalive: カードの状態の読み出しに失敗: %v\n", err)
				}
			case <-watchdogTick.C:
				if _, err := b.bridge.Send(asv5211.ReqWatchdog, 0, 0, 1); err != nil {
					fmt.Fprintf(b.Log, "keepalive: 要求 0x22（wValue 0）に失敗: %v\n", err)
					continue
				}
				if _, err := b.bridge.Send(asv5211.ReqWatchdog, 1, 0, 1); err != nil {
					fmt.Fprintf(b.Log, "keepalive: 要求 0x22（wValue 1）に失敗: %v\n", err)
				}
			}
		}
	}()
}

// stopKeepalive は周期的な処理を止める。閉じる手順を送ってから呼ぶこと。
func (b *Board) stopKeepalive() {
	b.keepaliveOnce.Do(func() {
		if b.keepaliveStop != nil {
			close(b.keepaliveStop)
			<-b.keepaliveDone
		}
	})
}

// Close はベンダーのドライバーの閉じる手順を送ってから keepalive を止め、
// 機器を閉じる。閉じる手順を送らずに keepalive だけを止めると、
// 20 秒以内に機器が USB から消える。
func (b *Board) Close() error {
	br := b.bridge
	// 1. ストリームの停止（要求 0x07、チャンネル 0 と 1）。
	_ = br.StreamStop(0)
	_ = br.StreamStop(1)
	// 2. 2 系統目のカード側：レジスタ 0x80 = 0、要求 0x21（値 1）。
	_ = br.RegWrite(0x4c, 0x80, 0x00)
	_, _ = br.Send(asv5211.ReqReq21, 1, 0, 0)
	// 3. 1 系統目のカード側：レジスタ 0x80 = 0、0x04 = 0、0x00 = 0。
	_ = br.RegWrite(0x4a, 0x80, 0x00)
	_ = br.RegWrite(0x4a, 0x04, 0x00)
	_ = br.RegWrite(0x4a, 0x00, 0x00)
	// 4. 要求 0x21（値 0）。
	_, _ = br.Send(asv5211.ReqReq21, 0, 0, 0)
	// 5. 主 GPIO：値 0x00、mask 0xd4、続けて値 0x08、mask 0x08。
	_ = br.GPIO(0xd4, 0x00)
	_ = br.GPIO(0x08, 0x08)
	// 6. keepalive を止める。
	b.stopKeepalive()
	if b.dev == nil {
		return nil
	}
	return b.dev.Close()
}
