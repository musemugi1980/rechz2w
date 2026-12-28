// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// このファイルは新規のコードである。手順と値は、次の資料による。
//   - maimainoue/px4_drv の docs/devices/hz2w.md
//     （「TS の試し」: 0x05=0xa0、0x06、バルク IN 0x81/0x82）。
//   - IODATA_GV-MVP-HZ2W_HDTV_BDA.sys（v1.07.01.36）の静的解析
//     （~/workspace/hz2w-bda-analysis/UNLOCK_ANALYSIS.md：
//     ガード付き書き込み 0x1c、レジスタ 0x05 のビット、モード）。
//   - mAgicTV 起動時の USB キャプチャの解析
//     （~/workspace/hz2w-bda-analysis/MTV_START_CAPTURE_ANALYSIS.md §6・§7：
//     解除ラウンドの順序、フィルタ経路でのストリーム開始、
//     0x06 は初回 BULK のあとの状態読み）。
//   - waya0125/recfriio の docs/QRS-UT100B.md と
//     internal/asie5606/stream_cipher.go（MIT）：
//     シード→DES 鍵の組。CF（コンプレッションフィルタ）の設定は、
//     キャプチャのログと合わないため使わない（NOTES.md 参照）。
//   - waya0125/recgvmvp の tsdecrypt（MIT）：TS の 0x47 同期での区切り合わせの考え方。

package stream

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"rechz2w/internal/asv5211"
	"rechz2w/internal/seed"
	"rechz2w/internal/tenbyte"
	"github.com/musemugi1980/reccommon/usbfs"
)

// 既知のシード。16 バイト。
var (
	// CoaxSeed は coax（UT100B）の既知のシード。
	// I-O DATA のドライバーの解除関数も、同じ 16 バイトのシードを
	// ASIE5606 のレジスタ 0x10〜0x1f に書く（UNLOCK_ANALYSIS.md）。
	// 本物のシードは 2026-11-30 の USB キャプチャで観測され、
	// SeedC として追加した。この coax シードが HZ2W で効くかは未検証。
	CoaxSeed = [16]byte{0x00, 0x00, 0x08, 0x00, 0x00, 0x01, 0xc0, 0x04, 0x00, 0x00, 0xc0, 0xa6, 0x00, 0x00, 0x01, 0x00}
	// ZeroSeed は全部 0 のシード。recfriio が UT100B で検証した組。
	ZeroSeed = [16]byte{}
)

// Seed は、ストリーム開始で使うシードの候補。
type Seed struct {
	Name      string
	Seed      [16]byte
	Whitening [8]byte
	KeyHead   []byte
	KeyTail   []byte
	// PlainZeroFirst が真なら、ガード付きでシードを書く前に、
	// 平文の書き込みでレジスタ 0x10〜0x1f に 0 を書く。
	PlainZeroFirst bool
}

// SeedA は coax のシード（確信度：中）。
func SeedA() Seed {
	return Seed{
		Name:           "a",
		Seed:           CoaxSeed,
		Whitening:      [8]byte{},
		KeyHead:        []byte{0x0c, 0xac, 0x70, 0xe0, 0x0c, 0x68, 0x30, 0xa0},
		KeyTail:        []byte{0xac, 0x04, 0x90, 0x84, 0x80, 0x04, 0x80, 0xc0},
		PlainZeroFirst: true,
	}
}

// SeedB は全部 0 のシード（確信度：低〜中）。
func SeedB() Seed {
	return Seed{
		Name:      "b",
		Seed:      ZeroSeed,
		Whitening: [8]byte{0x00, 0x00, 0xb1, 0xf2, 0x00, 0x04, 0xf2, 0x04},
		KeyHead:   []byte{0xbc, 0x8c, 0x73, 0xe9, 0x0e, 0x68, 0x31, 0x23},
		KeyTail:   []byte{0xec, 0x15, 0x80, 0x01, 0x80, 0x7f, 0x80, 0x80},
		// recfriio は平文の 0 書きはしていない（UT100B では要らない）。
		PlainZeroFirst: false,
	}
}

// SeedC は観測シード（mAgicTV 起動時の USB キャプチャで観測された 16B）。
// 両チューナーで同一で、セッション不変の定数。
// 計算式（table2:1＋input2=01..10＋tgt39=00000000000003ff）の結果と
// 完全一致することが、キャプチャの解析で確かめられている
// （MTV_START_CAPTURE_ANALYSIS.md §4）。
// DES 鍵の導出関数は無いため、whitening と鍵は未確定（空）。
// --seed c は DES 復号なし（生のまま）で録画する。
func SeedC() Seed {
	return Seed{
		Name:           "c",
		Seed:           seed.ObservedSeed,
		PlainZeroFirst: false,
	}
}

// HasDES は、DES の whitening と鍵がそろっているかを返す。
// 観測シード c のように、鍵の導出が未確定のシードは false。
func (s Seed) HasDES() bool {
	return len(s.KeyHead) == 8 && len(s.KeyTail) == 8
}

// LookupSeed は、--seed の値（"a"・"b"・"c"）から Seed を返す。
func LookupSeed(name string) (Seed, error) {
	switch name {
	case "a":
		return SeedA(), nil
	case "b":
		return SeedB(), nil
	case "c":
		return SeedC(), nil
	default:
		return Seed{}, fmt.Errorf("--seed は a、b、c（%q）", name)
	}
}

// Starter はストリーム開始の手順を持つ。
type Starter struct {
	bridge *asv5211.Bridge
	// Addr は ASIE5606 の I2C アドレス。
	Addr byte
	// Channel は TS のチャンネル番号（チューナー番号と同じ）。
	Channel uint8
	// Reg05 はレジスタ 0x05 に書く値（既定 0xa0。0x80・0x20 も選べる）。
	Reg05 byte
	// SkipDES が真なら、DES の復号をしない（生のまま出す）。
	SkipDES bool
	// CardAddrs は解除ラウンドでシードを書く ASIE5606 の I2C アドレスの列
	// （ベンダーの順序：1 系統目 0x4a、2 系統目 0x4c）。
	// 空なら Addr だけを使う（1 系統だけの解除）。
	CardAddrs []byte

	// Sleep は待つ関数（試験で差し替える）。
	Sleep func(time.Duration)
	// Log に書く先があれば、経過を書く。
	Log io.Writer
}

// NewStarter は Starter を作る。
func NewStarter(bridge *asv5211.Bridge, addr byte) *Starter {
	return &Starter{bridge: bridge, Addr: addr, Reg05: 0xa0, Log: io.Discard}
}

func (s *Starter) sleep(d time.Duration) {
	if s.Sleep != nil {
		s.Sleep(d)
		return
	}
	time.Sleep(d)
}

// writeSeedTo はシードを、addr の ASIE5606 のレジスタ 0x10〜0x1f に書く。
// 候補 1 の (1) にあたる平文の 0 書き（0x10〜0x1f へ 0 を 16 バイト）を
// 先に行ってから、ガード付きの書き込みでシードを書く。
func (s *Starter) writeSeedTo(addr byte, seed Seed) error {
	if seed.PlainZeroFirst {
		zero := make([]byte, 16)
		if err := s.bridge.RegWriteMulti(addr, 0x10, zero); err != nil {
			return fmt.Errorf("シードの平文の 0 書き（0x%02x）: %w", addr, err)
		}
	}
	// ガード付きで、1 バイトずつ書く。
	for i, b := range seed.Seed {
		if err := s.bridge.GuardedWrite(addr, 0x10+byte(i), []byte{b}); err != nil {
			return fmt.Errorf("シードのガード付き書き込み（0x%02x、%d バイト目）: %w", addr, i, err)
		}
	}
	return nil
}

// 解除ラウンドで送るコマンドブロック（ワイヤ形式のまま。ログの値）。
// ビットを反転すると T=1 のブロックになる（IFS 要求・カード情報・90 30 コマンド）。
// card.BuildT1Frame の試験で、書き込み値との対応は確認済み。
var (
	// unlockCmdIFS は設定 5B 呼び出し（IFS 要求、00 c1 01 fe 3e の書き込み値）。
	unlockCmdIFS = []byte{0x00, 0x83, 0x80, 0x7f, 0x7c}
	// unlockCmdCardInfo は設定 9B 呼び出し（カード情報の問い合わせ、00 00 05 90 32 00 00 00 a7 の書き込み値）。
	unlockCmdCardInfo = []byte{0x00, 0x00, 0xa0, 0x09, 0x4c, 0x00, 0x00, 0x00, 0xe5}
	// unlockCmdFinal は解除ラウンド末尾の 9B 呼び出し（00 40 05 90 30 00 00 00 e5 の書き込み値）。
	unlockCmdFinal = []byte{0x00, 0x02, 0xa0, 0x09, 0x0c, 0x00, 0x00, 0x00, 0xa7}
)

// cardCommand は設定呼び出し（0x1e1e7 相当のブロック書き込み）を 1 回送る。
// 0x00=0x0c を先に書き、ブロックを書き、100ms 待つ（ログの順序）。
func (s *Starter) cardCommand(addr byte, wire []byte) error {
	if err := s.bridge.GuardedWrite(addr, 0x00, []byte{0x0c}); err != nil {
		return fmt.Errorf("設定呼び出しのレジスタ 0x00 = 0x0c（0x%02x）: %w", addr, err)
	}
	if err := s.bridge.BlockWrite(addr, wire); err != nil {
		return fmt.Errorf("設定呼び出し（0x%02x）: %w", addr, err)
	}
	// 0x1e1e7 の末尾のスリープ。
	s.sleep(100 * time.Millisecond)
	return nil
}

// tunerProbe はチューナー直接 I2C の交換（[0xc0, 0x00] 書き＋0x19 で 4B 読み、
// そのあと読み値から計算した [0xc0, 0x10, w0..w7] の 10B 書き込み）。
// ベンダー (mtvManager.exe FUN_00510920) の生成規則による
// （TEN_BYTE_WRITE_ANALYSIS.md §3）。
// addr は、どの IC の番かを示すためのもの（探査のバイト列は両チューナーで同じ）。
func (s *Starter) tunerProbe(addr byte) error {
	v, err := s.bridge.RawI2CWriteRead(0xf0, []byte{0xc0, 0x00}, 4)
	if err != nil {
		return fmt.Errorf("チューナー直接 I2C の確認（0x%02x）: %w", addr, err)
	}
	var r [4]byte
	copy(r[:], v)
	payload := tenbyte.Payload(r)
	fmt.Fprintf(s.Log, "チューナー直接 I2C の読み値（0x%02x）：% x → 10B 書き込み：% x\n", addr, v, payload)
	if err := s.bridge.I2CWrite(0xf0, append([]byte{0xc0, 0x10}, payload[:]...)); err != nil {
		return fmt.Errorf("チューナー直接 I2C の 10B 書き込み（0x%02x）: %w", addr, err)
	}
	return nil
}

// Unlock はベンダーの解除ラウンド（MTV_START_CAPTURE_ANALYSIS.md §7.2(d)）を再現する。
// 順序：設定 5B 呼び出し → 設定 9B 呼び出し → 各 IC について
// シード書き込み → reg 0x05 → チューナー直接 I2C の交換（読み＋10B 書き込み） →
// 末尾の 9B 呼び出し。
// 設定呼び出し（5B/9B）と末尾の 9B は、B-CAS スロットのある 1 系統目
// （CardAddrs の先頭、ログでは 0x4a）にだけ送る。ログでは 2 系統目には
// 設定呼び出しが無い：キャプチャ全体で 0x4c へのガード付き書き込みは
// シード 16 回（126.074–126.099s）だけで、設定バッチは一度も無い。
// ベンダーの順序では、この解除ラウンドは選局より前に行う（125s、選局は 174s）。
// record は Unlock を選局の前に、フィルタ経路を選局のあと・ロック待ちの前に呼ぶ
// （Start はその両方をまとめたもの）。
func (s *Starter) Unlock(seed Seed) error {
	addrs := s.CardAddrs
	if len(addrs) == 0 {
		addrs = []byte{s.Addr}
	}
	slot := addrs[0]
	if err := s.cardCommand(slot, unlockCmdIFS); err != nil {
		return fmt.Errorf("設定 5B 呼び出し: %w", err)
	}
	if err := s.cardCommand(slot, unlockCmdCardInfo); err != nil {
		return fmt.Errorf("設定 9B 呼び出し: %w", err)
	}
	for _, addr := range addrs {
		if err := s.writeSeedTo(addr, seed); err != nil {
			return err
		}
		if err := s.bridge.RegWrite(addr, 0x05, s.Reg05); err != nil {
			return fmt.Errorf("レジスタ 0x05（0x%02x）: %w", addr, err)
		}
		if err := s.tunerProbe(addr); err != nil {
			return err
		}
	}
	if err := s.cardCommand(slot, unlockCmdFinal); err != nil {
		return fmt.Errorf("末尾の 9B 呼び出し: %w", err)
	}
	return nil
}

// FilterPathStart はベンダーのフィルタ経路でのストリーム開始手順（選局のあと、ロック待ちの前）。
// 0x06 はここでは送らない。呼び出し側がこの直後に ConfirmStart で 1 回送る。
//
// 手順（MTV_START_CAPTURE_ANALYSIS.md §6・§7.2(b)）：
//  1. フィルタ表の読み出し（0x04、66B）。
//  2. フィルタのリセット（0x09、wValue=0x0101）。
//  3. 約 150ms 待つ。
//  4. フィルタの書き込み（0x05）×3。
func (s *Starter) FilterPathStart() error {
	table, err := s.bridge.FilterTableRead(int(s.Channel))
	if err != nil {
		return fmt.Errorf("フィルタ表の読み出し（0x04）: %w", err)
	}
	if len(table) > 0 {
		fmt.Fprintf(s.Log, "フィルタ表：%d バイト（末尾 %#02x）\n", len(table), table[len(table)-1])
	}
	if err := s.bridge.FilterReset(s.Channel, 1); err != nil {
		return fmt.Errorf("フィルタのリセット（0x09）: %w", err)
	}
	s.sleep(150 * time.Millisecond)
	// レジスタの 0x80 ビットはチャンネル 1（チューナー1 のログの値がそのまま出る）。
	// チューナー0 のレジスタ（0x3f/0x41/0x43）は、0x80 ビットを外した推論。
	// wIndex の意味は未確定（§8.5）。値はログのまま再現する。
	for _, w := range []struct {
		reg, value uint8
		index      uint16
	}{
		{0x3f, 0x00, 0x000f},
		{0x41, 0x1f, 0x00ff},
		{0x43, 0x1f, 0x00ff},
	} {
		reg := w.reg
		if s.Channel == 1 {
			reg |= 0x80
		}
		if _, err := s.bridge.FilterWriteIndexed(reg, w.value, w.index); err != nil {
			return fmt.Errorf("フィルタの書き込み（0x05、reg %#02x）: %w", reg, err)
		}
	}
	return nil
}

// Start はストリーム開始の手順を実行する。実機未検証の実験的機能である。
// Unlock（解除ラウンド）→ FilterPathStart（フィルタ経路）の順。
// ベンダーの順序では、解除ラウンドは選局より前に行い、フィルタ経路は
// 選局のあと・ロック待ちの前に行うため、record では Start を使わず、
// Unlock・選局・FilterPathStart・ロック待ちを別々に呼ぶ
// （cmd/rechz2w/main.go の runRecord 参照）。
// TrySeeds も Start を使わず、選局フック（tune 引数）で解除とフィルタ経路の
// あいだに選局を、ロック待ちフック（waitLock 引数）でフィルタ経路のあとに
// ロック待ちを挟む。
//
// 要求 0x06 は Start では送らない。record では FilterPathStart の直後に
// ConfirmStart で 1 回送る（初回 BULK を受け取ったことがないため、
// 初回 BULK のあとのフックだけでは 0x06 が一度も送られなかった）。
func (s *Starter) Start(seed Seed) error {
	if err := s.Unlock(seed); err != nil {
		return err
	}
	if err := s.FilterPathStart(); err != nil {
		return err
	}
	fmt.Fprintf(s.Log, "ストリーム開始（シード %s、レジスタ 0x05=%#02x）。実機未検証の実験的機能。\n", seed.Name, s.Reg05)
	return nil
}

// ConfirmStart は要求 0x06（開始後の状態読み）を送る。
// ベンダーでは初回 BULK（51B）の後に送っているが、rechz2w は初回 BULK を
// 受け取ったことがなく、初回チャンクのフックだけでは 0x06 が一度も
// 送られなかったため、record ではフィルタ経路の直後に 1 回送る。
func (s *Starter) ConfirmStart() error {
	if err := s.bridge.StreamStart(s.Channel); err != nil {
		return fmt.Errorf("要求 0x06: %w", err)
	}
	fmt.Fprintln(s.Log, "要求 0x06 を送った（フィルタ経路の直後の状態読み）。")
	return nil
}

// ObserveCommandBlock は 40B コマンドブロックの観測用フック。
// data（40B、ワイヤ形式）を 0x1e1e7 相当で書き、末尾に 0x3a=0x00・
// 0x00=0x0c を書いてから応答を読み返し、書き込み値と応答値をログに残す。
// 可変部 29B の生成規則が未確定のため、能動的な周期書き込みは行わない。
// record の流れからは呼ばない。将来の手動の観測用に残す。
func (s *Starter) ObserveCommandBlock(data []byte) ([]byte, error) {
	fmt.Fprintf(s.Log, "コマンドブロックの書き込み：% x\n", data)
	if err := s.bridge.BlockWrite(s.Addr, data); err != nil {
		return nil, fmt.Errorf("コマンドブロックの書き込み: %w", err)
	}
	s.sleep(100 * time.Millisecond)
	if err := s.bridge.GuardedWrite(s.Addr, 0x3a, []byte{0x00}); err != nil {
		return nil, fmt.Errorf("コマンドブロックのレジスタ 0x3a: %w", err)
	}
	if err := s.bridge.GuardedWrite(s.Addr, 0x00, []byte{0x0c}); err != nil {
		return nil, fmt.Errorf("コマンドブロックのレジスタ 0x00 = 0x0c: %w", err)
	}
	resp, err := s.bridge.ReadResponse(s.Addr, 29)
	if err != nil {
		return nil, fmt.Errorf("コマンドブロックの応答の読み返し: %w", err)
	}
	fmt.Fprintf(s.Log, "コマンドブロックの応答：% x\n", resp)
	return resp, nil
}

// Stop はストリームを止める（要求 0x07）。
func (s *Starter) Stop() error {
	return s.bridge.StreamStop(s.Channel)
}

// TrialResult は計算シードの試行 1 回分の結果。
type TrialResult struct {
	// Row は試したシードの名前（"calc:table2:1" など）。
	Row string
	// Packets は試行で流れた TS パケットの数。
	Packets int
	// Err は開始・受信に失敗したときのエラー。成功時は nil。
	Err error
}

// TrySeeds は候補のシードを順に試す。各候補について Unlock（解除ラウンド）→
// tune（選局だけ。nil なら省略）→バルク受信の開始（URB を投げておく）→
// FilterPathStart（フィルタ経路）→ 要求 0x06 を 1 回送る → waitLock
// （ロック待ち。nil なら省略。待ちのあいだに届いたチャンクは DrainWhile で
// ためておく）→ trial の間だけバルク IN を読んでパケット数を数え →
// 受信の停止 → Stop（0x07）する。0x06 はベンダーでは初回 BULK のあとに
// 送るが、rechz2w は初回 BULK を受け取ったことがないため、フィルタ経路の
// 直後に無条件で 1 回送る。
// 受信をフィルタ経路の前に始めるのは、機器がフィルタのリセット（0x09）の
// ときに URB が待っているとストリームを流し始めるらしいためで、
// フィルタ経路のあとで受信を始める順序では TS が 0 パケットだった。
// 0 パケットの試行では、受信の統計（URB の失敗・破棄の数）もログに出す。
// ベンダーの順序（解除→選局→フィルタ経路→ロック待ち）に合わせるための
// tune・waitLock フックで、record の試行では選局とロック待ちを挟む
// （cmd/rechz2w/main.go の runRecordCalc 参照）。
// DES 復号はしない（計算シードに対する DES 鍵の導出関数がどのコードにも無いため、
// 生パケットの数だけを数える）。
// パケットが流れた候補があれば、それを返して試行を終える。
// どの候補でも流れなければ winner は nil で、候補ごとの結果を返す。
func TrySeeds(s *Starter, src StreamSource, ep uint8, seeds []Seed, trial time.Duration, log io.Writer, tune func() error, waitLock func() error) (winner *Seed, results []TrialResult) {
	if log == nil {
		log = io.Discard
	}
	for i := range seeds {
		sd := seeds[i]
		if err := s.Unlock(sd); err != nil {
			fmt.Fprintf(log, "候補 %s: 解除に失敗: %v\n", sd.Name, err)
			results = append(results, TrialResult{Row: sd.Name, Packets: 0, Err: err})
			continue
		}
		if tune != nil {
			if err := tune(); err != nil {
				fmt.Fprintf(log, "候補 %s: 選局に失敗: %v\n", sd.Name, err)
				results = append(results, TrialResult{Row: sd.Name, Packets: 0, Err: err})
				continue
			}
		}
		// バルク受信をフィルタ経路の前に始めておく（URB を投げておく）。
		bulk, err := src.StartStream(ep, 8, 4096, 8)
		if err != nil {
			fmt.Fprintf(log, "候補 %s: ストリームの開始に失敗: %v\n", sd.Name, err)
			results = append(results, TrialResult{Row: sd.Name, Packets: 0, Err: err})
			continue
		}
		if err := s.FilterPathStart(); err != nil {
			bulk.Stop()
			fmt.Fprintf(log, "候補 %s: フィルタ経路に失敗: %v\n", sd.Name, err)
			results = append(results, TrialResult{Row: sd.Name, Packets: 0, Err: err})
			continue
		}
		// 要求 0x06 をフィルタ経路の直後に 1 回送る。ベンダーでは初回 BULK
		// のあとに送っているが、rechz2w は初回 BULK を受け取ったことが
		// ないため、初回チャンクのフックだけでは 0x06 が一度も送られ
		// なかった。失敗しても警告だけ出して試行を続ける。
		if err := s.ConfirmStart(); err != nil {
			fmt.Fprintf(log, "候補 %s: 要求 0x06 に失敗（警告。試行は続ける）: %v\n", sd.Name, err)
		}
		// ロック待ち（フィルタ経路のあと）。ベンダーの順序では初回 BULK
		// 51B がロック待ちのあいだに届く。待ちのあいだに届いたチャンクは
		// DrainWhile でためておき、試行の受信の最初に流す（捨てない）。
		var pre [][]byte
		if waitLock != nil {
			var err error
			pre, err = DrainWhile(bulk, waitLock)
			if err != nil {
				bulk.Stop()
				_ = s.Stop()
				fmt.Fprintf(log, "候補 %s: ロック待ちに失敗: %v\n", sd.Name, err)
				results = append(results, TrialResult{Row: sd.Name, Packets: 0, Err: err})
				continue
			}
		}
		packets, _, err := CaptureStreamBuffered(bulk, pre, nil, nil, trial, io.Discard, nil)
		bulk.Stop()
		_ = s.Stop()
		if err != nil {
			fmt.Fprintf(log, "候補 %s: 受信に失敗: %v\n", sd.Name, err)
			results = append(results, TrialResult{Row: sd.Name, Packets: 0, Err: err})
			continue
		}
		fmt.Fprintf(log, "候補 %s: 試行で %d パケット\n", sd.Name, packets)
		if packets == 0 {
			fmt.Fprintf(log, "候補 %s: %s\n", sd.Name, bulk.Stats())
		}
		results = append(results, TrialResult{Row: sd.Name, Packets: packets})
		if packets > 0 {
			return &seeds[i], results
		}
	}
	return nil, results
}

// Aligner は、バルク IN で読んだバイト列から、0x47 で始まる
// 188 バイトのパケットを取り出す。recgvmvp の tsdecrypt の考え方と同じ。
// 見つかったパケットは、パケットごとに区切って返す。
type Aligner struct {
	buf []byte
}

// Feed は data を足し、そろったパケットを返す。
// 0x47 が見つからなければ、最後の 187 バイトだけを残して捨てる。
// パケットの先頭の 0x47 が見つかったら、次のパケットの 0x47 が
// 188 バイト先（ゴミが挟まるときは最大 3 バイト先までは許す）に
// あることを確かめてから、そのパケットを出す。
// 次の 0x47 がその範囲になければ、偽の同期とみなして 1 バイト捨てる。
func (a *Aligner) Feed(data []byte) [][]byte {
	a.buf = append(a.buf, data...)
	var packets [][]byte
	for len(a.buf) >= PacketSize {
		if a.buf[0] != 0x47 {
			// 0x47 がある位置まで捨てる。なければ最後の 187 バイトを残す。
			idx := -1
			for i, b := range a.buf {
				if b == 0x47 {
					idx = i
					break
				}
			}
			if idx < 0 {
				a.buf = a.buf[len(a.buf)-187:]
				break
			}
			a.buf = a.buf[idx:]
			continue
		}
		// データの末尾で次のパケットが見えなければ、パケットを出す。
		if len(a.buf) < PacketSize+1 {
			packet := make([]byte, PacketSize)
			copy(packet, a.buf[:PacketSize])
			packets = append(packets, packet)
			a.buf = a.buf[PacketSize:]
			continue
		}
		// 次の 0x47 を、188 バイト先から最大 3 バイト先まで探す。
		next := -1
		for k := 0; k <= 3 && PacketSize+k < len(a.buf); k++ {
			if a.buf[PacketSize+k] == 0x47 {
				next = k
				break
			}
		}
		if next < 0 {
			// 偽の同期とみなして 1 バイト捨てる。
			a.buf = a.buf[1:]
			continue
		}
		packet := make([]byte, PacketSize)
		copy(packet, a.buf[:PacketSize])
		packets = append(packets, packet)
		a.buf = a.buf[PacketSize+next:]
	}
	return packets
}

// StreamStats は、バルク受信の統計（URB の失敗・破棄の数）。
// 0 パケットのときの診断用で、「機器が送ってこない」のか
// 「URB が失敗している」のかを区別する。
// Stop のあとで読むこと（受信のゴルーチンが終わってからでないと、
// 数えが書き込み中になる）。
type StreamStats struct {
	// Errors は失敗で終わった URB の数。
	Errors int
	// LastError は最後に失敗した URB の状態。失敗が無ければ nil。
	LastError error
	// Dropped は Chunks がいっぱいで捨てたチャンクの数。
	Dropped int
}

// String は、0 パケットのときの診断用に統計を 1 行で表す。
func (s StreamStats) String() string {
	if s.LastError != nil {
		return fmt.Sprintf("バルク受信の統計：URB の失敗 %d 回（最後の失敗：%v）、破棄 %d 回", s.Errors, s.LastError, s.Dropped)
	}
	return fmt.Sprintf("バルク受信の統計：URB の失敗 %d 回、破棄 %d 回", s.Errors, s.Dropped)
}

// ChunkStream は、バルク IN のチャンクを流す受信。
type ChunkStream interface {
	// Chunks に、届いた順にデータが流れる。Stop のあとで閉じられる。
	Chunks() <-chan []byte
	// Stop は受信を止める。
	Stop()
	// Stats は受信の統計を返す。Stop のあとで読むこと。
	Stats() StreamStats
}

// usbfsStream は usbfs.Stream を ChunkStream に合わせる。
type usbfsStream struct {
	s *usbfs.Stream
}

func (u *usbfsStream) Chunks() <-chan []byte { return u.s.Chunks }
func (u *usbfsStream) Stop()                 { u.s.Stop() }

// Stats は usbfs.Stream の数え（Errors・LastError・Dropped）を返す。
// Stop のあとで読むこと（Stop が受信のゴルーチンの終了を待つため）。
func (u *usbfsStream) Stats() StreamStats {
	return StreamStats{Errors: u.s.Errors, LastError: u.s.LastError, Dropped: u.s.Dropped}
}

// StreamSource は、バルク IN の受信を始める先。
type StreamSource interface {
	// StartStream は endpoint に count 個のバルクの URB（1 個 size バイト）を
	// 投げて受け始める。queue は溜められるチャンクの数。
	StartStream(endpoint uint8, count, size, queue int) (ChunkStream, error)
}

// DeviceStreamSource は usbfs.Device を StreamSource に合わせる。
type DeviceStreamSource struct {
	Dev *usbfs.Device
}

// StartStream は usbfs.Device.StartStream を呼ぶ。
func (d DeviceStreamSource) StartStream(endpoint uint8, count, size, queue int) (ChunkStream, error) {
	s, err := d.Dev.StartStream(endpoint, count, size, queue)
	if err != nil {
		return nil, err
	}
	return &usbfsStream{s: s}, nil
}

// Capture は、StreamSource から duration の間読み、TS を w に書く。
// DES の復号は cipher が nil でなければ行う。
// 返り値は、書いたパケットの数と、読み出したバイト数。
func Capture(src StreamSource, ep byte, cipher *StreamCipher, duration time.Duration, w io.Writer) (packets int, bytesRead int64, err error) {
	return CaptureWithHook(src, ep, cipher, duration, w, nil)
}

// DrainWhile は、fn が動いているあいだ stream.Chunks() を読み続けて
// チャンクをため、fn が終わったときにためたチャンクと fn のエラーを返す。
// ロック待ちのあいだに届いたチャンク（ベンダーでは初回 BULK 51B が
// ロック待ちのあいだに届く）を拾うためのもの。受信のチャンネルは
// 8 個しかためられず、読む人がいなければあふれた分は捨てられる
// （usbfs.Stream.run の Chunks への送りは非ブロッキングで、いっぱいなら
// Dropped を数えるだけ）。そのためロック待ちのあいだも読む人を置いておく。
// ためたチャンクは、呼び出し側があとで CaptureStreamBuffered に渡して
// 先に流す（捨てない）。
// fn が終わったあと、すでにチャンネルに並んでいる分も拾ってから返す。
// ストリームが fn のあいだに閉じたら、ためた分だけを返して終わる。
// fn がエラーを返しても、ためたチャンクは返す（呼び出し側が捨てる）。
func DrainWhile(stream ChunkStream, fn func() error) ([][]byte, error) {
	stop := make(chan struct{})
	done := make(chan struct{})
	var mu sync.Mutex
	var chunks [][]byte
	go func() {
		defer close(done)
		for {
			select {
			case chunk, ok := <-stream.Chunks():
				if !ok {
					return
				}
				mu.Lock()
				chunks = append(chunks, chunk)
				mu.Unlock()
			case <-stop:
				// 止められたあと、すでに並んでいる分だけを拾う。
				for {
					select {
					case chunk, ok := <-stream.Chunks():
						if !ok {
							return
						}
						mu.Lock()
						chunks = append(chunks, chunk)
						mu.Unlock()
					default:
						return
					}
				}
			}
		}
	}()
	err := fn()
	close(stop)
	<-done
	mu.Lock()
	defer mu.Unlock()
	return chunks, err
}

// CaptureStream は、すでに開始したストリームから duration の間読み、TS を w に書く。
// ストリームの開始・停止は呼び出し側が行う。record では、フィルタ経路の
// 前にストリームを始めておく（URB を投げておく）。機器は、フィルタの
// リセット（0x09）のときに URB が待っているとストリームを流し始めるらしく、
// フィルタ経路のあとで受信を始める順序では TS が 0 パケットだった。
// 受信の窓（duration）は、ロック待ちのあとから数える（ストリームの開始からではない）。
// 初回のチャンクが届いたときに onFirstChunk を呼ぶ。onFirstChunk が nil なら呼ばない。
// record では 0x06 に onFirstChunk を使わない（フィルタ経路の直後に
// ConfirmStart で 1 回送る）。
// DES の復号は cipher が nil でなければ行う。
// 返り値は、書いたパケットの数と、読み出したバイト数。
func CaptureStream(stream ChunkStream, cipher *StreamCipher, duration time.Duration, w io.Writer, onFirstChunk func()) (packets int, bytesRead int64, err error) {
	return CaptureStreamBuffered(stream, nil, cipher, nil, duration, w, onFirstChunk)
}

// CaptureStreamBuffered は CaptureStream と同じだが、pre のチャンクを先に
// 流してから、duration のあいだストリームから読む。pre は、ロック待ちの
// あいだに DrainWhile でためたチャンク（ベンダーでは初回 BULK 51B が
// ロック待ちのあいだに届く）。pre のチャンクも TS として数え、
// onFirstChunk は pre の先頭でも呼ぶ。
// 受信の窓（duration）は、pre を流し終わってから数える。
// pre が空なら CaptureStream と同じ。
// DES の復号（cipher）のあと、MULTI2 の復号（m2、nil ならしない）をする。
// MULTI2 は DES を外したあとの TS パケットにかける（放送のスクランブル）。
func CaptureStreamBuffered(stream ChunkStream, pre [][]byte, cipher *StreamCipher, m2 *Multi2Decryptor, duration time.Duration, w io.Writer, onFirstChunk func()) (packets int, bytesRead int64, err error) {
	aligner := &Aligner{}
	decrypted := make([]byte, PacketSize)
	first := true
	process := func(chunk []byte) error {
		if first {
			first = false
			if onFirstChunk != nil {
				onFirstChunk()
			}
		}
		bytesRead += int64(len(chunk))
		for _, p := range aligner.Feed(chunk) {
			if cipher != nil {
				cipher.DecryptPacket(decrypted, p)
				p = decrypted
			}
			if m2 != nil {
				m2.DecryptPacket(p)
			}
			if _, err := w.Write(p); err != nil {
				return err
			}
			packets++
		}
		return nil
	}
	for _, chunk := range pre {
		if err := process(chunk); err != nil {
			return packets, bytesRead, err
		}
	}
	deadline := time.Now().Add(duration)
	for time.Now().Before(deadline) {
		select {
		case chunk, ok := <-stream.Chunks():
			if !ok {
				return packets, bytesRead, nil
			}
			if err := process(chunk); err != nil {
				return packets, bytesRead, err
			}
		case <-time.After(time.Until(deadline)):
			return packets, bytesRead, nil
		}
	}
	return packets, bytesRead, nil
}

// CaptureWithHook は CaptureStream と同じだが、ストリームを自分で開始して
// 終わったら止める。初回のチャンクが届いたときに onFirstChunk を呼ぶ。
// onFirstChunk が nil なら呼ばない。
func CaptureWithHook(src StreamSource, ep byte, cipher *StreamCipher, duration time.Duration, w io.Writer, onFirstChunk func()) (packets int, bytesRead int64, err error) {
	stream, err := src.StartStream(ep, 8, 4096, 8)
	if err != nil {
		return 0, 0, fmt.Errorf("ストリームの開始: %w", err)
	}
	defer stream.Stop()
	return CaptureStream(stream, cipher, duration, w, onFirstChunk)
}

// CWCard は CW 交換で使うカードの口。card.Card の ProcessECM を満たす。
type CWCard interface {
	// ProcessECM は ECM（30B）をカードに渡し、CW（16B、奇数鍵が先）を返す。
	ProcessECM(ecm []byte) ([16]byte, error)
}

// ECMSource は最新の ECM を返す口。ecm.Extractor の Latest を満たす。
type ECMSource interface {
	// Latest は最新の ECM（30B）を返す。まだ ECM が来ていなければ false。
	Latest() ([]byte, bool)
}

// CWExchanger は、録画中に ECM→CW の交換をくり返す。
// ベンダー（mAgicTV）は約 2 秒ごとに ECM をカードに送っている
// （CW_PATH_ANALYSIS.md §1.3）。
// 交換は、録画の受信とは別のゴルーチンで動く。カードへの書き込みは
// ブリッジの mutex で直列化されるため、キープアライブとぶつからない。
// 交換に失敗しても録画は続ける（警告だけ出す）。交換をしなくても
// 録画は流れる（以前の挙動）ため、失敗で録画を止めない。
// CW は、将来のホスト側 MULTI2 復号のために LatestCW で取れる。
// チップが CW を中で使って TS を復号するのか、ホスト側で MULTI2 を
// する必要があるのかは、実機の結果で決める（NOTES.md 参照）。
// 確認の間隔は 200 ms と短い。放送局は新しい ECM を CW の切り替えより
// 先に送るので、200 ms ごとに確認すれば切り替えの前に新しい CW が
// 取れる。2 秒ごとの確認だとその先行を見逃し、切り替えのあと最大 2 秒
// あいだ古い CW で復号してしまい、フレームが壊れる（2026-12-01 の
// 試行で MPEG-2 の B フレームが 1 枚ほぼ丸ごと壊れた）。
// 実際にカードと交換するのは ECM が変わったときだけなので、カードへの
// 負荷は放送局の ECM 変更（約 2 秒ごと）と同じ。
type CWExchanger struct {
	Card   CWCard
	Source ECMSource
	// Interval は ECM の確認の間隔。既定は 200 ms。
	// ECM が変わったときだけ実際にカードと交換する。
	Interval time.Duration
	// Log に書く先があれば、経過を書く。
	Log io.Writer

	mu      sync.Mutex
	lastECM []byte
	lastCW  [16]byte
	hasCW   bool
}

// NewCWExchanger は CWExchanger を作る。
func NewCWExchanger(card CWCard, source ECMSource) *CWExchanger {
	return &CWExchanger{Card: card, Source: source, Interval: 200 * time.Millisecond, Log: io.Discard}
}

// LatestCW は、最後に受け取った CW（16B、奇数鍵が先）を返す。
// まだ交換が成功していなければ false。
func (x *CWExchanger) LatestCW() ([16]byte, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.lastCW, x.hasCW
}

// ExchangeNow は、ECM が前回の交換から変わっていれば 1 回だけ同期的に交換する。
// Run のゴルーチンを始める前に呼ぶと、録画の最初のパケットから CW が使える。
// 呼び出し側は、DrainWhile でためた pre チャンクを抽出器に先に流してあること
// （ECM があればここで CW が取れる）。ECM がまだ来ていない、または
// 変わっていないときは何もしない。失敗しても警告だけ出す。
func (x *CWExchanger) ExchangeNow() {
	log := x.Log
	if log == nil {
		log = io.Discard
	}
	x.exchangeOnce(log)
}

// Run は、ctx が止まるまで ECM→CW の交換をくり返す。
// すぐに 1 回交換してから、Interval ごとに確認する。
// ECM がまだ来ていない、または前回と変わっていないときは送らない。
// Interval は 200 ms と短い。放送局は新しい ECM を CW の切り替えより
// 先に送るので、短い間隔で確認すれば切り替えの前に新しい CW が取れ、
// 古い CW で復号する期間がほぼ無くなる。2 秒ごとの確認だと切り替えの
// あと最大 2 秒あいだ古い CW になり、フレームが壊れる。
func (x *CWExchanger) Run(ctx context.Context) {
	if x.Interval <= 0 {
		x.Interval = 200 * time.Millisecond
	}
	log := x.Log
	if log == nil {
		log = io.Discard
	}
	x.exchangeOnce(log)
	ticker := time.NewTicker(x.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			x.exchangeOnce(log)
		}
	}
}

// exchangeOnce は、ECM が前回の交換から変わっていれば 1 回交換する。
// 失敗しても警告だけ出して、録画は続ける。
func (x *CWExchanger) exchangeOnce(log io.Writer) {
	ecm, ok := x.Source.Latest()
	if !ok {
		return
	}
	x.mu.Lock()
	changed := !bytes.Equal(ecm, x.lastECM)
	x.mu.Unlock()
	if !changed {
		return
	}
	cw, err := x.Card.ProcessECM(ecm)
	if err != nil {
		fmt.Fprintf(log, "%s CW 交換に失敗（警告。録画は続ける）: %v\n", time.Now().Format("15:04:05"), err)
		return
	}
	x.mu.Lock()
	cwChanged := !x.hasCW || cw != x.lastCW
	x.lastECM = append([]byte(nil), ecm...)
	x.lastCW = cw
	x.hasCW = true
	x.mu.Unlock()
	if cwChanged {
		fmt.Fprintf(log, "%s CW 交換：SW 90 00、CW が変わった（奇数 %x、偶数 %x）\n", time.Now().Format("15:04:05"), cw[:8], cw[8:])
	} else {
		fmt.Fprintf(log, "%s CW 交換：SW 90 00、CW は変わらない（奇数 %x、偶数 %x）\n", time.Now().Format("15:04:05"), cw[:8], cw[8:])
	}
}
