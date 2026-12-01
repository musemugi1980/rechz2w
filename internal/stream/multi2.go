// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// このファイルは新規のコードである。MULTI2 の復号器そのものは
// internal/multi2（arib25 の multi2.c の移植）で、ここでは TS パケットへの
// 配線だけをする。鍵の順序（16B の前半が奇数、後半が偶数）と CBC・OFB の
// 扱いは、recfriio の internal/b25/b25.go process() と同じ。
// チップ（ASIE5606）は CW を中で使って TS を復号しないことが、2026-12-01 の
// 実機で確かめられた（--seed b で CW 交換が成功しても、映像・音声の PID は
// すべて sc=2/3 のままで、ffprobe が H.264 を復号できない）。
// そのためホスト側で MULTI2 を外す。

package stream

import (
	"fmt"
	"io"

	"rechz2w/internal/multi2"
)

// Multi2Decryptor は、TS パケットの放送のスクランブル（MULTI2）を外す。
// システム鍵と CBC 初期値は INT（90 30）でカードから取ったもの。
// CW は、録画中に ECM→CW の交換で変わるため、パケットごとに
// cwFunc（CWExchanger.LatestCW）から最新のものを取る。
// 受信ループの 1 つのゴルーチンからだけ呼ぶこと。
type Multi2Decryptor struct {
	cipher *multi2.Cipher
	cwFunc func() ([16]byte, bool)
	// Log に書く先があれば、経過を書く。
	Log io.Writer

	lastCW [16]byte
	hasCW  bool
	warned bool
}

// NewMulti2Decryptor は、システム鍵（32 バイト）と CBC 初期値（8 バイト）、
// CW を返す関数から Multi2Decryptor を作る。
func NewMulti2Decryptor(systemKey, initCBC []byte, cwFunc func() ([16]byte, bool)) *Multi2Decryptor {
	return &Multi2Decryptor{
		cipher: multi2.New(systemKey, initCBC, 4),
		cwFunc: cwFunc,
		Log:    io.Discard,
	}
}

// DecryptPacket は 188 バイトのパケット p の MULTI2 スクランブルをその場で外す。
// スクランブル制御ビットが 2（偶数鍵）か 3（奇数鍵）で、ペイロードがあるときだけ
// 復号し、制御ビットを 0 にする。復号したら true を返す。
// ペイロードは、4 バイトのヘッダーのあと、適応フィールド（あれば、その長さ分）
// のあとから。CBC はパケットごとに CBC 初期値から始める（recfriio の b25 と同じ）。
// 末尾の 8 バイト未満の部分も OFB で復号する（multi2.Decrypt 参照）。
// sc=0（平文）・ペイロード無し・CW がまだ無いパケットはそのままにして false を返す。
// CW がまだ無いときは、1 回だけ警告を出す（パケットは捨てない）。
func (d *Multi2Decryptor) DecryptPacket(p []byte) bool {
	if len(p) != PacketSize {
		return false
	}
	sc := (p[3] >> 6) & 0x03
	if sc == 0 {
		return false
	}
	afc := (p[3] >> 4) & 0x03
	if afc == 0 || afc == 2 {
		// 予約値、または適応フィールドのみ（ペイロード無し）。
		return false
	}
	off := 4
	if afc == 3 {
		off += 1 + int(p[4]) // 適応フィールド長＋長さの 1 バイト。
		if off >= PacketSize {
			return false
		}
	}
	cw, ok := d.cwFunc()
	if !ok {
		if !d.warned {
			d.warned = true
			log := d.Log
			if log == nil {
				log = io.Discard
			}
			fmt.Fprintln(log, "MULTI2: CW がまだ無いため復号しない（パケットはそのまま出す）。")
		}
		return false
	}
	if !d.hasCW || cw != d.lastCW {
		d.cipher.SetScrambleKey(cw[:])
		d.lastCW = cw
		d.hasCW = true
	}
	d.cipher.Decrypt(int(sc), p[off:])
	p[3] &= 0x3f // スクランブル制御ビットを 0 にする。
	return true
}
