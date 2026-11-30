// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// seed パッケージのテスト。Python 試作
// （~/workspace/hz2w-bda-analysis/seed-calc/test_hz2w_seed.py）と
// 同じ観点で検証する。
//
// 検証の階層：
//   - 標準 AES-128（FIPS-197 テストベクタ）— 0x1de94 相当の確認。
//   - S-box / 逆 T テーブル / Rcon — ドライバーから抽出した値との照合。
//     （Te0[0]=c66363a5、Td0[0]=51f4a750、Rcon=01 02 04 ... 36）
//   - H の内部整合性 — ラウンド 0 の手計算との一致、mode 0/1 の決定性。
//     ※ H 自体に観測済みのテストベクタはないため、最終検証は
//     USB キャプチャで得たシードとの比較（README.md 参照）。
//   - シード計算の end-to-end — 加算の関係式と f/g の定義の確認。
//   - Python との突き合わせ — プレースホルダ入力（input2 は 32 個の 0、
//     tgt39 は 16 個の 0）での Python の `seed --row all` の出力を
//     期待値として埋め込んである。Python 側の実行結果：
//     python3 hz2w_seed.py seed --row all \
//       --input2 00000000000000000000000000000000 \
//       --tgt39 0000000000000000

package seed

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math/bits"
	"testing"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex.DecodeString(%q): %v", s, err)
	}
	return b
}

func mustBytes16(t *testing.T, s string) [16]byte {
	t.Helper()
	b := mustHex(t, s)
	if len(b) != 16 {
		t.Fatalf("16 バイトのはずが %d バイト: %q", len(b), s)
	}
	var out [16]byte
	copy(out[:], b)
	return out
}

func mustBytes8(t *testing.T, s string) [8]byte {
	t.Helper()
	b := mustHex(t, s)
	if len(b) != 8 {
		t.Fatalf("8 バイトのはずが %d バイト: %q", len(b), s)
	}
	var out [8]byte
	copy(out[:], b)
	return out
}

func TestSboxKnownValues(t *testing.T) {
	want := []byte{0x63, 0x7c, 0x77, 0x7b, 0xf2, 0x6b, 0x6f, 0xc5}
	if !bytes.Equal(sbox[:8], want) {
		t.Fatalf("SBOX[:8] は % x のはずが % x", want, sbox[:8])
	}
	if sbox[0x53] != 0xed {
		t.Fatalf("SBOX[0x53] は 0xed のはずが %#02x", sbox[0x53])
	}
	seen := map[byte]bool{}
	for _, v := range sbox {
		seen[v] = true
	}
	if len(seen) != 256 {
		t.Fatalf("S-box は置換のはずが、異なる値が %d 個", len(seen))
	}
}

func TestInvSbox(t *testing.T) {
	for i, v := range sbox {
		if invSbox[v] != byte(i) {
			t.Fatalf("INV_SBOX[%#02x] は %#02x のはずが %#02x", v, i, invSbox[v])
		}
	}
}

func TestTe0MatchesDriverExtracted(t *testing.T) {
	// ドライバー抽出値（tablebase+0x1000）：Te0[0]=c66363a5。
	if te0[0] != 0xc66363a5 {
		t.Fatalf("Te0[0] は 0xc66363a5 のはずが %#08x", te0[0])
	}
	// 回転関係：Te1 は Te0 を 8 ビット左回転。
	if te1[0] != 0x6363a5c6 {
		t.Fatalf("Te1[0] は 0x6363a5c6 のはずが %#08x", te1[0])
	}
	if te2[0] != 0x63a5c663 {
		t.Fatalf("Te2[0] は 0x63a5c663 のはずが %#08x", te2[0])
	}
	if te3[0] != 0xa5c66363 {
		t.Fatalf("Te3[0] は 0xa5c66363 のはずが %#08x", te3[0])
	}
}

func TestTd0MatchesDriverExtracted(t *testing.T) {
	// ドライバー抽出値（tablebase+0x1400）：Td0[0..2]。
	if td0[0] != 0x51f4a750 {
		t.Fatalf("Td0[0] は 0x51f4a750 のはずが %#08x", td0[0])
	}
	if td0[1] != 0x7e416553 {
		t.Fatalf("Td0[1] は 0x7e416553 のはずが %#08x", td0[1])
	}
	if td0[2] != 0x1a17a4c3 {
		t.Fatalf("Td0[2] は 0x1a17a4c3 のはずが %#08x", td0[2])
	}
	// 回転関係：+0x1800=Td3、+0x1c00=Td2、+0x2000=Td1。
	if td3[0] != 0x5051f4a7 {
		t.Fatalf("Td3[0] は 0x5051f4a7 のはずが %#08x", td3[0])
	}
	if td2[0] != 0xa75051f4 {
		t.Fatalf("Td2[0] は 0xa75051f4 のはずが %#08x", td2[0])
	}
	if td1[0] != 0xf4a75051 {
		t.Fatalf("Td1[0] は 0xf4a75051 のはずが %#08x", td1[0])
	}
}

func TestRconMatchesDriverExtracted(t *testing.T) {
	// ドライバー抽出値（tablebase+0x2800）：01 02 04 08 10 20 40 80 1b 36。
	want := [10]uint32{
		0x01000000, 0x02000000, 0x04000000, 0x08000000, 0x10000000,
		0x20000000, 0x40000000, 0x80000000, 0x1b000000, 0x36000000,
	}
	if rcon != want {
		t.Fatalf("Rcon は %x のはずが %x", want, rcon)
	}
}

func TestAES128FIPS197(t *testing.T) {
	// FIPS-197 の例：key 000102...0f、pt 00112233...ff -> 69c4e0d8...
	// 標準 AES-128 の確認用。0x1de94 ではない（2026-11-30 に確定）。
	key := mustBytes16(t, "000102030405060708090a0b0c0d0e0f")
	pt := mustBytes16(t, "00112233445566778899aabbccddeeff")
	got := AES128Encrypt(key, pt)
	if hex.EncodeToString(got[:]) != "69c4e0d86a7b0430d8cdb78070b4c55a" {
		t.Fatalf("FIPS-197 は 69c4e0d86a7b0430d8cdb78070b4c55a のはずが %x", got)
	}
}

func TestAES128ZeroKeyZeroPlaintext(t *testing.T) {
	// AES-128 の既知ベクトル：key=0、pt=0 -> 66e94bd4ef8a2c3b884cfa59ca342b2e。
	got := AES128Encrypt([16]byte{}, [16]byte{})
	if hex.EncodeToString(got[:]) != "66e94bd4ef8a2c3b884cfa59ca342b2e" {
		t.Fatalf("0 鍵・0 平文は 66e94bd4ef8a2c3b884cfa59ca342b2e のはずが %x", got)
	}
}

func TestPack(t *testing.T) {
	// Pack(0x00000000) = S(0) が 4 バイト並ぶ。
	if got := pack(0); got != 0x63636363 {
		t.Fatalf("pack(0) は 0x63636363 のはずが %#08x", got)
	}
	// Pack(0x03020100)：B0=0、B1=1、B2=2、B3=3。
	// (S(2)<<24)|(S(1)<<16)|(S(0)<<8)|S(3) = 777c637b。
	if got := pack(0x03020100); got != 0x777c637b {
		t.Fatalf("pack(0x03020100) は 0x777c637b のはずが %#08x", got)
	}
}

func TestChainRound0MatchesManual(t *testing.T) {
	// ラウンド 0 を手計算してチェーンの block1 と比較する。
	msg := mustBytes16(t, "00112233445566778899aabbccddeeff")
	blocks := chain10(msg)
	init := [4]uint32{}
	for i := 0; i < 4; i++ {
		init[i] = bits.ReverseBytes32(binary.LittleEndian.Uint32(msg[i*4:]))
	}
	if blocks[0] != init {
		t.Fatalf("block0 は %x のはずが %x", init, blocks[0])
	}
	n0 := pack(init[3]) ^ rcon[0] ^ init[0]
	n1 := n0 ^ init[1]
	n2 := n1 ^ init[2]
	n3 := n2 ^ init[3]
	want := [4]uint32{n0, n1, n2, n3}
	if blocks[1] != want {
		t.Fatalf("block1 は %x のはずが %x", want, blocks[1])
	}
}

func TestHDeterministicAndModeDiffers(t *testing.T) {
	msg := mustBytes16(t, "cda84c5e2a624ab1b38cc8ff7db7a389")
	d0, err := H(msg, 0)
	if err != nil {
		t.Fatalf("H(mode 0): %v", err)
	}
	d1, err := H(msg, 1)
	if err != nil {
		t.Fatalf("H(mode 1): %v", err)
	}
	d0b, _ := H(msg, 0)
	d1b, _ := H(msg, 1)
	if d0 != d0b || d1 != d1b {
		t.Fatalf("H は決定的なはず")
	}
	if d0 == d1 {
		t.Fatalf("mode 0 と mode 1 のダイジェストが同じ")
	}
}

func TestHMode1UsesTdOfBlock1(t *testing.T) {
	// mode 1 のダイジェストは chain の block1 に Td 変換をかけたもの。
	msg := mustBytes16(t, "525eb85ded44482396e0eb9eb7a6d4e6")
	blocks := chain10(msg)
	var want [16]byte
	for j, w := range blocks[1] {
		binary.LittleEndian.PutUint32(want[j*4:], tdWord(w))
	}
	got, err := H(msg, 1)
	if err != nil {
		t.Fatalf("H(mode 1): %v", err)
	}
	if got != want {
		t.Fatalf("mode 1 は block1 の Td 変換のはずが %x（期待 %x）", got, want)
	}
}

func TestHMode0MatchesPython(t *testing.T) {
	// Python の実行結果との突き合わせ。
	// H(mode 0, 00112233445566778899aabbccddeeff) = 4624d03637b8841dc0f9c05fbbb6ba4c。
	msg := mustBytes16(t, "00112233445566778899aabbccddeeff")
	got, err := H(msg, 0)
	if err != nil {
		t.Fatalf("H(mode 0): %v", err)
	}
	if hex.EncodeToString(got[:]) != "4624d03637b8841dc0f9c05fbbb6ba4c" {
		t.Fatalf("H(mode 0) は 4624d03637b8841dc0f9c05fbbb6ba4c のはずが %x", got)
	}
}

func TestHMode1MatchesPython(t *testing.T) {
	// Python の実行結果との突き合わせ。
	// H(mode 1, 00112233445566778899aabbccddeeff) = 663b56befff7ed50aaf79a72bbb3a914。
	msg := mustBytes16(t, "00112233445566778899aabbccddeeff")
	got, err := H(msg, 1)
	if err != nil {
		t.Fatalf("H(mode 1): %v", err)
	}
	if hex.EncodeToString(got[:]) != "663b56befff7ed50aaf79a72bbb3a914" {
		t.Fatalf("H(mode 1) は 663b56befff7ed50aaf79a72bbb3a914 のはずが %x", got)
	}
}

func TestHRejectsBadMode(t *testing.T) {
	msg := mustBytes16(t, "00112233445566778899aabbccddeeff")
	if _, err := H(msg, 2); err == nil {
		t.Fatalf("mode 2 は失敗するはず")
	}
}

func TestSeedSumRelationAndFG(t *testing.T) {
	d1 := mustBytes16(t, "cda84c5e2a624ab1b38cc8ff7db7a389")
	d2 := [16]byte{}
	d3 := mustBytes16(t, "000000000000000004bb0526ef00eefb")
	r, err := Compute(d1, d2, d3)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	for i := 0; i < 16; i++ {
		if r.Seed[i] != (r.Digest1[i]+r.Digest2[i]+r.Digest3[i])&0xff {
			t.Fatalf("seed[%d] は digest の和のはず", i)
		}
		if r.F[i] != bitrev8(r.Seed[i]) {
			t.Fatalf("f[%d] は bitrev8(seed) のはず", i)
		}
		if r.G[i] != bitrev8(r.Seed[15-i]) {
			t.Fatalf("g[%d] は bitrev8(seed の逆順) のはず", i)
		}
	}
}

func TestBitrev8(t *testing.T) {
	for in, want := range map[byte]byte{0x01: 0x80, 0x55: 0xaa, 0x00: 0x00, 0xff: 0xff, 0x12: 0x48} {
		if got := bitrev8(in); got != want {
			t.Fatalf("bitrev8(%#02x) は %#02x のはずが %#02x", in, want, got)
		}
	}
}

func TestD3InputLayout(t *testing.T) {
	got := D3Input(mustBytes8(t, "0102030405060708"))
	if hex.EncodeToString(got[:]) != "010203040506070804bb0526ef00eefb" {
		t.Fatalf("d3in は 010203040506070804bb0526ef00eefb のはずが %x", got)
	}
}

func TestFourCandidatesRun(t *testing.T) {
	res, err := Candidates([16]byte{}, [8]byte{}, nil)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(res) != 4 {
		t.Fatalf("候補は 4 行のはずが %d 行", len(res))
	}
	names := map[string]bool{}
	seeds := map[[16]byte]bool{}
	for _, c := range res {
		names[c.Row] = true
		seeds[c.Seed] = true
	}
	for _, want := range []string{"table1:1", "table1:63", "table2:1", "table2:63"} {
		if !names[want] {
			t.Fatalf("候補に %s がない", want)
		}
	}
	// 4 候補のシードは互いに異なるはず。
	if len(seeds) != 4 {
		t.Fatalf("4 候補のシードは互いに異なるはず")
	}
}

// TestObservedSeed は、既定の input2（01..10）と tgt39（00000000000003ff）で
// 計算した table2:1 のシードが、mAgicTV 起動時の USB キャプチャで
// 観測されたシードと一致すること（MTV_START_CAPTURE_ANALYSIS.md §4.1）。
func TestObservedSeed(t *testing.T) {
	res, err := Candidates(DefaultInput2, DefaultTgt39, nil)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(res) != 4 {
		t.Fatalf("候補は 4 行のはずが %d 行", len(res))
	}
	for _, c := range res {
		if c.Row == "table2:1" {
			if c.Seed != ObservedSeed {
				t.Fatalf("table2:1 のシードは観測シード %x のはずが %x", ObservedSeed, c.Seed)
			}
		} else if c.Seed == ObservedSeed {
			t.Fatalf("%s のシードが観測シードと一致してしまった", c.Row)
		}
	}
	// 既定値がキャプチャの値と一致すること。
	if DefaultInput2 != [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16} {
		t.Fatalf("既定の input2 は 01..10 のはずが %x", DefaultInput2)
	}
	if DefaultTgt39 != [8]byte{0, 0, 0, 0, 0, 0, 0x03, 0xff} {
		t.Fatalf("既定の tgt39 は 00000000000003ff のはずが %x", DefaultTgt39)
	}
}

func TestD1CandidatesAreRowXorK1(t *testing.T) {
	for _, r := range tableRows {
		d1in, err := D1Input(r.name)
		if err != nil {
			t.Fatalf("D1Input(%s): %v", r.name, err)
		}
		for j := 0; j < 16; j++ {
			if d1in[j] != r.row[j]^k1[j] {
				t.Fatalf("%s の d1in[%d] は行 XOR K1 のはず", r.name, j)
			}
		}
	}
}

func TestD1InputUnknownRow(t *testing.T) {
	if _, err := D1Input("table9:9"); err == nil {
		t.Fatalf("不明な行は失敗するはず")
	}
}

// TestSeedMatchesPython は、Python の `seed --row all` の出力
// （プレースホルダ入力：input2 は 32 個の 0、tgt39 は 16 個の 0）と
// Go の出力を比べる。
func TestSeedMatchesPython(t *testing.T) {
	type want struct {
		digest1, digest2, digest3, seed, f, g string
	}
	wantByRow := map[string]want{
		"table1:1": {
			digest1: "496a867833c318805f3c4758be7be35c",
			digest2: "b4ef5bcb3e92e21123e951cf6f8f188e",
			digest3: "87a7e95ce01c76ab65c5e88c19d514b8",
			seed:    "8400ca9f5171703ce7ea80b346df0fa2",
			f:       "210053f98a8e0e3ce75701cd62fbf045",
			g:       "45f0fb62cd0157e73c0e8e8af9530021",
		},
		"table1:63": {
			digest1: "0d9d7d071d31e84e97d0ad8d9daed4de",
			digest2: "b4ef5bcb3e92e21123e951cf6f8f188e",
			digest3: "87a7e95ce01c76ab65c5e88c19d514b8",
			seed:    "4833c12e3bdf400a1f7ee6e825120024",
			f:       "12cc8374dcfb0250f87e6717a4480024",
			g:       "240048a417677ef85002fbdc7483cc12",
		},
		"table2:1": {
			digest1: "e37ab3a4e245a6d866f93d3c99a896f1",
			digest2: "b4ef5bcb3e92e21123e951cf6f8f188e",
			digest3: "87a7e95ce01c76ab65c5e88c19d514b8",
			seed:    "1e10f7cb00f3fe94eea77697210cc237",
			f:       "7808efd300cf7f2977e56ee9843043ec",
			g:       "ec433084e96ee577297fcf00d3ef0878",
		},
		"table2:63": {
			digest1: "1e5abfe985d4f117a46e4e2d0b394830",
			digest2: "b4ef5bcb3e92e21123e951cf6f8f188e",
			digest3: "87a7e95ce01c76ab65c5e88c19d514b8",
			seed:    "59f00310a38249d32c1c8788939d7476",
			f:       "9a0fc008c54192cb3438e111c9b92e6e",
			g:       "6e2eb9c911e13834cb9241c508c00f9a",
		},
	}
	res, err := Candidates([16]byte{}, [8]byte{}, nil)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(res) != 4 {
		t.Fatalf("候補は 4 行のはずが %d 行", len(res))
	}
	for _, c := range res {
		w, ok := wantByRow[c.Row]
		if !ok {
			t.Fatalf("不明な候補行 %s", c.Row)
		}
		got := map[string]string{
			"digest1": hex.EncodeToString(c.Digest1[:]),
			"digest2": hex.EncodeToString(c.Digest2[:]),
			"digest3": hex.EncodeToString(c.Digest3[:]),
			"seed":    hex.EncodeToString(c.Seed[:]),
			"f":       hex.EncodeToString(c.F[:]),
			"g":       hex.EncodeToString(c.G[:]),
		}
		wantMap := map[string]string{
			"digest1": w.digest1, "digest2": w.digest2, "digest3": w.digest3,
			"seed": w.seed, "f": w.f, "g": w.g,
		}
		for k, v := range wantMap {
			if got[k] != v {
				t.Fatalf("%s の %s は %s のはずが %s", c.Row, k, v, got[k])
			}
		}
	}
}

func TestFunc1de94Forward(t *testing.T) {
	// 観測値（ユーザーが 2026-11-30 に hz2w_get1314.exe で実機から取得）。
	randkey := mustBytes16(t, "c63db6168e47bd7789506e7dad4af40a")
	cipher14 := mustBytes16(t, "05bba2dbf2f544ef97cd416d9c7f5305")
	id14Key := mustBytes16(t, "fd1cef78d3694754abaa58bb624996ff")
	plain14 := mustBytes16(t, "04bb052600000000000003fff7339214")
	// 順方向：回収した平文 + 鍵 -> 観測した暗号文になること。
	if got := Func1de94Forward(plain14, id14Key); got != cipher14 {
		t.Fatalf("観測した Id 14 ベクトルが再現できない：%x", got)
	}
	// 観測した乱数キーでの各行のゲート出力
	// （Python func1de94/func1de94.py の独立実装による計算値と照合）。
	want := map[string]string{
		"table1:1":  "a86728e4de164fd6ae57ecdf6a4ee48e",
		"table1:63": "03ce635c61941bcd0b98fe92fabecf73",
		"table2:1":  "03b34c76c58d9303473bf5bf1c0febf5",
		"table2:63": "a4cad0bab4828ef4f6040fc8f8327e7f",
	}
	for row, expect := range want {
		d1in, err := D1Input(row)
		if err != nil {
			t.Fatalf("D1Input(%s): %v", row, err)
		}
		if got := Func1de94Forward(d1in, randkey); hex.EncodeToString(got[:]) != expect {
			t.Fatalf("%s のゲート出力は %s のはずが %x", row, expect, got)
		}
	}
}

func TestGateCheck(t *testing.T) {
	// 観測した乱数キー c63db616... での table2:1（ベンダーアプリの通常行）
	// のゲート出力 03b34c76... が MATCH すること。
	randkey := mustBytes16(t, "c63db6168e47bd7789506e7dad4af40a")
	input1 := mustBytes16(t, "03b34c76c58d9303473bf5bf1c0febf5")
	ok, err := GateCheck(randkey, input1, "table2:1")
	if err != nil {
		t.Fatalf("GateCheck: %v", err)
	}
	if !ok {
		t.Fatalf("一致するはずのゲートが no match")
	}
	ok, err = GateCheck(randkey, input1, "table1:1")
	if err != nil {
		t.Fatalf("GateCheck: %v", err)
	}
	if ok {
		t.Fatalf("違う行のゲートは no match のはず")
	}
	ok, err = GateCheck([16]byte{}, input1, "table2:1")
	if err != nil {
		t.Fatalf("GateCheck: %v", err)
	}
	if ok {
		t.Fatalf("違う乱数キーのゲートは no match のはず")
	}
}
