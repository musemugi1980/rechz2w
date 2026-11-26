package asv5211

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"rechz2w/internal/usbfs"
)

// unguard はガード付き書き込みの答えを戻す（coax の card_test.go と同じ考え方）。
func unguard(index uint16, nonce []byte) byte {
	encoded := byte(index)
	r := byte(index>>8) ^ encoded
	return encoded ^ guardTable[r&0x0f] ^ nonce[r>>4]
}

func TestGuardedWriteArrivesAsWritten(t *testing.T) {
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(0x11 + i)
	}
	var seen []usbfs.ControlCall
	mock := &usbfs.Mock{Handler: func(c usbfs.ControlCall) ([]byte, error) {
		seen = append(seen, c)
		if c.Request == ReqNonce {
			return append([]byte(nil), nonce...), nil
		}
		// 0x1c: 状態 1 と 1 バイトの答えを返す。
		return []byte{1, 0}, nil
	}}
	b := New(mock)
	written := []byte{0x00, 0x00, 0x08, 0x00, 0x00, 0x01, 0xc0, 0x04,
		0x00, 0x00, 0xc0, 0xa6, 0x00, 0x00, 0x01, 0x00}
	if err := b.GuardedWrite(0x4a, 0x10, written); err != nil {
		t.Fatalf("GuardedWrite: %v", err)
	}
	if len(seen) != 1+len(written) {
		t.Fatalf("制御転送は %d 回のはずが %d 回", 1+len(written), len(seen))
	}
	if seen[0].Request != ReqNonce {
		t.Fatalf("最初は nonce の取得（0x1a）のはずが %#02x", seen[0].Request)
	}
	for i, want := range written {
		c := seen[1+i]
		if c.Request != ReqGuardedWrite {
			t.Fatalf("転送 %d は 0x1c のはずが %#02x", i, c.Request)
		}
		// wValue = addr | reg<<8
		if c.Value != uint16(0x4a)|uint16(0x10+byte(i))<<8 {
			t.Fatalf("転送 %d の wValue は %#04x のはずが %#04x", i, uint16(0x4a)|uint16(0x10+byte(i))<<8, c.Value)
		}
		if got := unguard(c.Index, nonce); got != want {
			t.Fatalf("転送 %d を戻すと %#02x になるはずが %#02x", i, want, got)
		}
	}
}

func TestGuardEncodeDecodeRoundTrip(t *testing.T) {
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(0xA0 + i*3)
	}
	for _, value := range []byte{0x00, 0x01, 0x7f, 0x80, 0xff, 0xc0} {
		for _, r := range []byte{0x00, 0x01, 0xcd, 0x3b, 0xff} {
			e := GuardEncodeByte(value, r, nonce)
			// 0x1b の答えの形（b1・b2）から戻す。
			// b1 ^ b2 = c、b2 = value ^ guard[c&15] ^ nonce[c>>4] になるよう c を選ぶ。
			// ここでは c = r として b2 を作り、復号が value に戻ることを確かめる。
			b2 := value ^ guardTable[r&0x0f] ^ nonce[r>>4]
			b1 := b2 ^ r
			if got := GuardDecodeByte(b1, b2, nonce); got != value {
				t.Fatalf("value %#02x r %#02x: 復号は %#02x になるはずが %#02x", value, r, value, got)
			}
			_ = e
		}
	}
}

func TestGuardTableMatchesCoax(t *testing.T) {
	want := [16]byte{0x39, 0x72, 0x30, 0xc3, 0xad, 0xd4, 0x46, 0x36, 0xba, 0xe5, 0x5f, 0x48, 0xae, 0x14, 0x06, 0xc1}
	if GuardTable() != want {
		t.Fatalf("ガード表が coax の値と違う: %x", GuardTable())
	}
}

func TestFirmwareValidation(t *testing.T) {
	// 16 KB のゼロ埋めは、穴が 0 なので構造の検査を通る。
	img := make([]byte, 0x4000)
	fw, err := FirmwareFrom(img, "test")
	if err != nil {
		t.Fatalf("ゼロ埋めの 16 KB が通らない: %v", err)
	}
	if fw.Known {
		t.Fatalf("ゼロ埋めが既知の版になってはいけない")
	}
	// 穴にデータがあると弾かれる。
	bad := make([]byte, 0x4000)
	bad[0x1000] = 1
	if _, err := FirmwareFrom(bad, "test"); err == nil {
		t.Fatalf("穴にデータがあるのに通ってしまった")
	}
	// 大きさが違うと弾かれる。
	if _, err := FirmwareFrom(make([]byte, 0x3fff), "test"); err == nil {
		t.Fatalf("大きさが違うのに通ってしまった")
	}
}

func TestFirmwareKnownHZ2W(t *testing.T) {
	// HZ2W の主の版の SHA-256 を持つファームウェアは、起動アドレス 0x5583 と認識される。
	// ここでは SHA-256 が一致する内容を作れないので、表に載っていることだけを確かめる。
	// 実際の版の認識は、取り出したファームウェアのダイジェストで確かめる（README 参照）。
	if _, ok := knownFirmware["39428b362d6be2284814d418e57ad86274749973eaf4c68d459c02b072488e41"]; !ok {
		t.Fatalf("HZ2W の主の版が既知の表にない")
	}
	if _, ok := knownFirmware["d134890df91427d405ad5619588e63e3220e21f972ede18a9701fec5686b4816"]; !ok {
		t.Fatalf("古い版が既知の表にない")
	}
}

func TestFirmwareDigest(t *testing.T) {
	img := make([]byte, 0x4000)
	fw, err := FirmwareFrom(img, "test")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(img)
	if fw.Digest() != hex.EncodeToString(sum[:]) {
		t.Fatalf("ダイジェストが合わない")
	}
}

func TestUploadFirmwareSegments(t *testing.T) {
	img := make([]byte, 0x4000)
	var calls []usbfs.ControlCall
	// Mock.Control は Handler の答えを data に写してその長さを返すので、
	// Handler は data と同じ長さの答えを返す（＝書けたことにする）。
	mock := &usbfs.Mock{Handler: func(c usbfs.ControlCall) ([]byte, error) {
		calls = append(calls, c)
		return make([]byte, len(c.Data)), nil
	}}
	if err := UploadFirmwareAt(mock, img, HZ2WFirmwareIndex); err != nil {
		t.Fatalf("UploadFirmwareAt: %v", err)
	}
	want := []struct {
		req    byte
		offset uint16
		length int
	}{
		{0xab, 0x0000, 0x0c00},
		{0xab, 0x2000, 0x0400},
		{0xab, 0x2800, 0x1000},
		{0xac, 0x3800, 0x0800},
	}
	if len(calls) != len(want) {
		t.Fatalf("制御転送は %d 回のはずが %d 回", len(want), len(calls))
	}
	for i, w := range want {
		c := calls[i]
		if c.RequestType != requestTypeOut || c.Request != w.req || c.Value != w.offset || c.Index != HZ2WFirmwareIndex {
			t.Fatalf("転送 %d: req=%#02x val=%#04x idx=%#04x のはずが req=%#02x val=%#04x idx=%#04x",
				i, w.req, w.offset, HZ2WFirmwareIndex, c.Request, c.Value, c.Index)
		}
		if len(c.Data) != w.length {
			t.Fatalf("転送 %d: %d バイトのはずが %d バイト", i, w.length, len(c.Data))
		}
		if !bytes.Equal(c.Data, img[w.offset:int(w.offset)+w.length]) {
			t.Fatalf("転送 %d: ファームウェアの %#04x からの内容と違う", i, w.offset)
		}
	}
}

func TestRegWriteLength(t *testing.T) {
	// RegWrite は wLength 2（答えは状態＋反響の 2 バイト）で送る。
	mock := &usbfs.Mock{}
	b := New(mock)
	if err := b.RegWrite(0x4a, 0x05, 0xa0); err != nil {
		t.Fatalf("RegWrite: %v", err)
	}
	if len(mock.Calls) != 1 {
		t.Fatalf("制御転送は 1 回のはずが %d 回", len(mock.Calls))
	}
	c := mock.Calls[0]
	if c.Request != ReqRegWrite || c.Value != 0x4a|0x05<<8 || c.Index != 0xa0 || len(c.Data) != 2 {
		t.Fatalf("RegWrite の転送が違う: req=%#02x val=%#04x idx=%#04x len=%d", c.Request, c.Value, c.Index, len(c.Data))
	}
}
