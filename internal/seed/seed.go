// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// このファイルは新規のコードである。計算式と値は、次の資料による。
// - ~/workspace/hz2w-bda-analysis/seed-calc/hz2w_seed.py（Python 試作）
// - ~/workspace/hz2w-bda-analysis/RANDOM_SEED_ANALYSIS.md
// - ~/workspace/hz2w-bda-analysis/UNLOCK_ANALYSIS.md
// - IODATA_GV-MVP-HZ2W_HDTV_BDA.sys（v1.07.01.36）の静的解析
// （disasm.txt：H は 0x237e4、シード計算は 0x1cc6c、解除は 0x1d0b8）
//
// 計算式（0x1cc6c）：
// seed[i] = (digest1[i] + digest2[i] + digest3[i]) & 0xff
// digest1 = H(mode 0, 一致したテーブル行 XOR K1)
// digest2 = H(mode 0, 32B 入力の後半 16B)
// digest3 = H(mode 0, [tgt+0x3e39 の 8B][VID 04bb][PID 0526][ef 00 ee fb])
// H の出力を DWORD ごとにバイト反転してから加算する。
// f[i] = bitrev8(seed[i])、g[j] = bitrev8(seed[15-j])。
//
// シード計算に乱数キーは要らない。乱数キー [0x15e5] は
// テーブル照合のゲート（FUN_0001de94(行 XOR K1, 乱数キー) == 入力[0:16]）に
// だけ使われ、digest1〜3 のどれにも入らない。
// そのため Python 試作の randkey（MSVCRT の LCG 仮定）は移植しない。
// H は AES-128 ベースの独自ハッシュで、標準 AES-128 暗号化ではない。
// テーブルは標準 AES のものと一致することがドライバーからの抽出で
// 確認済み（Te0[0]=c66363a5、Td0[0]=51f4a750、Rcon=01 02 04 … 36）。

// Package seed は HZ2W の解除シード計算をホスト側で再現する。
// Python 試作（~/workspace/hz2w-bda-analysis/seed-calc/hz2w_seed.py）の
// Go への忠実な移植である。Go 標準ライブラリの crypto/aes の暗号化を
// そのまま使うのではなく、H のアルゴリズムを移植している。
// 計算したシードは、mAgicTV 起動時の USB キャプチャ（2026-11-30）で得た
// 観測シードと照合済みである：table2:1、input2=01..10、
// tgt39=00000000000003ff のとき、計算結果は観測シード 1605a7ae… と
// 完全一致する（MTV_START_CAPTURE_ANALYSIS.md §4）。
// 既定値は DefaultInput2 / DefaultTgt39、観測シードは ObservedSeed。
package seed

import (
	"encoding/binary"
	"fmt"
	"math/bits"
)

// 解除関数の 16 バイト定数（UNLOCK_ANALYSIS.md、0x1d0ee-、0x1d155-、0x1d1a5-）。
// シード計算で使うのは K1 だけ。K2A・K2B は解除関数のテーブル照合で
// 使われるため、記録として残す。
var (
	k1  = [16]byte{0x1f, 0xc5, 0x62, 0xb9, 0xb3, 0x36, 0x4c, 0x38, 0x86, 0xe5, 0x21, 0x1e, 0x94, 0x4e, 0xce, 0x3a}
	k2a = [16]byte{0xad, 0x1e, 0x56, 0xa4, 0xe8, 0xc1, 0x4c, 0xce, 0x90, 0xf7, 0x33, 0x92, 0x77, 0x14, 0xf8, 0xb9}
	k2b = [16]byte{0xfd, 0x1c, 0xef, 0x71, 0xd3, 0x69, 0x47, 0x54, 0xab, 0xaa, 0x58, 0xbb, 0x62, 0x49, 0x96, 0x62}
)

// digest3 の固定の末尾 4 バイト（0x1cc6c 内で設定）。
var d3Tail = [4]byte{0xef, 0x00, 0xee, 0xfb}

// VID / PID はターゲット構造体内の格納バイト順（BE 表記 0x04bb / 0x0526）。
var vid = [2]byte{0x04, 0xbb}
var pid = [2]byte{0x05, 0x26}

// 観測シードと既定値（mAgicTV 起動時の USB キャプチャ、2026-11-30、
// MTV_START_CAPTURE_ANALYSIS.md §4）。
var (
	// ObservedSeed はキャプチャで観測されたシード（両チューナーで同一）。
	// セッション不変の定数で、digest1(table2:1)＋digest2(01..10)＋
	// digest3(00000000000003ff) の DWORD-bswap 和と完全一致する。
	ObservedSeed = [16]byte{0x16, 0x05, 0xa7, 0xae, 0xc9, 0xe6, 0x92, 0x79, 0xba, 0xed, 0xe5, 0xec, 0x63, 0xbc, 0xc8, 0xe6}
	// DefaultInput2 は 32B 入力の後半 16B の既定値（01..10 の固定列）。
	// ベンダーアプリが Set Id 9 に渡す 32B 入力の後半は、この固定列である。
	DefaultInput2 = [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	// DefaultTgt39 は target+0x3e39 の既定値。2 セッションで同じ値が
	// 使われたが、デバイス固定性の証明ではない（§8.2）。
	// --tgt39 auto でデバイスから読み直すこともできる。
	DefaultTgt39 = [8]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x03, 0xff}
)

// K1 は解除関数の定数 K1（試験用）。
func K1() [16]byte { return k1 }

// K2A は解除関数の定数 K2a。シード計算には使わない。
func K2A() [16]byte { return k2a }

// K2B は解除関数の定数 K2b。シード計算には使わない。
func K2B() [16]byte { return k2b }

// テーブル行（tables.txt：table1 は RVA 0x1ccd0、table2 は RVA 0x1d0d0、
// 各 64 行 × 16B）。初期化関数 0x198f5–0x1991c のビットマップ検証により、
// 有効な行は行 1 と行 63 のみ（モード +0x1953c = 1 も検証済み）。
type tableRow struct {
	name string
	row  [16]byte
	// d1in は行 XOR K1（解除関数 0x1d454）。
	d1in [16]byte
}

var tableRows = func() []tableRow {
	rows := []tableRow{
		{"table1:1", [16]byte{0xd2, 0x6d, 0x2e, 0xe7, 0x99, 0x54, 0x06, 0x89, 0x35, 0x69, 0xe9, 0xe1, 0xe9, 0xf9, 0x6d, 0xb3}, [16]byte{}},
		{"table1:63", [16]byte{0xf7, 0xdb, 0xaf, 0xfb, 0xef, 0xdf, 0x02, 0x84, 0x39, 0xa3, 0xe9, 0x34, 0x93, 0xeb, 0x01, 0x60}, [16]byte{}},
		{"table2:1", [16]byte{0x4d, 0x9b, 0xda, 0xe4, 0x5e, 0x72, 0x04, 0x1b, 0x10, 0x05, 0xca, 0x80, 0x23, 0xe8, 0x1a, 0xdc}, [16]byte{}},
		{"table2:63", [16]byte{0x64, 0x18, 0xc0, 0x90, 0x66, 0x2c, 0x04, 0x89, 0x17, 0xb0, 0x42, 0xd7, 0x57, 0x7e, 0x16, 0xa3}, [16]byte{}},
	}
	for i := range rows {
		for j := 0; j < 16; j++ {
			rows[i].d1in[j] = rows[i].row[j] ^ k1[j]
		}
	}
	return rows
}()

// RowNames は digest1 の候補行の名前（table1:1、table1:63、table2:1、table2:63）。
func RowNames() []string {
	out := make([]string, len(tableRows))
	for i, r := range tableRows {
		out[i] = r.name
	}
	return out
}

// TrialRowNames は record --seed calc で試す順序。
// 報告書の推論では、ベンダーアプリの通常の一致行は table2 行 1 のため、
// table2:1 を最初にする。
func TrialRowNames() []string {
	return []string{"table2:1", "table1:1", "table2:63", "table1:63"}
}

// D1Input は行の名前から、digest1 の入力（行 XOR K1）を返す。
func D1Input(row string) ([16]byte, error) {
	for _, r := range tableRows {
		if r.name == row {
			return r.d1in, nil
		}
	}
	return [16]byte{}, fmt.Errorf("不明な行 %q（table1:1 / table1:63 / table2:1 / table2:63）", row)
}

// ---------------------------------------------------------------------------
// AES の基本テーブル（標準 AES から生成。ドライバー抽出値と照合済み）
// ---------------------------------------------------------------------------

func gfMul(a, b byte) byte {
	var r byte
	for b != 0 {
		if b&1 != 0 {
			r ^= a
		}
		if a&0x80 != 0 {
			a = byte((uint16(a) << 1) ^ 0x11b)
		} else {
			a <<= 1
		}
		b >>= 1
	}
	return r
}

func gfInv(a byte) byte {
	if a == 0 {
		return 0
	}
	for x := 1; x < 256; x++ {
		if gfMul(a, byte(x)) == 1 {
			return byte(x)
		}
	}
	panic("gfInv: no inverse")
}

func rotl32(v uint32, n uint) uint32 {
	return bits.RotateLeft32(v, int(n))
}

var (
	sbox    [256]byte
	invSbox [256]byte
	te0     [256]uint32
	te1     [256]uint32
	te2     [256]uint32
	te3     [256]uint32
	td0     [256]uint32
	td1     [256]uint32
	td2     [256]uint32
	td3     [256]uint32
)

// Rcon（テーブル +0x2800 の復号値と一致：01 02 04 08 10 20 40 80 1b 36）。
var rcon = [10]uint32{
	0x01000000, 0x02000000, 0x04000000, 0x08000000, 0x10000000,
	0x20000000, 0x40000000, 0x80000000, 0x1b000000, 0x36000000,
}

func init() {
	// S-box：標準 AES のアフィン変換。
	for i := 0; i < 256; i++ {
		inv := gfInv(byte(i))
		v := inv ^ bits.RotateLeft8(inv, 1) ^ bits.RotateLeft8(inv, 2) ^
			bits.RotateLeft8(inv, 3) ^ bits.RotateLeft8(inv, 4) ^ 0x63
		sbox[i] = v
	}
	for i, v := range sbox {
		invSbox[v] = byte(i)
	}
	for x := 0; x < 256; x++ {
		s := sbox[x]
		// Te0[x] = (2*S(x), S(x), S(x), 3*S(x)) ビッグエンディアン語。
		te0[x] = uint32(gfMul(2, s))<<24 | uint32(s)<<16 | uint32(s)<<8 | uint32(gfMul(3, s))
		te1[x] = rotl32(te0[x], 8)
		te2[x] = rotl32(te0[x], 16)
		te3[x] = rotl32(te0[x], 24)
		// Td0[x] = (14*Si(x), 9*Si(x), 13*Si(x), 11*Si(x)) ビッグエンディアン語。
		si := invSbox[x]
		td0[x] = uint32(gfMul(14, si))<<24 | uint32(gfMul(9, si))<<16 |
			uint32(gfMul(13, si))<<8 | uint32(gfMul(11, si))
		td1[x] = rotl32(td0[x], 8)
		td2[x] = rotl32(td0[x], 16)
		td3[x] = rotl32(td0[x], 24)
	}
}

// ---------------------------------------------------------------------------
// H（0x237e4）。標準 AES-128 暗号化ではないことに注意。
// ---------------------------------------------------------------------------

// pack は H の mode 0 本体（0x22cdc）で使う変換。
// w の LE バイトを B0..B3 として
// (S(B2)<<24)|(S(B1)<<16)|(S(B0)<<8)|S(B3)。
func pack(w uint32) uint32 {
	b0 := byte(w)
	b1 := byte(w >> 8)
	b2 := byte(w >> 16)
	b3 := byte(w >> 24)
	return uint32(sbox[b2])<<24 | uint32(sbox[b1])<<16 | uint32(sbox[b0])<<8 | uint32(sbox[b3])
}

// chain10 は 0x22cdc の 11 ブロック（block0=入力のバイト反転、
// block1..10=各ラウンド出力）を返す。各ブロックは 4 ワード（LE DWORD 値）。
func chain10(msg [16]byte) [11][4]uint32 {
	var blocks [11][4]uint32
	for i := 0; i < 4; i++ {
		blocks[0][i] = bits.ReverseBytes32(binary.LittleEndian.Uint32(msg[i*4:]))
	}
	state := blocks[0]
	for i := 0; i < 10; i++ {
		n0 := pack(state[3]) ^ rcon[i] ^ state[0]
		n1 := n0 ^ state[1]
		n2 := n1 ^ state[2]
		n3 := n2 ^ state[3]
		state = [4]uint32{n0, n1, n2, n3}
		blocks[i+1] = state
	}
	return blocks
}

// tdWord は 0x22e8c の 1 ワード変換（逆 T テーブルによる）。
// new = Td0[S(b3)] ^ Td1[S(b0)] ^ Td2[S(b1)] ^ Td3[S(b2)]。
func tdWord(w uint32) uint32 {
	b0 := byte(w)
	b1 := byte(w >> 8)
	b2 := byte(w >> 16)
	b3 := byte(w >> 24)
	return td0[sbox[b3]] ^ td1[sbox[b0]] ^ td2[sbox[b1]] ^ td3[sbox[b2]]
}

func blockBytes(block [4]uint32) [16]byte {
	var out [16]byte
	for i, w := range block {
		binary.LittleEndian.PutUint32(out[i*4:], w)
	}
	return out
}

// H は AES-128 ベースの独自ハッシュ（0x237e4）のダイジェストを返す。
// mode は 0 または 1。mode 0 は 10 ラウンドの連鎖の最終ブロック、
// mode 1 は 11 ブロックを反転し、位置 1..9 のブロックに Td 変換をかけた
// 位置 9（=反転前の block1）の変換結果である。
// なお H は mode に関わらず最後にもう 1 回 0x22cdc を呼ぶが、
// その出力はダイジェストには使われない（未確認の用途）。
func H(msg [16]byte, mode int) ([16]byte, error) {
	if mode != 0 && mode != 1 {
		return [16]byte{}, fmt.Errorf("mode は 0 か 1（%d）", mode)
	}
	blocks := chain10(msg)
	if mode == 0 {
		return blockBytes(blocks[10]), nil
	}
	var rev [11][4]uint32
	for i := 0; i < 11; i++ {
		rev[i] = blocks[10-i]
	}
	for p := 1; p < 10; p++ {
		for j := 0; j < 4; j++ {
			rev[p][j] = tdWord(rev[p][j])
		}
	}
	return blockBytes(rev[9]), nil
}

// ---------------------------------------------------------------------------
// シード計算（0x1cc6c）
// ---------------------------------------------------------------------------

func bswapEachDWORD(b [16]byte) [16]byte {
	var out [16]byte
	for i := 0; i < 16; i += 4 {
		out[i], out[i+1], out[i+2], out[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	return out
}

func bitrev8(x byte) byte { return bits.Reverse8(x) }

// Result はシード計算の結果。
// Digest1/2/3 は 0x1cc6c のコピーループ後の形（DWORD ごとバイト反転済み）。
type Result struct {
	Digest1 [16]byte
	Digest2 [16]byte
	Digest3 [16]byte
	Seed    [16]byte
	// F[i] = bitrev8(Seed[i])。
	F [16]byte
	// G[j] = bitrev8(Seed[15-j])。
	G [16]byte
}

// Compute は digest1/2/3 の入力（各 16B）からシード等を計算する。
func Compute(d1in, d2in, d3in [16]byte) (Result, error) {
	h1, err := H(d1in, 0)
	if err != nil {
		return Result{}, err
	}
	h2, err := H(d2in, 0)
	if err != nil {
		return Result{}, err
	}
	h3, err := H(d3in, 0)
	if err != nil {
		return Result{}, err
	}
	d1 := bswapEachDWORD(h1)
	d2 := bswapEachDWORD(h2)
	d3 := bswapEachDWORD(h3)
	var r Result
	r.Digest1, r.Digest2, r.Digest3 = d1, d2, d3
	for i := 0; i < 16; i++ {
		r.Seed[i] = d1[i] + d2[i] + d3[i]
	}
	// f/g はシードを全部作ってから計算する（g はシードの逆順を見るため）。
	for i := 0; i < 16; i++ {
		r.F[i] = bitrev8(r.Seed[i])
		r.G[i] = bitrev8(r.Seed[15-i])
	}
	return r, nil
}

// D3Input は digest3 の入力 16B = [tgt+0x3e39 の 8B][VID 2B][PID 2B][ef 00 ee fb]。
// VID/PID はターゲット構造体内の格納バイト順で渡す（04bb / 0526）。
func D3Input(tgt39 [8]byte) [16]byte {
	var out [16]byte
	copy(out[0:8], tgt39[:])
	copy(out[8:10], vid[:])
	copy(out[10:12], pid[:])
	copy(out[12:16], d3Tail[:])
	return out
}

// Candidate は digest1 の候補行 1 つ分のシード計算結果。
type Candidate struct {
	Row string
	// D1Input は行 XOR K1。
	D1Input [16]byte
	Result
}

// Candidates は digest1 の候補行（既定は 4 行すべて）について
// シードを計算する。input2 は 32B 入力の後半 16B、
// tgt39 は target+0x3e39 の 8B。
func Candidates(input2 [16]byte, tgt39 [8]byte, rows []string) ([]Candidate, error) {
	if len(rows) == 0 {
		rows = RowNames()
	}
	d3in := D3Input(tgt39)
	var out []Candidate
	for _, name := range rows {
		d1in, err := D1Input(name)
		if err != nil {
			return nil, err
		}
		res, err := Compute(d1in, input2, d3in)
		if err != nil {
			return nil, err
		}
		out = append(out, Candidate{Row: name, D1Input: d1in, Result: res})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 標準 AES-128 暗号化。0x1de94 ではない（2026-11-30 に実機の Get Id 14
// 暗号文で確定）。FIPS-197 テストベクタでの確認用に残す。
// ゲート確認には使わない。H の AES とは別物。
// シード計算には使わない。
// ---------------------------------------------------------------------------

func aesKeyExpansion(key [16]byte) [44]uint32 {
	var w [44]uint32
	for i := 0; i < 4; i++ {
		w[i] = binary.BigEndian.Uint32(key[i*4:])
	}
	rconBytes := [10]byte{0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80, 0x1b, 0x36}
	for i := 4; i < 44; i++ {
		t := w[i-1]
		if i%4 == 0 {
			t = uint32(sbox[(t>>16)&0xff])<<24 | uint32(sbox[(t>>8)&0xff])<<16 |
				uint32(sbox[t&0xff])<<8 | uint32(sbox[(t>>24)&0xff])
			t ^= uint32(rconBytes[i/4-1]) << 24
		}
		w[i] = w[i-4] ^ t
	}
	return w
}

func xtime(a byte) byte {
	if a&0x80 != 0 {
		return byte((uint16(a) << 1) ^ 0x1b)
	}
	return a << 1
}

// AES128Encrypt は標準 AES-128 暗号化（1 ブロック）。
// FIPS-197 テストベクタでの確認用。0x1de94 ではない。
// ゲート確認には Func1de94Forward を使う。
func AES128Encrypt(key, plaintext [16]byte) [16]byte {
	w := aesKeyExpansion(key)
	// state は列優先：s[r + 4c] = plaintext[4c + r]。
	var s [16]byte
	for c := 0; c < 4; c++ {
		for r := 0; r < 4; r++ {
			s[r+4*c] = plaintext[4*c+r]
		}
	}
	addRoundKey := func(rnd int) {
		for c := 0; c < 4; c++ {
			rk := w[rnd*4+c]
			for r := 0; r < 4; r++ {
				s[r+4*c] ^= byte(rk >> (24 - 8*r))
			}
		}
	}
	subBytes := func() {
		for i := range s {
			s[i] = sbox[s[i]]
		}
	}
	shiftRows := func() {
		t := s
		for r := 0; r < 4; r++ {
			for c := 0; c < 4; c++ {
				s[r+4*c] = t[r+4*((c+r)%4)]
			}
		}
	}
	mixColumns := func() {
		for c := 0; c < 4; c++ {
			a0, a1, a2, a3 := s[4*c], s[4*c+1], s[4*c+2], s[4*c+3]
			s[4*c+0] = gfMul(2, a0) ^ gfMul(3, a1) ^ a2 ^ a3
			s[4*c+1] = a0 ^ gfMul(2, a1) ^ gfMul(3, a2) ^ a3
			s[4*c+2] = a0 ^ a1 ^ gfMul(2, a2) ^ gfMul(3, a3)
			s[4*c+3] = gfMul(3, a0) ^ a1 ^ a2 ^ gfMul(2, a3)
		}
	}
	addRoundKey(0)
	for rnd := 1; rnd < 10; rnd++ {
		subBytes()
		shiftRows()
		mixColumns()
		addRoundKey(rnd)
	}
	subBytes()
	shiftRows()
	addRoundKey(10)
	var out [16]byte
	for c := 0; c < 4; c++ {
		for r := 0; r < 4; r++ {
			out[4*c+r] = s[4*c+r]
		}
	}
	return out
}

// Func1de94Forward は FUN_0001de94（VA 0x1de94）の順方向。
// 標準 AES-128 暗号化ではない：chain10(plain XOR key) の最終ブロックを
// LE パックしたもの（H の mode 0 本体と同じ構造）。
// テーブル照合のゲート（解除関数 0x1d317 / 0x1d419）と Get Id 14 の
// 暗号化（0x1e1ba）で使われる。
func Func1de94Forward(plain, key [16]byte) [16]byte {
	var tmp [16]byte
	for i := 0; i < 16; i++ {
		tmp[i] = plain[i] ^ key[i]
	}
	return blockBytes(chain10(tmp)[10])
}

// GateCheck はテーブル照合のゲート（解除関数 0x1d317 / 0x1d419）を
// 確認する。FUN_0001de94(row XOR K1, randkey) == input1 なら true。
// randkey は Get Id 13 で読める [0x15e5] の 16B。
// ※ 2026-11-30 修正：0x1de94 は標準 AES-128 ではないため、
//
//	AES128Encrypt ではなく Func1de94Forward を使う。
//
// シード計算には使わない。
func GateCheck(randkey, input1 [16]byte, row string) (bool, error) {
	d1in, err := D1Input(row)
	if err != nil {
		return false, err
	}
	return Func1de94Forward(d1in, randkey) == input1, nil
}
