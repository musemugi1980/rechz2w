package card

import (
	"bytes"
	"testing"
	"time"

	"rechz2w/internal/asv5211"
	"rechz2w/internal/usbfs"
)

func TestBitReverse(t *testing.T) {
	cases := []struct{ in, want byte }{
		{0x00, 0x00}, {0xff, 0xff}, {0x01, 0x80}, {0x80, 0x01},
		{0x3b, 0xdc}, {0xf0, 0x0f}, {0x90, 0x09}, {0xa7, 0xe5},
	}
	for _, c := range cases {
		if got := BitReverse(c.in); got != c.want {
			t.Fatalf("BitReverse(%#02x) は %#02x のはずが %#02x", c.in, c.want, got)
		}
		if got := BitReverse(BitReverse(c.in)); got != c.in {
			t.Fatalf("BitReverse は 2 回で元に戻るはずが %#02x", got)
		}
	}
}

func TestBuildT1Frame(t *testing.T) {
	// hz2w.md の記録と照合する。
	// IFS 要求：ISO のバイト列 00 C1 01 FE 3E。
	ifs := BuildT1Frame(0x00, 0xc1, []byte{0xfe})
	if !bytes.Equal(ifs, []byte{0x00, 0xc1, 0x01, 0xfe, 0x3e}) {
		t.Fatalf("IFS 要求は 00 c1 01 fe 3e のはずが % x", ifs)
	}
	// カード情報の問い合わせ：ISO のバイト列 00 00 05 90 32 00 00 00 A7。
	info := BuildT1Frame(0x00, 0x00, []byte{0x90, 0x32, 0x00, 0x00, 0x00})
	if !bytes.Equal(info, []byte{0x00, 0x00, 0x05, 0x90, 0x32, 0x00, 0x00, 0x00, 0xa7}) {
		t.Fatalf("カード情報の問い合わせは 00 00 05 90 32 00 00 00 a7 のはずが % x", info)
	}
	// 書く値（ビット反転）は hz2w.md の表と一致する。
	if got := BitReverseBytes(ifs); !bytes.Equal(got, []byte{0x00, 0x83, 0x80, 0x7f, 0x7c}) {
		t.Fatalf("IFS 要求の書き込み値は 00 83 80 7f 7c のはずが % x", got)
	}
	if got := BitReverseBytes(info); !bytes.Equal(got, []byte{0x00, 0x00, 0xa0, 0x09, 0x4c, 0x00, 0x00, 0x00, 0xe5}) {
		t.Fatalf("カード情報の問い合わせの書き込み値は 00 00 a0 09 4c 00 00 00 e5 のはずが % x", got)
	}
}

func TestValidateT1Frame(t *testing.T) {
	good := BuildT1Frame(0x00, 0x00, []byte{0x90, 0x00})
	if !ValidateT1Frame(good) {
		t.Fatalf("作ったフレームの LRC が合わない")
	}
	bad := append([]byte(nil), good...)
	bad[len(bad)-1] ^= 0x01
	if ValidateT1Frame(bad) {
		t.Fatalf("LRC を壊したフレームが通ってしまった")
	}
	if ValidateT1Frame([]byte{0x00, 0x00}) {
		t.Fatalf("短すぎるフレームが通ってしまった")
	}
}

// fakeCard は ASIE5606 の試験用の偽物。Mock の Handler として使う。
// 平文のレジスタとガード付きのレジスタを別々に持ち、
// バッファ（0x40〜）の読み書きと、0x04・0x03 の状態をまねる。
type fakeCard struct {
	regs   map[byte]byte // 平文のレジスタ
	guard  map[byte]byte // ガード付きで書かれたレジスタ
	nonce  []byte
	atr    []byte // ATR（ISO のバイト列、13 バイト）
	resp   []byte // Exchange への応答（ISO のバイト列）
	respOn bool   // 0x00=0x0a を受けたら応答を出す
}

func newFakeCard() *fakeCard {
	return &fakeCard{
		regs:  map[byte]byte{0x04: 0x01},
		guard: map[byte]byte{},
		nonce: []byte{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f},
		atr:   []byte{0x3b, 0xf0, 0x12, 0x00, 0xff, 0x91, 0x81, 0xb1, 0x7c, 0x45, 0x1f, 0x03, 0x99},
	}
}

// unguardValue は 0x1c の wIndex から元の値を戻す。
func (f *fakeCard) unguardValue(index uint16) byte {
	e := byte(index)
	r := byte(index>>8) ^ e
	guard := asv5211.GuardTable()
	return e ^ guard[r&0x0f] ^ f.nonce[r>>4]
}

func (f *fakeCard) handle(c usbfs.ControlCall) ([]byte, error) {
	switch c.Request {
	case asv5211.ReqNonce:
		return append([]byte(nil), f.nonce...), nil
	case asv5211.ReqRegRead:
		// wValue = addr | reg<<8。答えは状態＋値。
		reg := byte(c.Value >> 8)
		return []byte{1, f.regs[reg]}, nil
	case asv5211.ReqRegWrite:
		reg := byte(c.Value >> 8)
		v := byte(c.Index)
		// レジスタ 0x04 は状態で、書いた値そのものは読めない。
		// 0x00 を書くとカードあり・電源 off（0x01）になり、
		// 0x80 を書くと電源が入って 0x81 になり、0x03 に ATR の長さが入る。
		if reg == 0x04 {
			if v == 0x80 {
				f.regs[0x04] = 0x81
				f.regs[0x03] = byte(len(f.atr))
				for i, b := range f.atr {
					f.guard[0x40+byte(i)] = BitReverse(b)
				}
			} else if v == 0x00 {
				f.regs[0x04] = 0x01
			} else {
				f.regs[0x04] = v
			}
		} else {
			f.regs[reg] = v
		}
		return []byte{1, v}, nil
	case asv5211.ReqGuardedWrite:
		reg := byte(c.Value >> 8)
		v := f.unguardValue(c.Index)
		f.guard[reg] = v
		if reg == 0x00 && v == 0x0a && f.respOn {
			// 命令の送信が終わった。応答をバッファに入れる。
			f.regs[0x03] = byte(len(f.resp))
			for i, b := range f.resp {
				f.guard[0x40+byte(i)] = BitReverse(b)
			}
		}
		// 0x1c の答えは状態 1 バイトと 1 バイト。
		return []byte{1, 0}, nil
	case asv5211.ReqGuardedRead:
		reg := byte(c.Value >> 8)
		v := f.guard[reg]
		// c = 0 として b1・b2 を作る：b2 = v ^ guard[0] ^ nonce[0]、b1 = b2。
		guard := asv5211.GuardTable()
		b2 := v ^ guard[0] ^ f.nonce[0]
		return []byte{1, b2, b2}, nil
	}
	// GPIO（0x08/0x10）、0x21・0x23 など：状態 1 を返す。
	out := make([]byte, len(c.Data))
	if len(out) > 0 {
		out[0] = 1
	}
	return out, nil
}

func TestPowerOn(t *testing.T) {
	fake := newFakeCard()
	mock := &usbfs.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	atr, err := c.PowerOn()
	if err != nil {
		t.Fatalf("PowerOn: %v", err)
	}
	if !bytes.Equal(atr, fake.atr) {
		t.Fatalf("ATR は % x のはずが % x", fake.atr, atr)
	}
	present, err := c.Detect()
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !present {
		t.Fatalf("電源が入ったあと、カードがあると判定されない")
	}
	// フィルタ設定（0x04 読み・0x05×3・0x0a）が、リセットのあと・0x05=0xa0 の前に
	// あること。チューナー0（0x4a）の値。
	calls := mock.Calls
	find := func(pred func(usbfs.ControlCall) bool) int {
		for i, c := range calls {
			if pred(c) {
				return i
			}
		}
		return -1
	}
	iReset := find(func(c usbfs.ControlCall) bool { return c.Request == asv5211.ReqReq23 && c.Value == 0x004a })
	iFilterRead := find(func(c usbfs.ControlCall) bool {
		return c.Request == asv5211.ReqFilterRead && c.Value == 0x0040 && len(c.Data) == 2
	})
	iReg05 := find(func(c usbfs.ControlCall) bool {
		return c.Request == asv5211.ReqRegWrite && c.Value == 0x054a && c.Index == 0x00a0
	})
	if iReset < 0 {
		t.Fatalf("リセットの要求 0x23（値 0x004a）がない")
	}
	if iFilterRead < 0 {
		t.Fatalf("フィルタ表の読み出し（0x04、wValue=0x0040）がない")
	}
	if iReg05 < 0 {
		t.Fatalf("レジスタ 0x05=0xa0 の書き込みがない")
	}
	if !(iReset < iFilterRead && iFilterRead < iReg05) {
		t.Fatalf("フィルタ設定の順序が違う（リセット %d、フィルタ読み %d、0x05 %d）", iReset, iFilterRead, iReg05)
	}
	wantWrites := []struct {
		value, index uint16
		length       int
	}{
		{0x0f40, 0x0000, 2},
		{0x1f41, 0x00ff, 3},
		{0x1f43, 0x00ff, 3},
	}
	pos := iFilterRead
	for j, w := range wantWrites {
		k := -1
		for i := pos + 1; i < len(calls); i++ {
			c := calls[i]
			if c.Request == asv5211.ReqFilterWrite && c.Value == w.value && c.Index == w.index && len(c.Data) == w.length {
				k = i
				break
			}
		}
		if k < 0 {
			t.Fatalf("フィルタの書き込み %d（wValue=%#04x、wIndex=%#04x、wLength=%d）がない", j, w.value, w.index, w.length)
		}
		pos = k
	}
	iHighSpeed := find(func(c usbfs.ControlCall) bool {
		return c.Request == asv5211.ReqHighSpeed && len(c.Data) == 1
	})
	if iHighSpeed < 0 || iHighSpeed < pos || iHighSpeed > iReg05 {
		t.Fatalf("要求 0x0a（1 バイトの応答）がフィルタ書き込みのあと・0x05 の前にない")
	}
}

func TestExchange(t *testing.T) {
	fake := newFakeCard()
	fake.resp = BuildT1Frame(0x00, 0x00, []byte{0x90, 0x00})
	fake.respOn = true
	// PowerOn のあとの状態にする。
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbfs.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	resp, err := c.Exchange(BuildT1Frame(0x00, 0xc1, []byte{0xfe}))
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if !bytes.Equal(resp, fake.resp) {
		t.Fatalf("応答は % x のはずが % x", fake.resp, resp)
	}
}
