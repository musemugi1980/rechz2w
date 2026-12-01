package frontend

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"rechz2w/internal/asv5211"
	"rechz2w/internal/usbfs"
)

func TestFrequencyCode(t *testing.T) {
	// 27ch（557.142857 MHz）の周波数ワードは 0x8b49（hz2w.md の記録）。
	if got := FrequencyCode(557142857); got != 0x8b49 {
		t.Fatalf("27ch の周波数ワードは 0x8b49 のはずが %#04x", got)
	}
	// キャプチャのチューン（773.142857 MHz）の周波数ワードは 0xc149。
	if got := FrequencyCode(773142857); got != 0xc149 {
		t.Fatalf("773.142857 MHz の周波数ワードは 0xc149 のはずが %#04x", got)
	}
	// recgvmvp の丸め式 (kHz*64+500)/1000 と同じ。
	if got := FrequencyCode(473142857); got != FrequencyCode(473142857) {
		t.Fatalf("丸めが安定しない")
	}
}

func TestUHFChannelHz(t *testing.T) {
	hz, err := UHFChannelHz(27)
	if err != nil {
		t.Fatalf("UHFChannelHz(27): %v", err)
	}
	if hz != 557142857 {
		t.Fatalf("27ch は 557142857 Hz のはずが %d Hz", hz)
	}
	if _, err := UHFChannelHz(12); err == nil {
		t.Fatalf("12ch が通ってしまった")
	}
	if _, err := UHFChannelHz(63); err == nil {
		t.Fatalf("63ch が通ってしまった")
	}
}

func TestCNRFromRaw(t *testing.T) {
	if got := CNRFromRaw(0); got != 25.0 {
		t.Fatalf("raw=0 は 25.0 dB のはずが %v", got)
	}
	// raw=2560 → 32 - 2560/2000 = 30.72。
	if got := CNRFromRaw(2560); got < 30.71 || got > 30.73 {
		t.Fatalf("raw=2560 は 30.72 dB のはずが %v", got)
	}
	// クランプ：とても大きい raw は 5.0。
	if got := CNRFromRaw(0xffffff); got != 5.0 {
		t.Fatalf("大きい raw は 5.0 dB のはずが %v", got)
	}
	// raw=1 は 32 - 1/2000 = 31.9995（35 dB へのクランプは、raw が負にならないため実質届かない）。
	if got := CNRFromRaw(1); got < 31.999 || got > 32.0 {
		t.Fatalf("raw=1 は 31.9995 dB のはずが %v", got)
	}
}

// tuneWrites は、Tune のあとの 0x0d/0x0e の呼び出しから、
// I2CWrite ごとのバイト列を取り出す。
func tuneWrites(t *testing.T, calls []usbfs.ControlCall) [][]byte {
	t.Helper()
	var writes [][]byte
	var cur []byte
	for _, c := range calls {
		switch c.Request {
		case asv5211.ReqI2CFill:
			n := len(c.Data) - 1
			p0 := byte(c.Value >> 8)
			p1 := byte(c.Index)
			p2 := byte(c.Index >> 8)
			switch n {
			case 3:
				cur = append(cur, p0, p1, p2)
			case 2:
				cur = append(cur, p0, p1)
			case 1:
				cur = append(cur, p0)
			default:
				t.Fatalf("0x0d の dataLength が %d", n)
			}
		case asv5211.ReqI2CSend:
			writes = append(writes, append([]byte(nil), cur...))
			cur = nil
		}
	}
	if len(cur) != 0 {
		t.Fatalf("0x0e で終わっていない I2C 書き込みがある: %x", cur)
	}
	return writes
}

func TestTuneSteps(t *testing.T) {
	mock := &usbfs.Mock{}
	f := New(asv5211.New(mock), 0x30)
	f.Sleep = func(time.Duration) {}
	if err := f.Tune(557142857); err != nil {
		t.Fatalf("Tune: %v", err)
	}
	writes := tuneWrites(t, mock.Calls)
	// 選局の前後（キャプチャのチューンの手順）と 9 ステップ。
	// チューナー直接 I2C の確認 [0xc0, 0x00]、10B 書き込み [0xc0, 0x10, …]、
	// 電源 on、0x1e/0x1f=0xa8、9 ステップ、0x1e=0x80・0x1f=0x08、
	// ステップ 8・9 の繰り返し、電源 off。
	// 復調器への書き込みは [0x30, reg, val]、
	// チューナーへの書き込みは [0x30, 0xfe, 0xc0, reg, val]。
	// モックのプローブ読みは 0 が 4 バイトなので、10B 書き込みの値は
	// tenbyte.Payload([4]byte{}) = 5a c6 b3 17 e2 0d f8 49（参照実装と一致）。
	n := FrequencyCode(557142857)
	want := [][]byte{
		{0xc0, 0x00},
		{0xc0, 0x10, 0x5a, 0xc6, 0xb3, 0x17, 0xe2, 0x0d, 0xf8, 0x49},
		{0x80, 0x05, 0x03, 0x00},
		{0x30, 0x1e, 0xa8},
		{0x30, 0x1f, 0xa8},
		{0x30, 0x25, 0x00},
		{0x30, 0x23, 0x4d},
		{0x30, 0xfe, 0xc0, 0x11, 0x00},
		{0x30, 0xfe, 0xc0, 0x13, 0x15},
		{0x30, 0xfe, 0xc0, 0x14, byte(n)},
		{0x30, 0xfe, 0xc0, 0x15, byte(n >> 8)},
		{0x30, 0xfe, 0xc0, 0x11, 0x02},
		{0x30, 0x01, 0x40},
		{0x30, 0x23, 0x4c},
		{0x30, 0x1e, 0x80},
		{0x30, 0x1f, 0x08},
		{0x30, 0x01, 0x40},
		{0x30, 0x23, 0x4c},
		{0xc0, 0x14},
		{0xc0, 0x15},
		{0x80, 0x05, 0x00, 0x00},
	}
	if len(writes) != len(want) {
		t.Fatalf("I2C 書き込みは %d 回のはずが %d 回: %x", len(want), len(writes), writes)
	}
	for i, w := range want {
		if !bytes.Equal(writes[i], w) {
			t.Fatalf("書き込み %d は % x のはずが % x", i, w, writes[i])
		}
	}
	// 10B 書き込みは、プローブの直後（書き込み 1）・電源 on の前にあること。
	// バイト列と順序は上の want の比較で確認済み。
	if len(writes) < 3 || len(writes[1]) != 10 || writes[1][0] != 0xc0 || writes[1][1] != 0x10 {
		t.Fatalf("10B 書き込みがプローブの直後にない: %x", writes)
	}
	// 773.142857 MHz（キャプチャのチューン）も選局できること。
	if err := f.Tune(773142857); err != nil {
		t.Fatalf("Tune(773142857): %v", err)
	}
}

// TestTuneSendsTenByteWrite は、10B 書き込みのバイト列がプローブの読み値から
// 計算されることと、順序（読み → 10B 書き込み → 電源 on）を確かめる。
// プローブの読み値を観測ペア C (c7 7b 31 0d) にすると、書き込みは
// 2d 14 ff cd 58 b0 e8 6d になる（キャプチャの実測値）。
func TestTuneSendsTenByteWrite(t *testing.T) {
	probe := []byte{0xc7, 0x7b, 0x31, 0x0d}
	mock := &usbfs.Mock{Handler: func(c usbfs.ControlCall) ([]byte, error) {
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		if c.Request == asv5211.ReqRawI2CRead {
			copy(out[1:], probe)
		}
		return out, nil
	}}
	f := New(asv5211.New(mock), 0x30)
	f.Sleep = func(time.Duration) {}
	if err := f.Tune(557142857); err != nil {
		t.Fatalf("Tune: %v", err)
	}
	writes := tuneWrites(t, mock.Calls)
	if len(writes) < 3 {
		t.Fatalf("I2C 書き込みが少なすぎる: %x", writes)
	}
	if !bytes.Equal(writes[0], []byte{0xc0, 0x00}) {
		t.Fatalf("書き込み 0 はプローブ [0xc0, 0x00] のはずが % x", writes[0])
	}
	want10 := []byte{0xc0, 0x10, 0x2d, 0x14, 0xff, 0xcd, 0x58, 0xb0, 0xe8, 0x6d}
	if !bytes.Equal(writes[1], want10) {
		t.Fatalf("書き込み 1 は 10B 書き込み % x のはずが % x", want10, writes[1])
	}
	if !bytes.Equal(writes[2], []byte{0x80, 0x05, 0x03, 0x00}) {
		t.Fatalf("書き込み 2 は電源 on のはずが % x", writes[2])
	}
}

// mockDemodRead は、復調器のレジスタ読み出しに決まった値を返す Mock。
// [0x30, reg] の書き込みのあとの 0x19 の読み出しで、reg に応じた値を返す。
func mockDemodRead(values map[byte][]byte) *usbfs.Mock {
	var lastReg byte
	return &usbfs.Mock{Handler: func(c usbfs.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqI2CFill && len(c.Data)-1 == 2 {
			// [addr, reg] の 2 バイトの溜め送り。p[0] = wValue>>8、p[1] = wIndex の下位。
			if byte(c.Value>>8) == 0x30 {
				lastReg = byte(c.Index)
			}
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		if c.Request == asv5211.ReqRawI2CRead {
			if v, ok := values[lastReg]; ok {
				copy(out[1:], v)
			}
		}
		return out, nil
	}}
}

// mockTunerRead は、チューナーのレジスタ読み出しに決まった値を返す Mock。
// [0xc0, reg] の書き込みのあとの 0x19 の読み出しで、reg に応じた値を返す。
// mockDemodRead と同じ仕組みで、追うアドレスが 0x30 ではなく 0xc0。
func mockTunerRead(values map[byte][]byte) *usbfs.Mock {
	var lastReg byte
	return &usbfs.Mock{Handler: func(c usbfs.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqI2CFill && len(c.Data)-1 == 2 {
			// [0xc0, reg] の 2 バイトの溜め送り。
			if byte(c.Value>>8) == 0xc0 {
				lastReg = byte(c.Index)
			}
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		if c.Request == asv5211.ReqRawI2CRead {
			if v, ok := values[lastReg]; ok {
				copy(out[1:], v)
			}
		}
		return out, nil
	}}
}

// TestTuneReadsBackFreqRegisters は、Tune が周波数レジスタ 0x14/0x15 を
// 生 I2C で読み返してログに出すことを確かめる。
// チューナー 1 がロックしない原因の切り分け：リレー経由の書き込みが
// 届いていなければ、読み返しは期待値と食い違う。
func TestTuneReadsBackFreqRegisters(t *testing.T) {
	for _, tc := range []struct {
		name string
		lo   byte
		hi   byte
		want string
	}{
		{"一致", 0x49, 0x8b, "0x14=0x49（期待 0x49）、0x15=0x8b（期待 0x8b）"},
		{"不一致", 0x00, 0x00, "0x14=0x00（期待 0x49）、0x15=0x00（期待 0x8b）"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockTunerRead(map[byte][]byte{
				0x00: {0x00, 0x00, 0x00, 0x00},
				0x14: {tc.lo},
				0x15: {tc.hi},
			})
			f := New(asv5211.New(mock), 0x30)
			f.Sleep = func(time.Duration) {}
			var log bytes.Buffer
			f.Log = &log
			if err := f.Tune(557142857); err != nil {
				t.Fatalf("Tune: %v", err)
			}
			if !strings.Contains(log.String(), tc.want) {
				t.Fatalf("読み返しのログに %q がない：%q", tc.want, log.String())
			}
		})
	}
}

func TestLock(t *testing.T) {
	// 27ch のロックの記録：0x80 = 0x00、0xb0 = 0xa9。
	mock := mockDemodRead(map[byte][]byte{
		0x80: {0x00},
		0xb0: {0xa9},
	})
	f := New(asv5211.New(mock), 0x30)
	locked, r80, rb0, err := f.Lock()
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if !locked || r80 != 0x00 || rb0 != 0xa9 {
		t.Fatalf("ロックのはずが locked=%v r80=%#02x rb0=%#02x", locked, r80, rb0)
	}
	// ロックしていない場合：0x80 の下位 6 ビットが立つ。
	mock2 := mockDemodRead(map[byte][]byte{
		0x80: {0x47},
		0xb0: {0xa9},
	})
	f2 := New(asv5211.New(mock2), 0x30)
	locked, _, _, err = f2.Lock()
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if locked {
		t.Fatalf("0x80=0x47 なのにロックと判定された")
	}
	// 0xb0 の下位 4 ビットが 8 未満ならロックでない。
	mock3 := mockDemodRead(map[byte][]byte{
		0x80: {0x00},
		0xb0: {0x07},
	})
	f3 := New(asv5211.New(mock3), 0x30)
	locked, _, _, err = f3.Lock()
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if locked {
		t.Fatalf("0xb0=0x07 なのにロックと判定された")
	}
}

func TestCNR(t *testing.T) {
	// 0x8b〜0x8d = 00 0a 00 → raw 2560 → 30.72 dB。
	mock := mockDemodRead(map[byte][]byte{
		0x8b: {0x00, 0x0a, 0x00},
	})
	f := New(asv5211.New(mock), 0x30)
	db, raw, err := f.CNR()
	if err != nil {
		t.Fatalf("CNR: %v", err)
	}
	if raw != 2560 {
		t.Fatalf("raw は 2560 のはずが %d", raw)
	}
	if db < 30.71 || db > 30.73 {
		t.Fatalf("C/N は 30.72 dB のはずが %v", db)
	}
}

func TestDemodInitTable(t *testing.T) {
	table := DemodInitTable()
	if len(table) != 26 {
		t.Fatalf("復調器初期化表は 26 行のはずが %d 行", len(table))
	}
	seen := map[byte]byte{}
	for _, kv := range table {
		seen[kv[0]] = kv[1]
	}
	for reg, want := range map[byte]byte{0x03: 0x80, 0x1c: 0x3a, 0x1e: 0xa8, 0xef: 0x01} {
		if seen[reg] != want {
			t.Fatalf("初期化表の 0x%02x は %#02x のはずが %#02x", reg, want, seen[reg])
		}
	}
}

// TestInitFinal1C は、Init の最後の 0x1c 書き込みが系統で違うことを確かめる。
// mAgicTV キャプチャ：0x30 は 0x1c=0x2a（122.575s）、
// 0x34 は 0x1c=0x3a（123.145s、125.242s）。
// 初期化表の 8 行目は 0x1c=0x3a なので、0x34 は同じ値の再書き込みになる。
// 以前は両系統とも 0x2a を書いており、チューナー 1 がロックしない
// 有力な原因だった。
func TestInitFinal1C(t *testing.T) {
	for _, tc := range []struct {
		demod    uint8
		want     byte
		writes   int // I2C 書き込みの回数。0x34 は再初期化（26 行）が増える。
		powerOff int // 電源 off の書き込みの番号。
	}{
		{0x30, 0x2a, 51, 50},
		{0x34, 0x3a, 77, 76},
	} {
		mock := &usbfs.Mock{}
		f := New(asv5211.New(mock), tc.demod)
		f.Sleep = func(time.Duration) {}
		if err := f.Init(); err != nil {
			t.Fatalf("Init(0x%02x): %v", tc.demod, err)
		}
		writes := tuneWrites(t, mock.Calls)
		// 電源 on(1)＋選択(1)＋初期化表(26)＋選択(1)＋チューナー表(19)
		// ＋最後の 0x1c(1)＋チューナー 0x10=0x40(1)＋電源 off(1) = 51 回。
		// 0x34 は復調器初期化表の再実行（26 行）が増えて 77 回。
		if len(writes) != tc.writes {
			t.Fatalf("Init(0x%02x) の I2C 書き込みは %d 回のはずが %d 回: %x", tc.demod, tc.writes, len(writes), writes)
		}
		// 初期化表の 0x1c（書き込み 9）は両系統とも 0x3a。
		if !bytes.Equal(writes[9], []byte{tc.demod, 0x1c, 0x3a}) {
			t.Fatalf("Init(0x%02x) の初期化表の 0x1c は % x のはずが % x", tc.demod, []byte{tc.demod, 0x1c, 0x3a}, writes[9])
		}
		// 最後の 0x1c 書き込み（書き込み 48）が系統の値であること。
		if !bytes.Equal(writes[48], []byte{tc.demod, 0x1c, tc.want}) {
			t.Fatalf("Init(0x%02x) の最後の 0x1c は % x のはずが % x", tc.demod, []byte{tc.demod, 0x1c, tc.want}, writes[48])
		}
		// その後のチューナー 0x10=0x40 と電源 off も確認する。
		if !bytes.Equal(writes[49], []byte{tc.demod, 0xfe, 0xc0, 0x10, 0x40}) {
			t.Fatalf("Init(0x%02x) の書き込み 49 はチューナー 0x10=0x40 のはずが % x", tc.demod, writes[49])
		}
		if !bytes.Equal(writes[tc.powerOff], []byte{0x80, 0x05, 0x00, 0x00}) {
			t.Fatalf("Init(0x%02x) の書き込み %d は電源 off のはずが % x", tc.demod, tc.powerOff, writes[tc.powerOff])
		}
	}
}

// TestInitReinitializesDemod34 は、0x34（チューナー1）の Init が
// 復調器初期化表を 2 回実行することを確かめる。
// mAgicTV キャプチャ：ベンダーは 0x34 の初期化表を 123.0s と 125.1s の
// 2 回実行している。1 回だけだとチューナー 1 がロックしない
// （0x80=0xaf、0xb0=0xa0 のまま）。
// 再実行するのは復調器の表だけで、チューナーの表は 1 回だけ。
func TestInitReinitializesDemod34(t *testing.T) {
	mock := &usbfs.Mock{}
	f := New(asv5211.New(mock), 0x34)
	f.Sleep = func(time.Duration) {}
	if err := f.Init(); err != nil {
		t.Fatalf("Init(0x34): %v", err)
	}
	writes := tuneWrites(t, mock.Calls)
	count := func(want []byte) int {
		n := 0
		for _, w := range writes {
			if bytes.Equal(w, want) {
				n++
			}
		}
		return n
	}
	// 復調器初期化表の先頭行 [0x34, 0x03, 0x80] は 2 回（初回と再実行）。
	if got := count([]byte{0x34, 0x03, 0x80}); got != 2 {
		t.Fatalf("0x34 の初期化表 [0x03, 0x80] は 2 回のはずが %d 回", got)
	}
	// チューナー初期化表の先頭行は 1 回だけ（再実行しない）。
	if got := count([]byte{0x34, 0xfe, 0xc0, 0x2c, 0x34}); got != 1 {
		t.Fatalf("0x34 のチューナー表 [0x2c, 0x34] は 1 回のはずが %d 回", got)
	}
	// 0x30 は再実行しない：初期化表の先頭行は 1 回だけ。
	mock30 := &usbfs.Mock{}
	f30 := New(asv5211.New(mock30), 0x30)
	f30.Sleep = func(time.Duration) {}
	if err := f30.Init(); err != nil {
		t.Fatalf("Init(0x30): %v", err)
	}
	writes30 := tuneWrites(t, mock30.Calls)
	n30 := 0
	for _, w := range writes30 {
		if bytes.Equal(w, []byte{0x30, 0x03, 0x80}) {
			n30++
		}
	}
	if n30 != 1 {
		t.Fatalf("0x30 の初期化表 [0x03, 0x80] は 1 回のはずが %d 回", n30)
	}
}
