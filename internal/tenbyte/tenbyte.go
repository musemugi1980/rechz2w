// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT

// Package tenbyte は、ベンダー (mtvManager.exe) が選局・アンロックのたびに
// チューナーへ直接 I2C で送る 10B 書き込み [0xc0, 0x10, w0..w7] の
// ペイロード計算を持つ。計算関数は mtvManager.exe の FUN_00510920 で、
// 直前の 4B 読み値と固定 8B 定数 K だけから決まる（周波数・チューナ番号・
// 時刻・乱数は使わない）。このファイルは、報告書
// ~/workspace/hz2w-bda-analysis/TEN_BYTE_WRITE_ANALYSIS.md §3 の
// Python 実装 (mtvmanager_ghidra/compute_10b.py) を Go に忠実に写したもの。
// 観測 3 ペアと、実バイナリのエミュレータによるランダム 12 件で検証済み。
package tenbyte

// K は FUN_00510920 の第 1 引数の固定 8 バイト定数。
// mtvManager.exe 0x4b0935–0x4b0957 に即値でハードコードされている。
// チューナー 0/1、アンロック/チューン共通。
var K = [8]byte{0xb3, 0x17, 0x5a, 0xc6, 0x0d, 0xe2, 0x49, 0xf8}

// mask は 32 ビットへの切り詰め（Python の 0xffffffff と同じ）。
const mask = 0xffffffff

// Payload は直前の 4 バイト読み値 read から 8 バイトの書き込み値を作る。
// ニブル単位のシャッフル＋XOR の 2 ラウンド。純粋関数で、入力は read だけ。
func Payload(read [4]byte) [8]byte {
	t := uint32(read[0])<<24 | uint32(read[1])<<16 | uint32(read[2])<<8 | uint32(read[3])
	x, y, z := t, t, t

	// Phase 1: X を変換（Y = t を右シフトしながら）。
	x = (x >> 4) & mask
	x &= 0xfffff0f0
	y = (y >> 12) & mask
	x |= y & 0x00000f0f
	y = (y >> 4) & mask
	x &= 0xffff0fff
	x |= y & 0x0000f000

	// Phase 2: X を変換（Y = t を左シフトしながら）。
	y = t
	y = (y << 4) & mask
	x &= 0x0fffffff
	x |= y & 0xf0000000
	y = (y << 4) & mask
	x &= 0xf0ffffff
	x |= y & 0x0f000000
	y = (y << 8) & mask
	x &= 0xff00ffff
	x |= y & 0x00ff0000

	// Phase 3: Z を変換（Y = t を左シフトしながら）。
	y = t
	y = (y << 4) & mask
	z &= 0xffffff0f
	z |= y & 0x000000f0
	y = (y << 4) & mask
	z &= 0xfff0ffff
	z |= y & 0x000f0000
	y = (y << 4) & mask
	z &= 0x0fffffff
	z |= y & 0xf0000000
	y = (y << 8) & mask
	z &= 0xf0ffffff
	z |= y & 0x0f000000

	// Phase 4: Z を変換（Y = t を右シフトしながら）。
	y = t
	y = (y >> 8) & mask
	z &= 0xff0fffff
	z |= y & 0x00f00000
	y = (y >> 8) & mask
	z &= 0xfffff0ff
	z |= y & 0x00000f00
	y = (y >> 4) & mask
	z &= 0xfffffff0
	z |= y & 0x0000000f

	// Round 1: 定数と XOR。
	k1 := uint32(K[0])<<24 | uint32(K[1])<<16 | uint32(K[2])<<8 | uint32(K[3]) // 0xb3175ac6
	k2 := uint32(K[4])<<24 | uint32(K[5])<<16 | uint32(K[6])<<8 | uint32(K[7]) // 0x0de249f8
	v1 := (k1 ^ x) & mask
	v2 := (k2 ^ z) & mask
	mid := [8]byte{
		byte(v1 >> 24), byte(v1 >> 16), byte(v1 >> 8), byte(v1),
		byte(v2 >> 24), byte(v2 >> 16), byte(v2 >> 8), byte(v2),
	}

	// Round 2: 中間出力のバイト置換＋クロス XOR。
	t2 := uint32(mid[2])<<24 | uint32(mid[3])<<16 | uint32(mid[0])<<8 | uint32(mid[1])
	y2 := uint32(mid[5])<<24 | uint32(mid[4])<<16 | uint32(mid[7])<<8 | uint32(mid[6])
	w1 := (z ^ t2) & mask
	w2 := (x ^ y2) & mask
	return [8]byte{
		byte(w1 >> 24), byte(w1 >> 16), byte(w1 >> 8), byte(w1),
		byte(w2 >> 24), byte(w2 >> 16), byte(w2 >> 8), byte(w2),
	}
}
