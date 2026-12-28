package card

import (
	"bytes"
	"testing"
	"time"

	"rechz2w/internal/asv5211"
	"github.com/musemugi1980/reccommon/usbdev"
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
	// sentPCB は、最後にガード付きで 0x41 に書かれた値。
	// T=1 のブロックの PCB（ビット反転したもの）が入る。
	// 応答がバッファを上書きするため、送った PCB はここで確かめる。
	sentPCB byte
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

func (f *fakeCard) handle(c usbdev.ControlCall) ([]byte, error) {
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
		if reg == 0x41 {
			f.sentPCB = v
		}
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
	mock := &usbdev.Mock{Handler: fake.handle}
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
	find := func(pred func(usbdev.ControlCall) bool) int {
		for i, c := range calls {
			if pred(c) {
				return i
			}
		}
		return -1
	}
	iReset := find(func(c usbdev.ControlCall) bool { return c.Request == asv5211.ReqReq23 && c.Value == 0x004a })
	iFilterRead := find(func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqFilterRead && c.Value == 0x0040 && len(c.Data) == 2
	})
	iReg05 := find(func(c usbdev.ControlCall) bool {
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
	iHighSpeed := find(func(c usbdev.ControlCall) bool {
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
	mock := &usbdev.Mock{Handler: fake.handle}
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

// testECM は、mAgicTV 起動時キャプチャの 40B ブロック #0 の ECM ペイロード（30B）。
var testECM = []byte{
	0x00, 0x1e, 0x01, 0x73, 0x67, 0x0c, 0x46, 0xbe, 0xa9, 0x07,
	0x85, 0x2f, 0x5f, 0xec, 0x14, 0xac, 0x5f, 0xc9, 0xa4, 0xde,
	0x66, 0x97, 0x86, 0x63, 0x7b, 0xde, 0xdb, 0xe0, 0x45, 0xa7,
}

// testECMResponse は、ECM の応答の T=1 ブロック（29B）を作る。
// pcb は送った I ブロックの N(S) に合わせる。
// cw1 が奇数鍵、cw2 が偶数鍵。sw は応答の SW。
func testECMResponse(pcb byte, cw1, cw2 [8]byte, sw [2]byte) []byte {
	inf := []byte{0x00, 0x15, 0x00, 0x00, 0x08, 0x00}
	inf = append(inf, cw1[:]...)
	inf = append(inf, cw2[:]...)
	inf = append(inf, 0x01, sw[0], sw[1])
	return BuildT1Frame(0x00, pcb, inf)
}

func TestNextPCB(t *testing.T) {
	c := New(nil, 0x4a, 0x11)
	// 0 と 1 を交互に進む。
	want := []byte{0x00, 0x40, 0x00, 0x40}
	for i, w := range want {
		if got := c.nextPCB(); got != w {
			t.Fatalf("%d 回目の PCB は %#02x のはずが %#02x", i+1, w, got)
		}
	}
	// SetNextNS で合わせられる。
	c.SetNextNS(1)
	if got := c.nextPCB(); got != 0x40 {
		t.Fatalf("SetNextNS(1) のあとの PCB は 0x40 のはずが %#02x", got)
	}
	c.SetNextNS(0)
	if got := c.nextPCB(); got != 0x00 {
		t.Fatalf("SetNextNS(0) のあとの PCB は 0x00 のはずが %#02x", got)
	}
}

func TestECMFrame(t *testing.T) {
	// APDU は 90 34 00 00 1e <30B ECM> 00（36 バイト）。
	// T=1 ブロックは 00 PCB 24 <APDU> LRC（40 バイト）。
	apdu := []byte{0x90, 0x34, 0x00, 0x00, 0x1e}
	apdu = append(apdu, testECM...)
	apdu = append(apdu, 0x00)
	for _, pcb := range []byte{0x00, 0x40} {
		frame := ecmFrame(testECM, pcb)
		want := BuildT1Frame(0x00, pcb, apdu)
		if !bytes.Equal(frame, want) {
			t.Fatalf("PCB %#02x のフレームは % x のはずが % x", pcb, want, frame)
		}
		if len(frame) != 40 {
			t.Fatalf("ECM のブロックは 40 バイトのはずが %d バイト", len(frame))
		}
		if frame[2] != 0x24 {
			t.Fatalf("ECM のブロックの LEN は 0x24 のはずが %#02x", frame[2])
		}
		if !ValidateT1Frame(frame) {
			t.Fatalf("ECM のブロックの LRC が合わない")
		}
	}
}

func TestProcessECM(t *testing.T) {
	cw1 := [8]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	cw2 := [8]byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}
	fake := newFakeCard()
	fake.resp = testECMResponse(0x00, cw1, cw2, [2]byte{0x90, 0x00})
	fake.respOn = true
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbdev.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	// 1 回目：N(S)=0（PCB 0x00）。
	cw, err := c.ProcessECM(testECM)
	if err != nil {
		t.Fatalf("ProcessECM（1 回目）: %v", err)
	}
	want := append(append([]byte{}, cw1[:]...), cw2[:]...)
	if !bytes.Equal(cw[:], want) {
		t.Fatalf("CW は % x（奇数鍵が先）のはずが % x", want, cw)
	}
	if got := BitReverse(fake.sentPCB); got != 0x00 {
		t.Fatalf("1 回目の PCB は 0x00 のはずが %#02x", got)
	}
	// 2 回目：N(S)=1（PCB 0x40）に進む。CW も変わる。
	cw1b := [8]byte{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28}
	cw2b := [8]byte{0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38}
	fake.resp = testECMResponse(0x40, cw1b, cw2b, [2]byte{0x90, 0x00})
	fake.regs[0x03] = byte(len(fake.resp))
	cw, err = c.ProcessECM(testECM)
	if err != nil {
		t.Fatalf("ProcessECM（2 回目）: %v", err)
	}
	want = append(append([]byte{}, cw1b[:]...), cw2b[:]...)
	if !bytes.Equal(cw[:], want) {
		t.Fatalf("2 回目の CW は % x のはずが % x", want, cw)
	}
	if got := BitReverse(fake.sentPCB); got != 0x40 {
		t.Fatalf("2 回目の PCB は 0x40 のはずが %#02x", got)
	}
}

func TestProcessECMBadSW(t *testing.T) {
	cw1 := [8]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	cw2 := [8]byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}
	fake := newFakeCard()
	// SW が 90 00 ではない。
	fake.resp = testECMResponse(0x00, cw1, cw2, [2]byte{0x6a, 0x82})
	fake.respOn = true
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbdev.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	if _, err := c.ProcessECM(testECM); err == nil {
		t.Fatalf("SW が 90 00 でないのにエラーにならない")
	}
}

func TestProcessECMBadPCB(t *testing.T) {
	cw1 := [8]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	cw2 := [8]byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}
	fake := newFakeCard()
	// 送るのは N(S)=0（PCB 0x00）なのに、応答の PCB が 0x40。
	fake.resp = testECMResponse(0x40, cw1, cw2, [2]byte{0x90, 0x00})
	fake.respOn = true
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbdev.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	if _, err := c.ProcessECM(testECM); err == nil {
		t.Fatalf("応答の PCB が送った N(S) と合わないのにエラーにならない")
	}
}

func TestProcessECMShortResponse(t *testing.T) {
	fake := newFakeCard()
	// 29 バイトではない短い応答。
	fake.resp = BuildT1Frame(0x00, 0x00, []byte{0x90, 0x00})
	fake.respOn = true
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbdev.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	if _, err := c.ProcessECM(testECM); err == nil {
		t.Fatalf("短い応答なのにエラーにならない")
	}
}

func TestProcessECMBadLength(t *testing.T) {
	c := New(nil, 0x4a, 0x11)
	if _, err := c.ProcessECM([]byte{0x00, 0x1e, 0x01}); err == nil {
		t.Fatalf("30 バイトではない ECM なのにエラーにならない")
	}
}

func TestINTFrame(t *testing.T) {
	// APDU は 90 30 00 00 00（5 バイト）。
	// T=1 ブロックは 00 PCB 05 <APDU> LRC（9 バイト）。
	// PCB 0x40（N(S)=1）のフレームは、解除ラウンド末尾の 9B バッチと一致する。
	frame := intFrame(0x40)
	want := []byte{0x00, 0x40, 0x05, 0x90, 0x30, 0x00, 0x00, 0x00, 0xe5}
	if !bytes.Equal(frame, want) {
		t.Fatalf("INT のフレーム（N(S)=1）は % x のはずが % x", want, frame)
	}
	if !ValidateT1Frame(frame) {
		t.Fatalf("INT のフレーム（N(S)=1）の LRC が合わない")
	}
	// 書き込み値（ビット反転）は、mAgicTV 起動時キャプチャの解除ラウンド末尾の
	// 9B バッチ（00 02 a0 09 0c 00 00 00 a7）と一致する。
	if got := BitReverseBytes(frame); !bytes.Equal(got, []byte{0x00, 0x02, 0xa0, 0x09, 0x0c, 0x00, 0x00, 0x00, 0xa7}) {
		t.Fatalf("INT のフレーム（N(S)=1）の書き込み値は 00 02 a0 09 0c 00 00 00 a7 のはずが % x", got)
	}
	// N(S)=0 のフレームは PCB だけが 0x00 になる。
	frame0 := intFrame(0x00)
	want0 := []byte{0x00, 0x00, 0x05, 0x90, 0x30, 0x00, 0x00, 0x00, 0xa5}
	if !bytes.Equal(frame0, want0) {
		t.Fatalf("INT のフレーム（N(S)=0）は % x のはずが % x", want0, frame0)
	}
	if !ValidateT1Frame(frame0) {
		t.Fatalf("INT のフレーム（N(S)=0）の LRC が合わない")
	}
}

func TestIsRBlock(t *testing.T) {
	// R ブロック：N(R)=0・エラーなし（0x80）、N(R)=1・エラーなし（0x90）、
	// N(R)=0・エラーコード 2（0x82、2026-12-01 の実機の INT 却下）。
	for _, pcb := range []byte{0x80, 0x90, 0x81, 0x82, 0x92} {
		if !isRBlock([]byte{0x00, pcb, 0x00, 0x00}) {
			t.Fatalf("PCB %#02x は R ブロックのはず", pcb)
		}
	}
	// I ブロック（0x00/0x40、チェイン付き 0x20/0x60）と S ブロック（0xc1）は違う。
	for _, pcb := range []byte{0x00, 0x40, 0x20, 0x60, 0xc1, 0xe1} {
		if isRBlock([]byte{0x00, pcb, 0x00, 0x00}) {
			t.Fatalf("PCB %#02x は R ブロックではないはず", pcb)
		}
	}
	if isRBlock([]byte{0x00}) {
		t.Fatalf("短すぎるものが R ブロックになってしまった")
	}
}

// testINTResponse は、INT の応答の T=1 ブロックを作る。
// inf は 57 バイト以上の INF（r[4:6]=0x2100、r[16:48]=システム鍵、
// r[48:56]=CBC 初期値、r[8:14]=カード番号）。
func testINTResponse(pcb byte, inf []byte) []byte {
	return BuildT1Frame(0x00, pcb, inf)
}

// testINTInf は、決まったシステム鍵・CBC 初期値・カード番号の INF（57 バイト）を作る。
func testINTInf() ([]byte, [32]byte, [8]byte, uint64) {
	var sysKey [32]byte
	for i := range sysKey {
		sysKey[i] = byte(i + 1)
	}
	initCBC := [8]byte{0xa0, 0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7}
	cardID := uint64(0x010203040506)
	inf := make([]byte, 57)
	inf[2] = 0x00
	inf[3] = 0x01
	inf[4] = 0x21
	inf[5] = 0x00
	inf[6] = 0x00
	inf[7] = 0xfe // CA システム ID（B-CAS）。
	inf[8] = 0x01
	inf[9] = 0x02
	inf[10] = 0x03
	inf[11] = 0x04
	inf[12] = 0x05
	inf[13] = 0x06
	copy(inf[16:48], sysKey[:])
	copy(inf[48:56], initCBC[:])
	return inf, sysKey, initCBC, cardID
}

func TestGetSystemKey(t *testing.T) {
	inf, wantSys, wantCBC, wantID := testINTInf()
	fake := newFakeCard()
	// 送るのは N(S)=0（PCB 0x00）。カード情報の問い合わせ（N(S)=0）と
	// 解除ラウンドの INT（N(S)=1）のあと、カードは N(S)=0 を待っている。
	fake.resp = testINTResponse(0x00, inf)
	fake.respOn = true
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbdev.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	info, err := c.GetSystemKey()
	if err != nil {
		t.Fatalf("GetSystemKey: %v", err)
	}
	if info.SystemKey != wantSys {
		t.Fatalf("システム鍵は % x のはずが % x", wantSys, info.SystemKey)
	}
	if info.InitCBC != wantCBC {
		t.Fatalf("CBC 初期値は % x のはずが % x", wantCBC, info.InitCBC)
	}
	if info.CardID != wantID {
		t.Fatalf("カード番号は %012x のはずが %012x", wantID, info.CardID)
	}
	// PCB は 0x00（N(S)=0）。
	if got := BitReverse(fake.sentPCB); got != 0x00 {
		t.Fatalf("INT の PCB は 0x00 のはずが %#02x", got)
	}
	// N(S) のカウンタは進む。次に送る I ブロックは N(S)=1（PCB 0x40）。
	// CW 交換の最初の ECM は N(S)=1 になる。
	if got := c.nextPCB(); got != 0x40 {
		t.Fatalf("GetSystemKey のあとの N(S) は 0x40 のはずが %#02x", got)
	}
}

func TestGetSystemKeyRBlock(t *testing.T) {
	fake := newFakeCard()
	// 2026-12-01 の実機の INT 却下：R ブロック `00 82 00 82`
	//（N(R)=0、エラーコード 2「その他のエラー」）。
	fake.resp = BuildT1Frame(0x00, 0x82, nil)
	fake.respOn = true
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbdev.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	if _, err := c.GetSystemKey(); err == nil {
		t.Fatalf("R ブロックで却下されたのにエラーにならない")
	}
	// 却下された INT はカードの期待を動かさない。カウンタは送った
	// N(S)=0 に戻り、CW 交換の最初の ECM は N(S)=0 になる。
	if got := c.nextPCB(); got != 0x00 {
		t.Fatalf("R ブロック却下のあとの N(S) は 0x00 のはずが %#02x", got)
	}
}

func TestGetSystemKeyBadCode(t *testing.T) {
	inf, _, _, _ := testINTInf()
	inf[4] = 0x21
	inf[5] = 0x01 // 0x2100 ではない。
	fake := newFakeCard()
	fake.resp = testINTResponse(0x00, inf)
	fake.respOn = true
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbdev.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	if _, err := c.GetSystemKey(); err == nil {
		t.Fatalf("応答の番号が 0x2100 でないのにエラーにならない")
	}
}

func TestGetSystemKeyShort(t *testing.T) {
	fake := newFakeCard()
	// INF が 57 バイトに満たない短い応答。
	fake.resp = BuildT1Frame(0x00, 0x00, make([]byte, 30))
	fake.respOn = true
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbdev.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	if _, err := c.GetSystemKey(); err == nil {
		t.Fatalf("短い応答なのにエラーにならない")
	}
}

func TestGetSystemKeyBadPCB(t *testing.T) {
	inf, _, _, _ := testINTInf()
	fake := newFakeCard()
	// 送るのは N(S)=0（PCB 0x00）なのに、応答の PCB が 0x40。
	fake.resp = testINTResponse(0x40, inf)
	fake.respOn = true
	fake.regs[0x04] = 0x81
	fake.regs[0x03] = byte(len(fake.resp))
	mock := &usbdev.Mock{Handler: fake.handle}
	c := New(asv5211.New(mock), 0x4a, 0x11)
	c.Sleep = func(time.Duration) {}
	if _, err := c.GetSystemKey(); err == nil {
		t.Fatalf("応答の PCB が送った N(S) と合わないのにエラーにならない")
	}
}
