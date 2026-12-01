// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
package main

import (
	"bytes"
	"strings"
	"testing"
)

// このファイルのビルダーは internal/ecm/ecm_test.go のものと同じ
// セクション形式（MPEG CRC32、PAT/PMT/ECM の見出し）で作る。
// 診断コマンドのテストは ecm パッケージのテスト用ヘルパを使えないため、
// ここに最小限の複製を置く。

func crc32MPEG(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func withCRC(sec []byte) []byte {
	c := crc32MPEG(sec)
	out := append([]byte(nil), sec...)
	return append(out, byte(c>>24), byte(c>>16), byte(c>>8), byte(c))
}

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

func buildPMT(ecmPID uint16) []byte {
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
	return withCRC(sec)
}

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

func tsPacket(pid uint16, pusi bool, cc int, payload []byte) []byte {
	p := make([]byte, 188)
	p[0] = 0x47
	p[1] = byte(pid>>8) & 0x1f
	if pusi {
		p[1] |= 0x40
	}
	p[2] = byte(pid)
	p[3] = byte(cc&0x0f) | 0x10 // adaptation_field_control=1（ペイロードのみ）
	n := copy(p[4:], payload)
	for i := 4 + n; i < 188; i++ {
		p[i] = 0xff
	}
	return p
}

func sectionPacket(pid uint16, cc int, sec []byte) []byte {
	payload := append([]byte{0x00}, sec...)
	return tsPacket(pid, true, cc, payload)
}

// testECMPayload は、放送事業者識別子 0x2a・ワーク鍵識別子 0x02 の
// ECM ペイロード（30B）。キャプチャの `00 1e 01` とは別の放送事業者で、
// プロトコル番号 0x00 だけを見る規則（973edaa）で受け取れることを確かめる。
var testECMPayload = []byte{
	0x00, 0x2a, 0x02, 0x73, 0x67, 0x0c, 0x46, 0xbe, 0xa9, 0x07,
	0x85, 0x2f, 0x5f, 0xec, 0x14, 0xac, 0x5f, 0xc9, 0xa4, 0xde,
	0x66, 0x97, 0x86, 0x63, 0x7b, 0xde, 0xdb, 0xe0, 0x45, 0xa7,
}

func TestRunFindsECM(t *testing.T) {
	// PAT（PMT PID 0x0100）→ NULL → PMT（ECM PID 0x0900）→ ECM。
	stream := []byte{}
	stream = append(stream, sectionPacket(0x0000, 0, buildPAT(0x0100))...)
	stream = append(stream, tsPacket(0x1fff, false, 0, []byte{0x00, 0x01, 0x02})...)
	stream = append(stream, sectionPacket(0x0100, 0, buildPMT(0x0900))...)
	stream = append(stream, sectionPacket(0x0900, 0, buildECMSection(testECMPayload))...)
	var out, log bytes.Buffer
	if err := run(bytes.NewReader(stream), &out, &log); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"読んだバイト数: 752（パケット数: 4）",
		"PMT の PID: 0x0100",
		"ECM の PID: 0x0900",
		"最新の ECM: 30 バイト、先頭 00 2a 02 73 67 0c 46 be",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("出力に %q が無い。出力全体:\n%s", want, got)
		}
	}
	// 抽出器の進み具合も stderr に出る。
	for _, want := range []string{
		"ECM: PAT から PMT の PID 0x0100 を見つけた。",
		"ECM: PMT の CA 記述子から ECM の PID 0x0900 を見つけた。",
		"ECM: PID 0x0900 から新しい ECM を受け取った（30 バイト、先頭 00 2a 02 73 67 0c 46 be）。",
	} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("stderr に %q が無い。stderr 全体:\n%s", want, log.String())
		}
	}
}

func TestRunNoECM(t *testing.T) {
	// PAT だけで、PMT も ECM も無い。
	stream := sectionPacket(0x0000, 0, buildPAT(0x0100))
	var out, log bytes.Buffer
	if err := run(bytes.NewReader(stream), &out, &log); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"PMT の PID: 0x0100",
		"ECM の PID: なし",
		"最新の ECM: なし",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("出力に %q が無い。出力全体:\n%s", want, got)
		}
	}
}
