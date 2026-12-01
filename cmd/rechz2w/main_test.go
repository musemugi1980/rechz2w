// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
package main

import (
	"bytes"
	"testing"

	"rechz2w/internal/ecm"
	"rechz2w/internal/stream"
)

// testCRC32MPEG は MPEG-2 の CRC32（多項式 0x04C11DB7、初期値 0xffffffff、
// 反転なし）。ecm パッケージの crc32MPEG と同じもの。
func testCRC32MPEG(data []byte) uint32 {
	crc := uint32(0xffffffff)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// testWithCRC はセクション（CRC を除く）に MPEG CRC32 を付けて返す。
func testWithCRC(sec []byte) []byte {
	c := testCRC32MPEG(sec)
	out := append([]byte(nil), sec...)
	return append(out, byte(c>>24), byte(c>>16), byte(c>>8), byte(c))
}

// testBuildPAT は、番組 1 → PMT PID の PAT セクションを作る。
func testBuildPAT(pmtPID uint16) []byte {
	sec := []byte{
		0x00,       // table_id
		0xb0, 0x0d, // section_syntax_indicator=1、section_length=13
		0x00, 0x01, // transport_stream_id
		0xc1,       // version/current_next
		0x00,       // section_number
		0x00,       // last_section_number
		0x00, 0x01, // program_number=1
		byte(0xe0 | (pmtPID >> 8)), byte(pmtPID), // PMT PID
	}
	return testWithCRC(sec)
}

// testBuildPMT は、CA 記述子（ECM PID）を含む PMT セクションを作る。
func testBuildPMT(ecmPID uint16) []byte {
	ca := []byte{0x09, 0x04, 0x00, 0x01, byte(0xe0 | (ecmPID >> 8)), byte(ecmPID)}
	sec := []byte{
		0x02,       // table_id
		0xb0, 0x00, // section_length（あとで直す）
		0x00, 0x01, // program_number=1
		0xc1,       // version/current_next
		0x00,       // section_number
		0x00,       // last_section_number
		0xe1, 0x00, // PCR PID 0x0100
		0xf0, 0x00, // program_info_length（あとで直す）
	}
	sec = append(sec, ca...)
	sectionLength := len(sec) - 3 + 4
	sec[1] = 0xb0 | byte(sectionLength>>8)
	sec[2] = byte(sectionLength)
	sec[10] = 0xf0 | byte(len(ca)>>8)
	sec[11] = byte(len(ca))
	return testWithCRC(sec)
}

// testBuildECMSection は、ペイロード（30B）から ECM セクションを作る。
func testBuildECMSection(payload []byte) []byte {
	sec := []byte{
		0x82,       // table_id
		0xb0, 0x00, // section_length（あとで直す）
		0x00, 0x01, // service_id
		0xc1, // version/current_next
		0x00, // section_number
		0x00, // last_section_number
	}
	sec = append(sec, payload...)
	sectionLength := len(sec) - 3 + 4
	sec[1] = 0xb0 | byte(sectionLength>>8)
	sec[2] = byte(sectionLength)
	return testWithCRC(sec)
}

// testTSPacket は 188 バイトの TS パケットを作る。
func testTSPacket(pid uint16, pusi bool, cc int, payload []byte) []byte {
	p := make([]byte, stream.PacketSize)
	p[0] = 0x47
	p[1] = byte(pid>>8) & 0x1f
	if pusi {
		p[1] |= 0x40
	}
	p[2] = byte(pid)
	p[3] = byte(cc&0x0f) | 0x10 // adaptation_field_control=1（ペイロードのみ）
	n := copy(p[4:], payload)
	for i := 4 + n; i < stream.PacketSize; i++ {
		p[i] = 0xff
	}
	return p
}

// testSectionPacket は、セクション 1 つを PUSI パケット（pointer_field=0）にしたもの。
func testSectionPacket(pid uint16, cc int, sec []byte) []byte {
	payload := append([]byte{0x00}, sec...)
	return testTSPacket(pid, true, cc, payload)
}

// testECMClearTS は、合成 TS（平文）と、その中の ECM ペイロード（30B）を返す。
// PAT → PMT（ECM PID 0x0901）→ ECM セクションの順。
// ECM ペイロードは、mAgicTV 起動時キャプチャの 40B ブロック #0 のもの
// （30B、`00 1e 01` で始まる）。
func testECMClearTS() (clear []byte, payload []byte) {
	payload = []byte{
		0x00, 0x1e, 0x01, 0x73, 0x67, 0x0c, 0x46, 0xbe, 0xa9, 0x07,
		0x85, 0x2f, 0x5f, 0xec, 0x14, 0xac, 0x5f, 0xc9, 0xa4, 0xde,
		0x66, 0x97, 0x86, 0x63, 0x7b, 0xde, 0xdb, 0xe0, 0x45, 0xa7,
	}
	clear = append(clear, testSectionPacket(0x0000, 0, testBuildPAT(0x0100))...)
	clear = append(clear, testSectionPacket(0x0100, 0, testBuildPMT(0x0901))...)
	clear = append(clear, testSectionPacket(0x0901, 0, testBuildECMSection(payload))...)
	return clear, payload
}

func TestFeedPreToExtractor(t *testing.T) {
	// CRC の検査値（"123456789" → 0x0376e6e7）。ここが違うと、
	// あとのセクションがすべて CRC 不一致で弾かれる。
	if got := testCRC32MPEG([]byte("123456789")); got != 0x0376e6e7 {
		t.Fatalf("CRC32/MPEG の検査値が 0x0376e6e7 のはずが %#08x", got)
	}
	// 合成 TS（平文）: PAT → PMT（ECM PID 0x0901）→ ECM セクション。
	clear, payload := testECMClearTS()
	// --seed b の DES で暗号化し、pre チャンク（100 バイトずつ）に切る。
	cipher, err := stream.ZeroSeedCipher()
	if err != nil {
		t.Fatalf("ZeroSeedCipher: %v", err)
	}
	enc := make([]byte, len(clear))
	for i := 0; i < len(clear); i += stream.PacketSize {
		cipher.EncryptPacket(enc[i:i+stream.PacketSize], clear[i:i+stream.PacketSize])
	}
	var pre [][]byte
	for i := 0; i < len(enc); i += 100 {
		end := i + 100
		if end > len(enc) {
			end = len(enc)
		}
		pre = append(pre, enc[i:end])
	}
	ext := ecm.New()
	packets, ecmFound := feedPreToExtractor(pre, cipher, ext)
	if packets != 3 || !ecmFound {
		t.Fatalf("pre-feed は 3 パケット・ECM ありのはずが %d パケット・ECM %v", packets, ecmFound)
	}
	got, ok := ext.Latest()
	if !ok {
		t.Fatalf("pre チャンクを先に流したのに ECM が受け取れていない")
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("ECM は % x のはずが % x", payload, got)
	}
	// cipher が nil（--seed calc と同じ）なら何もしない。
	ext2 := ecm.New()
	n2, ecm2 := feedPreToExtractor(pre, nil, ext2)
	if n2 != 0 || ecm2 {
		t.Fatalf("cipher が nil なのに %d パケット・ECM %v", n2, ecm2)
	}
	if _, ok := ext2.Latest(); ok {
		t.Fatalf("cipher が nil なのに ECM が見つかった")
	}
	// 同じパケットをもう一度流しても（CaptureStreamBuffered の再送）、
	// ECM は同じまま（抽出器は冪等）。
	ext.Feed(clear)
	got2, ok := ext.Latest()
	if !ok || !bytes.Equal(got2, payload) {
		t.Fatalf("再送のあと ECM が変わった：% x（%v）", got2, ok)
	}
}

func TestECMFeedWriterGate(t *testing.T) {
	// ecmFeedWriter は、ready() が真になるまでファイルには書かない
	// （抽出器には常に流す）。最初の CW が取れるまで、スクランブル
	// されたままのパケットをファイルに入れないためのもの。
	// 合成 TS（平文）: PAT → PMT（ECM PID 0x0901）→ ECM セクション。
	clear, payload := testECMClearTS()
	var buf bytes.Buffer
	ext := ecm.New()
	ready := false
	w := &ecmFeedWriter{w: &buf, ext: ext, ready: func() bool { return ready }}
	// ready が偽のあいだは、ファイルには何も書かないが、
	// 抽出器には流れる（ECM が見つかる）。dropped が増える。
	for i := 0; i < len(clear); i += stream.PacketSize {
		if _, err := w.Write(clear[i : i+stream.PacketSize]); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("ready が偽なのに %d バイト書かれた", buf.Len())
	}
	if w.dropped != 3 {
		t.Fatalf("書き出さなかったパケットは 3 個のはずが %d 個", w.dropped)
	}
	got, ok := ext.Latest()
	if !ok || !bytes.Equal(got, payload) {
		t.Fatalf("抽出器に ECM が届いていない：% x（%v）", got, ok)
	}
	// ready が真になれば、書く。
	ready = true
	for i := 0; i < len(clear); i += stream.PacketSize {
		if _, err := w.Write(clear[i : i+stream.PacketSize]); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if buf.Len() != len(clear) {
		t.Fatalf("ready が真のあと %d バイト書かれるはずが %d バイト", len(clear), buf.Len())
	}
	if w.dropped != 3 {
		t.Fatalf("ready が真のあと dropped が増えた：%d", w.dropped)
	}
	// ready が nil なら常に書く。
	var buf2 bytes.Buffer
	ext2 := ecm.New()
	w2 := &ecmFeedWriter{w: &buf2, ext: ext2}
	if _, err := w2.Write(clear[:stream.PacketSize]); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if buf2.Len() != stream.PacketSize {
		t.Fatalf("ready が nil なのに書かれていない：%d バイト", buf2.Len())
	}
	if w2.dropped != 0 {
		t.Fatalf("ready が nil なのに dropped が %d", w2.dropped)
	}
}
