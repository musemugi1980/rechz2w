// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
package ecm

import (
	"bytes"
	"testing"
)

// testECMPayload は、mAgicTV 起動時キャプチャの 40B ブロック #0 の
// ECM ペイロード（30B）。CW_PATH_ANALYSIS.md §1.2 の norm40 の
// バイト 8–37（`00 1e 01` で始まる）。
var testECMPayload = []byte{
	0x00, 0x1e, 0x01, 0x73, 0x67, 0x0c, 0x46, 0xbe, 0xa9, 0x07,
	0x85, 0x2f, 0x5f, 0xec, 0x14, 0xac, 0x5f, 0xc9, 0xa4, 0xde,
	0x66, 0x97, 0x86, 0x63, 0x7b, 0xde, 0xdb, 0xe0, 0x45, 0xa7,
}

func TestCRC32MPEG(t *testing.T) {
	// CRC-32/MPEG-2 の既知の検査値（"123456789" → 0x0376e6e7）。
	if got := crc32MPEG([]byte("123456789")); got != 0x0376e6e7 {
		t.Fatalf("crc32MPEG(\"123456789\") は 0x0376e6e7 のはずが %#08x", got)
	}
	// CRC を付けたセクション全体の CRC は 0 になる。
	sec := withCRC([]byte{0x82, 0x80, 0x27, 0x00, 0x01, 0xc1, 0x00, 0x00})
	if got := crc32MPEG(sec); got != 0 {
		t.Fatalf("CRC 付きセクションの CRC は 0 のはずが %#08x", got)
	}
	// 1 バイト壊すと 0 ではなくなる。
	bad := append([]byte(nil), sec...)
	bad[10] ^= 0x01
	if crc32MPEG(bad) == 0 {
		t.Fatalf("壊したセクションの CRC が 0 になってしまった")
	}
}

// withCRC はセクション（CRC を除く）に MPEG CRC32 を付けて返す。
func withCRC(sec []byte) []byte {
	c := crc32MPEG(sec)
	out := append([]byte(nil), sec...)
	return append(out, byte(c>>24), byte(c>>16), byte(c>>8), byte(c))
}

// buildPAT は、番組 1 → PMT PID の PAT セクションを作る。
func buildPAT(pmtPID uint16) []byte {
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
	return withCRC(sec)
}

// buildPMT は、CA 記述子（ECM PID）を含む PMT セクションを作る。
func buildPMT(ecmPID uint16) []byte {
	// program_info の CA 記述子：タグ 0x09、長さ 4、
	// CA_system_ID 0x0001、CA_PID。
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
	// ストリームは無し。section_length を直す。
	sectionLength := len(sec) - 3 + 4 // 見出しのあとから CRC まで。
	sec[1] = 0xb0 | byte(sectionLength>>8)
	sec[2] = byte(sectionLength)
	sec[10] = 0xf0 | byte(len(ca)>>8)
	sec[11] = byte(len(ca))
	return withCRC(sec)
}

// buildECMSection は、ペイロード（30B）から ECM セクションを作る。
// 見出し 8 バイト（table_id 0x82、section_length、
// service_id・version・section_number・last_section_number）＋
// ペイロード＋CRC。
func buildECMSection(payload []byte) []byte {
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
	return withCRC(sec)
}

// tsPacket は 188 バイトの TS パケットを作る。payload はペイロード
// （PUSI なら先頭に pointer_field を含む）。足りない分は 0xff で埋める。
func tsPacket(pid uint16, pusi bool, cc int, payload []byte) []byte {
	p := make([]byte, PacketSize)
	p[0] = 0x47
	p[1] = byte(pid>>8) & 0x1f
	if pusi {
		p[1] |= 0x40
	}
	p[2] = byte(pid)
	p[3] = byte(cc&0x0f) | 0x10 // adaptation_field_control=1（ペイロードのみ）
	n := copy(p[4:], payload)
	for i := 4 + n; i < PacketSize; i++ {
		p[i] = 0xff
	}
	return p
}

// sectionPacket は、セクション 1 つを PUSI パケット（pointer_field=0）にしたもの。
func sectionPacket(pid uint16, cc int, sec []byte) []byte {
	payload := append([]byte{0x00}, sec...)
	return tsPacket(pid, true, cc, payload)
}

func TestExtractorECM(t *testing.T) {
	ext := New()
	// PAT（PMT PID 0x0100）→ PMT（ECM PID 0x0900）→ ECM。
	// 間に NULL パケット（PID 0x1fff）とゴミを挟む。
	stream := []byte{}
	stream = append(stream, sectionPacket(0x0000, 0, buildPAT(0x0100))...)
	stream = append(stream, tsPacket(0x1fff, false, 0, []byte{0x00, 0x01, 0x02})...)
	stream = append(stream, sectionPacket(0x0100, 0, buildPMT(0x0900))...)
	stream = append(stream, sectionPacket(0x0900, 0, buildECMSection(testECMPayload))...)
	// 100 バイトずつに切って Feed する（チャンクの区切りへの耐性）。
	for i := 0; i < len(stream); i += 100 {
		end := i + 100
		if end > len(stream) {
			end = len(stream)
		}
		ext.Feed(stream[i:end])
	}
	ecm, ok := ext.Latest()
	if !ok {
		t.Fatalf("ECM が受け取れていない")
	}
	if !bytes.Equal(ecm, testECMPayload) {
		t.Fatalf("ECM は % x のはずが % x", testECMPayload, ecm)
	}
	ecmPIDs := ext.ECMPIDs()
	if len(ecmPIDs) != 1 || ecmPIDs[0] != 0x0900 {
		t.Fatalf("ECM の PID は [0x0900] のはずが %#04x", ecmPIDs)
	}
	pmtPIDs := ext.PMTPIDs()
	if len(pmtPIDs) != 1 || pmtPIDs[0] != 0x0100 {
		t.Fatalf("PMT の PID は [0x0100] のはずが %#04x", pmtPIDs)
	}
}

func TestSectionAssemblerSplit(t *testing.T) {
	// 大きなセクションを 2 回に分けて足す（パディング無し）。
	sec := buildPMTLarge(0x0900, 40)
	a := newSectionAssembler()
	// PUSI のペイロードは先頭に pointer_field（0）を含む。
	first := append([]byte{0x00}, sec[:100]...)
	if got := a.feed(first, true, 0); len(got) != 0 {
		t.Fatalf("前半だけではセクションがそろってはいけない")
	}
	got := a.feed(sec[100:], false, 1)
	if len(got) != 1 || !bytes.Equal(got[0], sec) {
		t.Fatalf("分かれたセクションが組み立てられていない（%d 個）", len(got))
	}
}

func TestExtractorOnePacketPerFeed(t *testing.T) {
	// 録画中の呼び出しと同じく、188 バイトのパケット 1 つずつ Feed する。
	// Feed はチャンクの区切りに依存しないはずで、100 バイトずつ切る
	// TestExtractorECM と同じ結果になることを確かめる。
	ext := New()
	stream := []byte{}
	stream = append(stream, sectionPacket(0x0000, 0, buildPAT(0x0100))...)
	stream = append(stream, tsPacket(0x1fff, false, 0, []byte{0x00, 0x01, 0x02})...)
	stream = append(stream, sectionPacket(0x0100, 0, buildPMT(0x0900))...)
	stream = append(stream, sectionPacket(0x0900, 0, buildECMSection(testECMPayload))...)
	for i := 0; i < len(stream); i += PacketSize {
		ext.Feed(stream[i : i+PacketSize])
	}
	ecm, ok := ext.Latest()
	if !ok {
		t.Fatalf("ECM が受け取れていない")
	}
	if !bytes.Equal(ecm, testECMPayload) {
		t.Fatalf("ECM は % x のはずが % x", testECMPayload, ecm)
	}
	ecmPIDs := ext.ECMPIDs()
	if len(ecmPIDs) != 1 || ecmPIDs[0] != 0x0900 {
		t.Fatalf("ECM の PID は [0x0900] のはずが %#04x", ecmPIDs)
	}
	pmtPIDs := ext.PMTPIDs()
	if len(pmtPIDs) != 1 || pmtPIDs[0] != 0x0100 {
		t.Fatalf("PMT の PID は [0x0100] のはずが %#04x", pmtPIDs)
	}
}

func TestExtractorECMSplitSection(t *testing.T) {
	// 大きな PMT（40 ストリーム、222 バイト）を 2 パケットに分ける。
	// 実際の TS では、セクションが分かれるときはパケットがセクションの
	// データでいっぱいになる（途中に 0xff の詰め物は入らない）。
	ext := New()
	ext.Feed(sectionPacket(0x0000, 0, buildPAT(0x0100)))
	pmt := buildPMTLarge(0x0900, 40)
	// 1 パケット目は PUSI で、pointer_field 1 バイト＋セクションの先頭 183 バイト。
	first := append([]byte{0x00}, pmt[:183]...)
	ext.Feed(tsPacket(0x0100, true, 0, first))
	// 2 パケット目は続き（残り 39 バイト）。
	ext.Feed(tsPacket(0x0100, false, 1, pmt[183:]))
	ext.Feed(sectionPacket(0x0900, 0, buildECMSection(testECMPayload)))
	ecm, ok := ext.Latest()
	if !ok {
		t.Fatalf("大きな PMT が分かれても ECM が受け取れていない")
	}
	if !bytes.Equal(ecm, testECMPayload) {
		t.Fatalf("ECM は % x のはずが % x", testECMPayload, ecm)
	}
	if len(ext.ECMPIDs()) != 1 || ext.ECMPIDs()[0] != 0x0900 {
		t.Fatalf("ECM の PID は [0x0900] のはずが %#04x", ext.ECMPIDs())
	}
}

// buildPMTLarge は、ダミーのストリームを n 個持つ大きな PMT セクションを作る。
// CA 記述子（ECM PID）を含む。セクションが 183 バイトを超える大きさになる。
func buildPMTLarge(ecmPID uint16, n int) []byte {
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
	for i := 0; i < n; i++ {
		// ダミーのストリーム：種別 0x06、PID 0x0200+i、ES_info なし。
		pid := 0x0200 + uint16(i)
		sec = append(sec, 0x06, byte(0xe0|(pid>>8)), byte(pid), 0xf0, 0x00)
	}
	sectionLength := len(sec) - 3 + 4
	sec[1] = 0xb0 | byte(sectionLength>>8)
	sec[2] = byte(sectionLength)
	sec[10] = 0xf0 | byte(len(ca)>>8)
	sec[11] = byte(len(ca))
	return withCRC(sec)
}

func TestExtractorBadCRC(t *testing.T) {
	ext := New()
	ext.Feed(sectionPacket(0x0000, 0, buildPAT(0x0100)))
	ext.Feed(sectionPacket(0x0100, 0, buildPMT(0x0900)))
	sec := buildECMSection(testECMPayload)
	sec[10] ^= 0x01 // ペイロードを壊す（CRC が合わなくなる）。
	ext.Feed(sectionPacket(0x0900, 0, sec))
	if _, ok := ext.Latest(); ok {
		t.Fatalf("CRC が合わない ECM が受け取れてしまった")
	}
}

func TestExtractorBadPrefix(t *testing.T) {
	ext := New()
	ext.Feed(sectionPacket(0x0000, 0, buildPAT(0x0100)))
	ext.Feed(sectionPacket(0x0100, 0, buildPMT(0x0900)))
	bad := append([]byte(nil), testECMPayload...)
	bad[0] = 0x01 // 先頭が 00 1e 01 ではない。
	ext.Feed(sectionPacket(0x0900, 0, buildECMSection(bad)))
	if _, ok := ext.Latest(); ok {
		t.Fatalf("先頭が 00 1e 01 ではない ECM が受け取れてしまった")
	}
}

func TestExtractorOtherBroadcaster(t *testing.T) {
	// 放送事業者識別子（2 バイト目）とワーク鍵識別子（3 バイト目）は
	// 放送事業者・鍵ごとに変わる（ARIB STD-B25 §3.2.3.2）。
	// mAgicTV キャプチャの `00 1e 01` と違う ECM も受け取ること。
	// 2026-12-01 の ch27 で、00 1e 01 固定の検査が ECM を
	// すべて捨てて CW 交換が一度も走らなかった。
	ext := New()
	ext.Feed(sectionPacket(0x0000, 0, buildPAT(0x0100)))
	ext.Feed(sectionPacket(0x0100, 0, buildPMT(0x0900)))
	other := append([]byte(nil), testECMPayload...)
	other[1] = 0x2a // 放送事業者識別子が 0x1e ではない。
	other[2] = 0x02 // ワーク鍵識別子が 0x01 ではない。
	ext.Feed(sectionPacket(0x0900, 0, buildECMSection(other)))
	ecm, ok := ext.Latest()
	if !ok {
		t.Fatalf("放送事業者識別子が違う ECM が受け取れていない")
	}
	if !bytes.Equal(ecm, other) {
		t.Fatalf("ECM は % x のはずが % x", other, ecm)
	}
}

func TestExtractorLatestCopy(t *testing.T) {
	ext := New()
	ext.Feed(sectionPacket(0x0000, 0, buildPAT(0x0100)))
	ext.Feed(sectionPacket(0x0100, 0, buildPMT(0x0900)))
	ext.Feed(sectionPacket(0x0900, 0, buildECMSection(testECMPayload)))
	ecm, ok := ext.Latest()
	if !ok {
		t.Fatalf("ECM が受け取れていない")
	}
	// 返したものを書き換えても、Extractor の中身は変わらない。
	ecm[0] = 0xff
	ecm2, ok := ext.Latest()
	if !ok || !bytes.Equal(ecm2, testECMPayload) {
		t.Fatalf("Latest の返り値を書き換えたら中身が変わってしまった: % x", ecm2)
	}
}

func TestExtractorNoECM(t *testing.T) {
	ext := New()
	ext.Feed(sectionPacket(0x0000, 0, buildPAT(0x0100)))
	ext.Feed(sectionPacket(0x0100, 0, buildPMT(0x0900)))
	if _, ok := ext.Latest(); ok {
		t.Fatalf("ECM が無いのに受け取れたことになっている")
	}
	if len(ext.ECMPIDs()) != 1 || ext.ECMPIDs()[0] != 0x0900 {
		t.Fatalf("ECM の PID は見つかっているはずが %#04x", ext.ECMPIDs())
	}
}
