// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// このファイルは新規のコードである。手順と値は、次の資料による。
//   - ARIB STD-B25（ECM セクションの構造：table_id 0x82、8 バイトの見出し、
//     末尾 4 バイトの CRC。ペイロードは「固定部 26B＋改ざん検出 4B」）。
//   - mAgicTV 起動時の USB キャプチャの解析
//     （~/workspace/hz2w-bda-analysis/CW_PATH_ANALYSIS.md：
//     40B コマンドブロックは ECM を B-CAS カードへ送る T=1 I ブロックで、
//     APDU は `90 34 00 00 1e <ECM ペイロード 30B> 00`）。
//   - waya0125/recfriio の internal/b25（MIT）：セクションの組み立て
//     （long form では dataAt=8）と、ECM の取り出し
//     （見出しのあとから CRC の前まで）の規則。移植ではなく、
//     規則だけを参考にして rechz2w 用に書き直したものである。

// Package ecm は、TS から ECM（Entitlement Control Message）を取り出す。
// PAT（PID 0x0000）→ PMT → CA 記述子（タグ 0x09）→ ECM PID の順にたどり、
// ECM セクション（table_id 0x82）を集めて、8 バイトの見出しと
// 4 バイトの CRC を除いたペイロード（30B）を、最新のものとして保持する。
// ペイロードは先頭がプロトコル番号 0x00 であることを確かめる。
// 放送事業者識別子とワーク鍵識別子は放送事業者・鍵ごとに変わるため、
// 固定値では見ない（mAgicTV キャプチャの `00 1e 01` はその放送事業者の値）。
// 生の TS バイト列（録画中のチャンクでも、
// 録画済みのファイルでも）を Feed に渡すと、最新の ECM が Latest で読める。
// Latest は mutex で守った共有の場所で、録画中の CW 交換のゴルーチンから
// 安全に読める。
package ecm

import (
	"bytes"
	"fmt"
	"io"
	"sort"
	"sync"
)

// PacketSize は TS パケットの大きさ。
const PacketSize = 188

// tableECM は ECM セクションの table_id。
const tableECM = 0x82

// ecmProtocol は ECM ペイロードの先頭 1 バイト（プロトコル番号 0x00）。
// 2 バイト目の放送事業者識別子は放送事業者ごとに変わり（ARIB STD-B25
// §3.2.3.2「放送事業者グループを識別する符号」）、3 バイト目の
// ワーク鍵識別子も鍵によって変わりうるため、ここでは見ない。
// mAgicTV キャプチャの ECM は `00 1e 01` で始まっていたが、
// それを固定値として要求すると、別の放送事業者の ECM を
// すべて捨ててしまう（2026-12-01 の ch27 で実際に起き、
// CW 交換が一度も走らなかった）。カードが ECM の正しさを
// SW で判定するため、抽出器はプロトコル番号だけを見る。
const ecmProtocol = 0x00

// crc32MPEG は MPEG-2 の CRC32（多項式 0x04C11DB7、初期値 0xFFFFFFFF、
// 最終 XOR なし）。セクション全体（CRC を含む）にかけると 0 になる。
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

// sectionAssembler は、1 つの PID の TS パケットからセクションを組み立てる。
// PUSI（payload_unit_start_indicator）のパケットで新しいセクションを始め、
// 続きのパケットで足していく。セクションがそろったら complete を返す。
type sectionAssembler struct {
	buf     []byte
	want    int // セクション全体の長さ（section_length+3）。見出しが読めていなければ -1。
	started bool
	lastCC  int // 最後に受けた continuity_counter。まだなければ -1。
}

func newSectionAssembler() *sectionAssembler {
	return &sectionAssembler{want: -1, lastCC: -1}
}

// feed はペイロードを 1 パケット分足し、そろったセクションを返す。
// pusi が真なら、ペイロードの先頭は pointer_field（セクションまでの
// 飛ばすバイト数）である。cc は continuity_counter。
func (a *sectionAssembler) feed(payload []byte, pusi bool, cc int) [][]byte {
	if pusi {
		if len(payload) < 1 {
			return nil
		}
		// pointer_field の分だけ飛ばして、新しいセクションを始める。
		skip := 1 + int(payload[0])
		if skip > len(payload) {
			return nil
		}
		a.buf = append(a.buf[:0], payload[skip:]...)
		a.want = -1
		a.started = true
		a.lastCC = cc
	} else {
		if !a.started {
			return nil
		}
		// continuity が途切れたら、組み立て中のセクションを捨てる。
		if a.lastCC >= 0 && cc != (a.lastCC+1)&0x0f {
			a.reset()
			return nil
		}
		a.buf = append(a.buf, payload...)
		a.lastCC = cc
	}
	if len(a.buf) > 4096 {
		// セクションとしては大きすぎる。ゴミとみなして捨てる。
		a.reset()
		return nil
	}
	return a.drain()
}

// drain は、たまっているバイトからそろったセクションを取り出す。
// 残りがあれば、それは次のセクションの先頭として残す
// （started は真のままにして、続きのパケットで足せるようにする）。
func (a *sectionAssembler) drain() [][]byte {
	var out [][]byte
	for {
		if a.want < 0 {
			if len(a.buf) < 3 {
				return out
			}
			// section_length は 12 ビット。
			a.want = int(a.buf[1]&0x0f)<<8 | int(a.buf[2])
			a.want += 3
		}
		if len(a.buf) < a.want {
			return out
		}
		sec := append([]byte(nil), a.buf[:a.want]...)
		out = append(out, sec)
		a.buf = append([]byte(nil), a.buf[a.want:]...)
		a.want = -1
		if len(a.buf) == 0 {
			a.started = false
			a.lastCC = -1
			return out
		}
		// 残りは次のセクションの先頭。started は真のまま。
	}
}

func (a *sectionAssembler) reset() {
	a.buf = a.buf[:0]
	a.want = -1
	a.started = false
	a.lastCC = -1
}

// Extractor は TS から ECM を取り出す。
type Extractor struct {
	mu sync.Mutex
	// buf は、Feed で渡されたバイト列のうち、まだパケットにできていない残り。
	buf []byte
	// pmtPIDs は PAT から見つけた PMT の PID。
	pmtPIDs map[uint16]bool
	// ecmPIDs は PMT の CA 記述子から見つけた ECM の PID。
	ecmPIDs map[uint16]bool
	// asm は PID ごとのセクション組み立て。
	asm map[uint16]*sectionAssembler
	// latest は最新の ECM ペイロード（コピー）。haveLatest が真のときだけ有効。
	latest     []byte
	haveLatest bool

	// Log に書く先があれば、ECM の受け取りを書く。
	Log io.Writer
}

// New は Extractor を作る。
func New() *Extractor {
	return &Extractor{
		pmtPIDs: map[uint16]bool{},
		ecmPIDs: map[uint16]bool{},
		asm:     map[uint16]*sectionAssembler{},
		Log:     io.Discard,
	}
}

// Feed は TS のバイト列を渡す。録画中のチャンクでも、録画済みのファイルの
// 内容でもよい。0x47 で区切り合わせをし、そろった 188 バイトのパケットから
// PAT・PMT・ECM を読む。パケットに満たない末尾は、次回の Feed まで残す。
func (e *Extractor) Feed(chunk []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.buf = append(e.buf, chunk...)
	for {
		i := bytes.IndexByte(e.buf, 0x47)
		if i < 0 {
			e.buf = e.buf[:0]
			return
		}
		if i > 0 {
			e.buf = e.buf[i:]
		}
		if len(e.buf) < PacketSize {
			return
		}
		// 次のパケットの 0x47 が 188 バイト先にあるか（偽の同期の排除）。
		// バッファの末尾で次のパケットが見えなければ、パケットを出す
		// （stream.Aligner と同じ考え方）。
		if len(e.buf) > PacketSize && e.buf[PacketSize] != 0x47 {
			e.buf = e.buf[1:]
			continue
		}
		pkt := append([]byte(nil), e.buf[:PacketSize]...)
		e.buf = e.buf[PacketSize:]
		e.processPacket(pkt)
	}
}

// Latest は最新の ECM ペイロード（コピー）と、ECM をまだ受け取って
// いないかどうかを返す。返したものを呼び出し側が書き換えても、
// Extractor の中身は変わらない。
func (e *Extractor) Latest() ([]byte, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.haveLatest {
		return nil, false
	}
	return append([]byte(nil), e.latest...), true
}

// ECMPIDs は、これまでに見つけた ECM の PID（昇順）を返す。
func (e *Extractor) ECMPIDs() []uint16 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sortedPIDs(e.ecmPIDs)
}

// PMTPIDs は、これまでに見つけた PMT の PID（昇順）を返す。
func (e *Extractor) PMTPIDs() []uint16 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sortedPIDs(e.pmtPIDs)
}

func (e *Extractor) sortedPIDs(m map[uint16]bool) []uint16 {
	out := make([]uint16, 0, len(m))
	for pid := range m {
		out = append(out, pid)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// processPacket は 188 バイトのパケット 1 つを処理する。
// 呼び出し側は e.mu を持っていること。
func (e *Extractor) processPacket(p []byte) {
	if len(p) != PacketSize || p[0] != 0x47 {
		return
	}
	pid := uint16(p[1]&0x1f)<<8 | uint16(p[2])
	pusi := p[1]&0x40 != 0
	afc := (p[3] >> 4) & 0x03
	if afc == 0 || afc == 2 {
		return // ペイロードが無い。
	}
	off := 4
	if afc == 3 {
		off += 1 + int(p[4])
	}
	if off >= PacketSize {
		return
	}
	payload := p[off:]
	cc := int(p[3] & 0x0f)
	if pid != 0 && !e.pmtPIDs[pid] && !e.ecmPIDs[pid] {
		return // PAT・PMT・ECM 以外の PID は読まない。
	}
	a := e.asm[pid]
	if a == nil {
		a = newSectionAssembler()
		e.asm[pid] = a
	}
	for _, sec := range a.feed(payload, pusi, cc) {
		e.handleSection(pid, sec)
	}
}

// handleSection は、そろったセクション 1 つを PID 別に処理する。
// 呼び出し側は e.mu を持っていること。
func (e *Extractor) handleSection(pid uint16, sec []byte) {
	if len(sec) < 3 {
		return
	}
	// long form（section_syntax_indicator=1）のセクションは CRC を確かめる。
	if sec[1]&0x80 != 0 {
		if crc32MPEG(sec) != 0 {
			fmt.Fprintf(e.Log, "ECM: PID %#04x のセクションの CRC が合わない（table_id %#02x）。\n", pid, sec[0])
			return
		}
	}
	switch {
	case pid == 0:
		e.parsePAT(sec)
	case e.pmtPIDs[pid]:
		e.parsePMT(sec)
	case e.ecmPIDs[pid]:
		e.parseECM(pid, sec)
	}
}

// parsePAT は PAT セクションから PMT の PID を取り出す。
func (e *Extractor) parsePAT(sec []byte) {
	if len(sec) < 8 || sec[0] != 0x00 {
		return
	}
	sectionLength := int(sec[1]&0x0f)<<8 | int(sec[2])
	end := 3 + sectionLength - 4 // 末尾 4 バイトは CRC。
	if end > len(sec) {
		end = len(sec)
	}
	for i := 8; i+4 <= end; i += 4 {
		program := uint16(sec[i])<<8 | uint16(sec[i+1])
		pmtPID := uint16(sec[i+2]&0x1f)<<8 | uint16(sec[i+3])
		if program == 0 {
			continue // NIT の PID。PMT ではない。
		}
		if !e.pmtPIDs[pmtPID] {
			e.pmtPIDs[pmtPID] = true
			fmt.Fprintf(e.Log, "ECM: PAT から PMT の PID %#04x を見つけた。\n", pmtPID)
		}
	}
}

// parsePMT は PMT セクションから CA 記述子（タグ 0x09）の ECM PID を取り出す。
func (e *Extractor) parsePMT(sec []byte) {
	if len(sec) < 12 || sec[0] != 0x02 {
		return
	}
	sectionLength := int(sec[1]&0x0f)<<8 | int(sec[2])
	end := 3 + sectionLength - 4 // 末尾 4 バイトは CRC。
	if end > len(sec) {
		end = len(sec)
	}
	programInfoLength := int(sec[10]&0x0f)<<8 | int(sec[11])
	// program_info の記述子。
	e.scanDescriptors(sec[12:min(12+programInfoLength, end)])
	// ストリームごとの ES_info の記述子。
	i := 12 + programInfoLength
	for i+5 <= end {
		esInfoLength := int(sec[i+3]&0x0f)<<8 | int(sec[i+4])
		e.scanDescriptors(sec[i+5 : min(i+5+esInfoLength, end)])
		i += 5 + esInfoLength
	}
}

// scanDescriptors は記述子の並びから CA 記述子（タグ 0x09）を探し、
// その CA_PID を ECM の PID として記録する。
func (e *Extractor) scanDescriptors(descs []byte) {
	for i := 0; i+2 <= len(descs); {
		tag := descs[i]
		length := int(descs[i+1])
		if i+2+length > len(descs) {
			return
		}
		if tag == 0x09 && length >= 4 {
			// CA 記述子：[tag, length, CA_system_ID(2B), reserved(3bit)+CA_PID(13bit)]。
			caPID := uint16(descs[i+4]&0x1f)<<8 | uint16(descs[i+5])
			if !e.ecmPIDs[caPID] {
				e.ecmPIDs[caPID] = true
				fmt.Fprintf(e.Log, "ECM: PMT の CA 記述子から ECM の PID %#04x を見つけた。\n", caPID)
			}
		}
		i += 2 + length
	}
}

// parseECM は ECM セクションからペイロードを取り出し、最新の ECM とする。
func (e *Extractor) parseECM(pid uint16, sec []byte) {
	if len(sec) < 12 || sec[0] != tableECM {
		return
	}
	// 8 バイトの見出しを除き、末尾 4 バイトの CRC を除いたものがペイロード。
	payload := append([]byte(nil), sec[8:len(sec)-4]...)
	// プロトコル番号だけを見る。放送事業者識別子とワーク鍵識別子は
	// 放送事業者・鍵ごとに変わるため、固定値で弾いてはいけない。
	if len(payload) < 1 || payload[0] != ecmProtocol {
		fmt.Fprintf(e.Log, "ECM: PID %#04x のペイロードの先頭（プロトコル番号）が 00 ではない（% x）。送らない。\n", pid, payload[:min(3, len(payload))])
		return
	}
	if e.haveLatest && bytes.Equal(payload, e.latest) {
		return // 変わっていない。
	}
	e.latest = payload
	e.haveLatest = true
	fmt.Fprintf(e.Log, "ECM: PID %#04x から新しい ECM を受け取った（%d バイト、先頭 % x）。\n", pid, len(payload), payload[:min(8, len(payload))])
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
