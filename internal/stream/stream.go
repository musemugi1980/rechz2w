// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// このファイルは新規のコードである。手順と値は、次の資料による。
//   - maimainoue/px4_drv の docs/devices/hz2w.md
//     （「TS の試し」: 0x05=0xa0、0x06、バルク IN 0x81/0x82）。
//   - IODATA_GV-MVP-HZ2W_HDTV_BDA.sys（v1.07.01.36）の静的解析
//     （~/workspace/hz2w-bda-analysis/UNLOCK_ANALYSIS.md：
//     ガード付き書き込み 0x1c、レジスタ 0x05 のビット、モード）。
//   - waya0125/recfriio の docs/QRS-UT100B.md と
//     internal/asie5606/stream_cipher.go（MIT）：
//     シード→DES 鍵の組、CF（コンプレッションフィルタ）の設定、
//     0x06 でのストリーム開始。
//   - waya0125/recgvmvp の tsdecrypt（MIT）：TS の 0x47 同期での区切り合わせの考え方。

package stream

import (
	"fmt"
	"io"
	"time"

	"rechz2w/internal/asv5211"
	"rechz2w/internal/usbfs"
)

// 既知のシード。16 バイト。
var (
	// CoaxSeed は coax（UT100B）の既知のシード。
	// I-O DATA のドライバーの解除関数も、同じ 16 バイトのシードを
	// ASIE5606 のレジスタ 0x10〜0x1f に書く（UNLOCK_ANALYSIS.md）。
	// ただし本物のシードは、ドライバーの起動時に決まる乱数から作られるため、
	// このシードが HZ2W で効くかは未検証（確信度：中）。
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

// LookupSeed は、--seed の値（"a" または "b"）から Seed を返す。
func LookupSeed(name string) (Seed, error) {
	switch name {
	case "a":
		return SeedA(), nil
	case "b":
		return SeedB(), nil
	default:
		return Seed{}, fmt.Errorf("--seed は a または b（%q）", name)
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

// writeSeed はシードを ASIE5606 のレジスタ 0x10〜0x1f に書く。
// 候補 1 の (1) にあたる平文の 0 書き（0x10〜0x1f へ 0 を 16 バイト）を
// 先に行ってから、ガード付きの書き込みでシードを書く。
func (s *Starter) writeSeed(seed Seed) error {
	if seed.PlainZeroFirst {
		zero := make([]byte, 16)
		if err := s.bridge.RegWriteMulti(s.Addr, 0x10, zero); err != nil {
			return fmt.Errorf("シードの平文の 0 書き: %w", err)
		}
	}
	// ガード付きで、1 バイトずつ書く。
	for i, b := range seed.Seed {
		if err := s.bridge.GuardedWrite(s.Addr, 0x10+byte(i), []byte{b}); err != nil {
			return fmt.Errorf("シードのガード付き書き込み（%d バイト目）: %w", i, err)
		}
	}
	return nil
}

// Start はストリーム開始の手順を実行する。実機未検証の実験的機能である。
//
// 手順：
//  1. レジスタ 0x05 に Reg05（既定 0xa0）を書く。
//  2. シードを書く（平文の 0 書き＋ガード付き書き込み、またはガード付きのみ）。
//  3. CF（コンプレッションフィルタ）の設定：0x40 = 0、0x41/0x43 = 0x1fff。
//     recfriio は 0x41/0x43 に 0x1fff を書き、続けて 0x05=0x80 を書いている。
//     ここでは 0x05 は先に書いているため、0x41/0x43 だけを書く。
//  4. 要求 0x06 を送る。
func (s *Starter) Start(seed Seed) error {
	if err := s.bridge.RegWrite(s.Addr, 0x05, s.Reg05); err != nil {
		return fmt.Errorf("レジスタ 0x05: %w", err)
	}
	if err := s.writeSeed(seed); err != nil {
		return err
	}
	if err := s.bridge.RegWrite(s.Addr, 0x40, 0x00); err != nil {
		return fmt.Errorf("CF のレジスタ 0x40: %w", err)
	}
	if err := s.bridge.RegWrite16(s.Addr, 0x41, 0x1fff); err != nil {
		return fmt.Errorf("CF のレジスタ 0x41: %w", err)
	}
	if err := s.bridge.RegWrite16(s.Addr, 0x43, 0x1fff); err != nil {
		return fmt.Errorf("CF のレジスタ 0x43: %w", err)
	}
	if err := s.bridge.StreamStart(s.Channel); err != nil {
		return fmt.Errorf("要求 0x06: %w", err)
	}
	fmt.Fprintf(s.Log, "ストリーム開始（シード %s、レジスタ 0x05=%#02x）。実機未検証の実験的機能。\n", seed.Name, s.Reg05)
	return nil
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

// TrySeeds は候補のシードを順に試す。各候補について Start（0x05、
// シードのガード付き書き込み、CF、0x06）→ trial の間だけバルク IN を
// 読んでパケット数を数え → Stop（0x07）する。DES 復号はしない
// （計算シードに対する DES 鍵の導出関数がどのコードにも無いため、
// 生パケットの数だけを数える）。
// パケットが流れた候補があれば、それを返して試行を終える。
// どの候補でも流れなければ winner は nil で、候補ごとの結果を返す。
func TrySeeds(s *Starter, src StreamSource, ep uint8, seeds []Seed, trial time.Duration, log io.Writer) (winner *Seed, results []TrialResult) {
	if log == nil {
		log = io.Discard
	}
	for i := range seeds {
		sd := seeds[i]
		if err := s.Start(sd); err != nil {
			fmt.Fprintf(log, "候補 %s: 開始に失敗: %v\n", sd.Name, err)
			results = append(results, TrialResult{Row: sd.Name, Packets: 0, Err: err})
			continue
		}
		packets, _, err := Capture(src, ep, nil, trial, io.Discard)
		_ = s.Stop()
		if err != nil {
			fmt.Fprintf(log, "候補 %s: 受信に失敗: %v\n", sd.Name, err)
			results = append(results, TrialResult{Row: sd.Name, Packets: 0, Err: err})
			continue
		}
		fmt.Fprintf(log, "候補 %s: 試行で %d パケット\n", sd.Name, packets)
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

// ChunkStream は、バルク IN のチャンクを流す受信。
type ChunkStream interface {
	// Chunks に、届いた順にデータが流れる。Stop のあとで閉じられる。
	Chunks() <-chan []byte
	// Stop は受信を止める。
	Stop()
}

// usbfsStream は usbfs.Stream を ChunkStream に合わせる。
type usbfsStream struct {
	s *usbfs.Stream
}

func (u *usbfsStream) Chunks() <-chan []byte { return u.s.Chunks }
func (u *usbfsStream) Stop()                 { u.s.Stop() }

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
	stream, err := src.StartStream(ep, 8, 4096, 8)
	if err != nil {
		return 0, 0, fmt.Errorf("ストリームの開始: %w", err)
	}
	defer stream.Stop()
	aligner := &Aligner{}
	deadline := time.Now().Add(duration)
	decrypted := make([]byte, PacketSize)
	for time.Now().Before(deadline) {
		select {
		case chunk, ok := <-stream.Chunks():
			if !ok {
				return packets, bytesRead, nil
			}
			bytesRead += int64(len(chunk))
			for _, p := range aligner.Feed(chunk) {
				if cipher != nil {
					cipher.DecryptPacket(decrypted, p)
					p = decrypted
				}
				if _, err := w.Write(p); err != nil {
					return packets, bytesRead, err
				}
				packets++
			}
		case <-time.After(time.Until(deadline)):
			return packets, bytesRead, nil
		}
	}
	return packets, bytesRead, nil
}
