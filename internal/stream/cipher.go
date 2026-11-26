// SPDX-License-Identifier: MIT
// Copyright (c) 2026 waya0125
// Copyright (c) 2026 musemugi1980
//
// このファイルは waya0125/recfriio の internal/asie5606/stream_cipher.go
// （MIT）を HZ2W 用に写したものである。変更点：whitening と 2 つの DES 鍵を
// 引数化し、シードごとに違う鍵の組を使えるようにしたこと。
// recfriio の値はシード全部 0 のときのもので、ここでは既定の組として残している。
// coax シードのときの鍵の組は、recfriio の docs/QRS-UT100B.md の記述による。

// Package stream は、ASIE5606 の DES を外す処理と、TS の受信開始・区切り合わせを扱う。
package stream

import (
	"crypto/cipher"
	"crypto/des"
	"fmt"
)

// PacketSize は TS のパケットの大きさ。
const PacketSize = 188

// StreamCipher は ASIE5606 が USB 転送でかける DES を外す。
//
// 外し方（recfriio の stream_cipher.go と同じ）：
//  1. 4 バイトのヘッダーはそのまま。
//  2. 残りの 184 バイトに、8 バイト周期の値 whitening を XOR する。
//  3. 先頭の 128 バイトを DES 鍵 keyHead で、残りの 56 バイトを DES 鍵 keyTail で、ECB で復号する。
//
// これは基板の中の IC どうしの転送にかかる暗号で、放送の暗号（ARIB STD-B25、MULTI2）とは
// 別のもの。ここで外したあとの TS は、放送のスクランブルがかかったまま。
type StreamCipher struct {
	whitening  [8]byte
	head, tail cipher.Block
}

// NewStreamCipher は、whitening と 2 つの DES 鍵から StreamCipher を作る。
func NewStreamCipher(whitening [8]byte, keyHead, keyTail []byte) (*StreamCipher, error) {
	head, err := des.NewCipher(keyHead)
	if err != nil {
		return nil, fmt.Errorf("DES の鍵（先頭）が作れない: %w", err)
	}
	tail, err := des.NewCipher(keyTail)
	if err != nil {
		return nil, fmt.Errorf("DES の鍵（末尾）が作れない: %w", err)
	}
	return &StreamCipher{whitening: whitening, head: head, tail: tail}, nil
}

// ZeroSeedCipher は、シード全部 0 のときの StreamCipher を作る。
// whitening と鍵は、recfriio が実機（約 2.8 万パケット）で検証した値。
func ZeroSeedCipher() (*StreamCipher, error) {
	return NewStreamCipher(
		[8]byte{0x00, 0x00, 0xb1, 0xf2, 0x00, 0x04, 0xf2, 0x04},
		[]byte{0xbc, 0x8c, 0x73, 0xe9, 0x0e, 0x68, 0x31, 0x23},
		[]byte{0xec, 0x15, 0x80, 0x01, 0x80, 0x7f, 0x80, 0x80},
	)
}

// CoaxSeedCipher は、coax の 16 バイトシードのときの StreamCipher を作る。
// whitening は全部 0、鍵は recfriio の docs/QRS-UT100B.md の記述による
// （実機で 100% 復号を確認した値。stream_cipher.go には無い）。
func CoaxSeedCipher() (*StreamCipher, error) {
	return NewStreamCipher(
		[8]byte{},
		[]byte{0x0c, 0xac, 0x70, 0xe0, 0x0c, 0x68, 0x30, 0xa0},
		[]byte{0xac, 0x04, 0x90, 0x84, 0x80, 0x04, 0x80, 0xc0},
	)
}

// DecryptPacket は 188 バイトのパケット src の DES を外して dst に書く
// （dst と src は同じでもよい）。B25 のスクランブルはそのまま残る。
func (d *StreamCipher) DecryptPacket(dst, src []byte) {
	_ = dst[PacketSize-1]
	_ = src[PacketSize-1]
	var block [8]byte
	copy(dst[:4], src[:4])
	for i := 4; i < PacketSize; i += 8 {
		n := min(8, PacketSize-i)
		for j := range n {
			block[j] = src[i+j] ^ d.whitening[j]
		}
		if i < 4+128 {
			d.head.Decrypt(block[:], block[:])
		} else {
			d.tail.Decrypt(block[:], block[:])
		}
		copy(dst[i:i+n], block[:n])
	}
}

// EncryptPacket は試験用の暗号化（DecryptPacket の逆）。実機の TS には使わない。
func (d *StreamCipher) EncryptPacket(dst, src []byte) {
	_ = dst[PacketSize-1]
	_ = src[PacketSize-1]
	var block [8]byte
	copy(dst[:4], src[:4])
	for i := 4; i < PacketSize; i += 8 {
		n := min(8, PacketSize-i)
		copy(block[:], src[i:i+n])
		if i < 4+128 {
			d.head.Encrypt(block[:], block[:])
		} else {
			d.tail.Encrypt(block[:], block[:])
		}
		for j := range n {
			dst[i+j] = block[j] ^ d.whitening[j]
		}
	}
}
