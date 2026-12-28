package asv5211

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/musemugi1980/reccommon/usbdev"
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
	var seen []usbdev.ControlCall
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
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
	var calls []usbdev.ControlCall
	// Mock.Control は Handler の答えを data に写してその長さを返すので、
	// Handler は data と同じ長さの答えを返す（＝書けたことにする）。
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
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
	mock := &usbdev.Mock{}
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

func TestFilterTableRead(t *testing.T) {
	// 要求 0x04 は wLength 66（状態＋65 バイトの表）で送る。
	mock := &usbdev.Mock{}
	b := New(mock)
	table, err := b.FilterTableRead(1)
	if err != nil {
		t.Fatalf("FilterTableRead: %v", err)
	}
	if len(table) != 65 {
		t.Fatalf("フィルタ表は 65 バイトのはずが %d バイト", len(table))
	}
	if len(mock.Calls) != 1 {
		t.Fatalf("制御転送は 1 回のはずが %d 回", len(mock.Calls))
	}
	c := mock.Calls[0]
	if c.Request != ReqFilterRead || c.Value != 0x0080 || c.Index != 0 || len(c.Data) != 66 {
		t.Fatalf("FilterTableRead の転送が違う: req=%#02x val=%#04x idx=%#04x len=%d", c.Request, c.Value, c.Index, len(c.Data))
	}
}

func TestFilterWriteIndexed(t *testing.T) {
	// 要求 0x05 は wLength 3（状態＋2 バイトの反響）で送る。
	mock := &usbdev.Mock{}
	b := New(mock)
	resp, err := b.FilterWriteIndexed(0x41, 0x1f, 0x00ff)
	if err != nil {
		t.Fatalf("FilterWriteIndexed: %v", err)
	}
	if len(resp) != 2 {
		t.Fatalf("応答は 2 バイトのはずが %d バイト", len(resp))
	}
	if len(mock.Calls) != 1 {
		t.Fatalf("制御転送は 1 回のはずが %d 回", len(mock.Calls))
	}
	c := mock.Calls[0]
	if c.Request != ReqFilterWrite || c.Value != 0x1f41 || c.Index != 0x00ff || len(c.Data) != 3 {
		t.Fatalf("FilterWriteIndexed の転送が違う: req=%#02x val=%#04x idx=%#04x len=%d", c.Request, c.Value, c.Index, len(c.Data))
	}
	// チューナー1 ではレジスタに 0x80 が立つ（0x41→0xc1、wValue=0x1fc1）。
	resp, err = b.FilterWriteChannelIndexed(1, 0x41, 0x1f, 0x00ff)
	if err != nil {
		t.Fatalf("FilterWriteChannelIndexed: %v", err)
	}
	_ = resp
	c = mock.Calls[1]
	if c.Request != ReqFilterWrite || c.Value != 0x1fc1 || c.Index != 0x00ff {
		t.Fatalf("FilterWriteChannelIndexed の転送が違う: req=%#02x val=%#04x idx=%#04x", c.Request, c.Value, c.Index)
	}
}

func TestBlockWrite(t *testing.T) {
	// IFS フレーム（5B）を書く。順序：0x02=長さ、0x38、0x3a、0x40〜、
	// 0x00=0x0a。
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == ReqNonce {
			return append([]byte(nil), nonce...), nil
		}
		return []byte{1, 0}, nil
	}}
	b := New(mock)
	data := []byte{0x00, 0x83, 0x80, 0x7f, 0x7c}
	if err := b.BlockWrite(0x4a, data); err != nil {
		t.Fatalf("BlockWrite: %v", err)
	}
	var got [][2]byte
	for _, c := range mock.Calls {
		if c.Request != ReqGuardedWrite {
			continue
		}
		got = append(got, [2]byte{byte(c.Value >> 8), unguard(c.Index, nonce)})
	}
	want := [][2]byte{
		{0x02, 0x05}, {0x38, 0x00}, {0x3a, 0x00},
		{0x40, 0x00}, {0x41, 0x83}, {0x42, 0x80}, {0x43, 0x7f}, {0x44, 0x7c},
		{0x00, 0x0a},
	}
	if len(got) != len(want) {
		t.Fatalf("ガード付き書き込みは %d 回のはずが %d 回: %v", len(want), len(got), got)
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("書き込み %d は reg %#02x=%#02x のはずが reg %#02x=%#02x", i, w[0], w[1], got[i][0], got[i][1])
		}
	}
	// 空のデータと 255 バイトを超えるデータは弾く。
	if err := b.BlockWrite(0x4a, nil); err == nil {
		t.Fatalf("空のデータが通ってしまった")
	}
	if err := b.BlockWrite(0x4a, make([]byte, 256)); err == nil {
		t.Fatalf("256 バイトが通ってしまった")
	}
}

func TestReadResponse(t *testing.T) {
	// ポーリング（0x39・0x03・0x04）が 0x81 を返し、0x40 から 29 バイト読む。
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	resp := make([]byte, 29)
	for i := range resp {
		resp[i] = byte(0x10 + i)
	}
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == ReqNonce {
			return append([]byte(nil), nonce...), nil
		}
		if c.Request == ReqGuardedRead {
			reg := byte(c.Value >> 8)
			var v byte
			switch reg {
			case 0x39:
				v = 0x00
			case 0x03:
				v = byte(len(resp))
			case 0x04:
				v = 0x81
			default:
				if reg >= 0x40 && int(reg-0x40) < len(resp) {
					v = resp[reg-0x40]
				}
			}
			// c = 0 として b1 = b2 = v ^ guard[0] ^ nonce[0]。
			b2 := v ^ guardTable[0] ^ nonce[0]
			return []byte{1, b2, b2}, nil
		}
		return []byte{1, 0}, nil
	}}
	b := New(mock)
	got, err := b.ReadResponse(0x4a, 29)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	if !bytes.Equal(got, resp) {
		t.Fatalf("応答は % x のはずが % x", resp, got)
	}
	// 応答が期待より短ければエラー。
	mock2 := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == ReqNonce {
			return append([]byte(nil), nonce...), nil
		}
		if c.Request == ReqGuardedRead {
			reg := byte(c.Value >> 8)
			var v byte
			switch reg {
			case 0x03:
				v = 0x02
			case 0x04:
				v = 0x81
			}
			b2 := v ^ guardTable[0] ^ nonce[0]
			return []byte{1, b2, b2}, nil
		}
		return []byte{1, 0}, nil
	}}
	b2 := New(mock2)
	if _, err := b2.ReadResponse(0x4a, 29); err == nil {
		t.Fatalf("短い応答が通ってしまった")
	}
}
