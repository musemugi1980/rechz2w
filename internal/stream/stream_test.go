package stream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"rechz2w/internal/asv5211"
	"rechz2w/internal/frontend"
	"rechz2w/internal/seed"
	"github.com/musemugi1980/reccommon/usbdev"
)

func TestCipherRoundTrip(t *testing.T) {
	for _, mk := range []struct {
		name string
		new  func() (*StreamCipher, error)
	}{
		{"シード全部 0", ZeroSeedCipher},
		{"coax シード", CoaxSeedCipher},
	} {
		c, err := mk.new()
		if err != nil {
			t.Fatalf("%s: %v", mk.name, err)
		}
		// 決まった平文のパケットを作る（先頭 4 バイトはヘッダー）。
		plain := make([]byte, PacketSize)
		plain[0] = 0x47
		plain[1] = 0x40
		plain[2] = 0x00
		plain[3] = 0x10
		for i := 4; i < PacketSize; i++ {
			plain[i] = byte(i * 7)
		}
		encrypted := make([]byte, PacketSize)
		c.EncryptPacket(encrypted, plain)
		if bytes.Equal(encrypted, plain) {
			t.Fatalf("%s: 暗号化しても変わらない", mk.name)
		}
		decrypted := make([]byte, PacketSize)
		c.DecryptPacket(decrypted, encrypted)
		if !bytes.Equal(decrypted, plain) {
			t.Fatalf("%s: 復号したら元に戻らない", mk.name)
		}
	}
}

func TestCipherHeaderUntouched(t *testing.T) {
	c, err := ZeroSeedCipher()
	if err != nil {
		t.Fatalf("ZeroSeedCipher: %v", err)
	}
	packet := make([]byte, PacketSize)
	packet[0] = 0x47
	packet[1] = 0x40
	packet[2] = 0x00
	packet[3] = 0x10
	out := make([]byte, PacketSize)
	c.DecryptPacket(out, packet)
	if !bytes.Equal(out[:4], packet[:4]) {
		t.Fatalf("先頭 4 バイトはそのままのはずが % x", out[:4])
	}
}

func TestAligner(t *testing.T) {
	a := &Aligner{}
	// 0x47 で始まる 188 バイトのパケットを 2 つ、ゴミを挟んで送る。
	p1 := make([]byte, PacketSize)
	p1[0] = 0x47
	for i := 1; i < PacketSize; i++ {
		p1[i] = 0x11
	}
	p2 := make([]byte, PacketSize)
	p2[0] = 0x47
	for i := 1; i < PacketSize; i++ {
		p2[i] = 0x22
	}
	var data []byte
	data = append(data, 0x00, 0x01, 0x02) // ゴミ
	data = append(data, p1...)
	data = append(data, 0x00) // 1 バイトのゴミ
	data = append(data, p2...)
	// 途中で切って送る（区切りがずれてもパケットがそろうこと）。
	got := a.Feed(data[:100])
	if len(got) != 0 {
		t.Fatalf("100 バイトではパケットはそろわないはずが %d 個", len(got))
	}
	got = append(got, a.Feed(data[100:])...)
	if len(got) != 2 {
		t.Fatalf("パケットは 2 個のはずが %d 個", len(got))
	}
	if !bytes.Equal(got[0], p1) || !bytes.Equal(got[1], p2) {
		t.Fatalf("パケットの中身が違う")
	}
}

func TestAlignerNoSync(t *testing.T) {
	a := &Aligner{}
	// 0x47 が一つもないバイト列は、最後の 187 バイトだけが残る。
	got := a.Feed(bytes.Repeat([]byte{0x00}, 500))
	if len(got) != 0 {
		t.Fatalf("0x47 がなければパケットは出ないはずが %d 個", len(got))
	}
	if len(a.buf) != 187 {
		t.Fatalf("残りは 187 バイトのはずが %d バイト", len(a.buf))
	}
}

// unguardStream は 0x1c の wIndex から元の値を戻す
// （asv5211_test.go の unguard と同じ考え方）。
func unguardStream(index uint16, nonce []byte) byte {
	e := byte(index)
	r := byte(index>>8) ^ e
	guard := asv5211.GuardTable()
	return e ^ guard[r&0x0f] ^ nonce[r>>4]
}

// guardedPairs は、addr へのガード付き書き込み（0x1c）を
// (reg, value) の列に直す。
func guardedPairs(t *testing.T, calls []usbdev.ControlCall, addr byte, nonce []byte) [][2]byte {
	t.Helper()
	var out [][2]byte
	for _, c := range calls {
		if c.Request != asv5211.ReqGuardedWrite {
			continue
		}
		if byte(c.Value) != addr {
			continue
		}
		reg := byte(c.Value >> 8)
		out = append(out, [2]byte{reg, unguardStream(c.Index, nonce)})
	}
	return out
}

// findCall は、条件に合う最初の呼び出しの位置を返す。無ければ -1。
func findCall(calls []usbdev.ControlCall, pred func(usbdev.ControlCall) bool) int {
	for i, c := range calls {
		if pred(c) {
			return i
		}
	}
	return -1
}

// i2cWrites は、0x0d/0x0e の呼び出しから、I2CWrite ごとのバイト列と
// 0x0e の送りの呼び出し位置を取り出す
// （frontend_test.go の tuneWrites と同じ考え方）。
func i2cWrites(t *testing.T, calls []usbdev.ControlCall) ([][]byte, []int) {
	t.Helper()
	var writes [][]byte
	var pos []int
	var cur []byte
	for i, c := range calls {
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
			pos = append(pos, i)
			cur = nil
		}
	}
	if len(cur) != 0 {
		t.Fatalf("0x0e で終わっていない I2C 書き込みがある: %x", cur)
	}
	return writes, pos
}

func TestStartSequence(t *testing.T) {
	// 0x1a の nonce は固定の値を返す。
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqNonce {
			return append([]byte(nil), nonce...), nil
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		return out, nil
	}}
	s := NewStarter(asv5211.New(mock), 0x4a)
	s.Channel = 1
	s.Sleep = func(time.Duration) {}
	seed, err := LookupSeed("a")
	if err != nil {
		t.Fatalf("LookupSeed: %v", err)
	}
	if err := s.Start(seed); err != nil {
		t.Fatalf("Start: %v", err)
	}
	calls := mock.Calls
	// 要求 0x06 は Start では送らない（record では FilterPathStart の直後に
	// ConfirmStart で 1 回送る）。
	for _, c := range calls {
		if c.Request == asv5211.ReqStreamStart {
			t.Fatalf("Start で要求 0x06 が送られている")
		}
	}
	// ガード付き書き込みの順序：設定 5B → 設定 9B → シード → 末尾の 9B。
	// 平文の 0 書きはガード付きではないため、ここには現れない。
	coax := CoaxSeed
	want := [][2]byte{
		{0x00, 0x0c}, {0x02, 0x05}, {0x38, 0x00}, {0x3a, 0x00},
		{0x40, 0x00}, {0x41, 0x83}, {0x42, 0x80}, {0x43, 0x7f}, {0x44, 0x7c}, {0x00, 0x0a},
		{0x00, 0x0c}, {0x02, 0x09}, {0x38, 0x00}, {0x3a, 0x00},
		{0x40, 0x00}, {0x41, 0x00}, {0x42, 0xa0}, {0x43, 0x09}, {0x44, 0x4c},
		{0x45, 0x00}, {0x46, 0x00}, {0x47, 0x00}, {0x48, 0xe5}, {0x00, 0x0a},
	}
	for i, b := range coax {
		want = append(want, [2]byte{0x10 + byte(i), b})
	}
	want = append(want, [][2]byte{
		{0x00, 0x0c}, {0x02, 0x09}, {0x38, 0x00}, {0x3a, 0x00},
		{0x40, 0x00}, {0x41, 0x02}, {0x42, 0xa0}, {0x43, 0x09}, {0x44, 0x0c},
		{0x45, 0x00}, {0x46, 0x00}, {0x47, 0x00}, {0x48, 0xa7}, {0x00, 0x0a},
	}...)
	got := guardedPairs(t, calls, 0x4a, nonce)
	if len(got) != len(want) {
		t.Fatalf("ガード付き書き込みは %d 回のはずが %d 回: %v", len(want), len(got), got)
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("ガード付き書き込み %d は reg %#02x=%#02x のはずが reg %#02x=%#02x", i, w[0], w[1], got[i][0], got[i][1])
		}
	}
	// レジスタ 0x05=0xa0（0x03）は、シードのあと・フィルタ経路の前にあること。
	i05 := findCall(calls, func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqRegWrite && c.Value == 0x054a && c.Index == 0x00a0
	})
	if i05 < 0 {
		t.Fatalf("レジスタ 0x05=0xa0 の書き込みがない")
	}
	iSeedLast := findCall(calls, func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqGuardedWrite && byte(c.Value>>8) == 0x1f
	})
	iFilter := findCall(calls, func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqFilterRead
	})
	if !(iSeedLast < i05 && i05 < iFilter) {
		t.Fatalf("0x05 の書き込みの順序が違う（シード %d、0x05 %d、フィルタ %d）", iSeedLast, i05, iFilter)
	}
	// 10B 書き込み（チューナー直接 I2C の交換）は、reg 0x05 のあと・
	// フィルタ経路の前にあること。プローブの読みはモックでは 0 が 4 バイトなので、
	// 書き込みは [0xc0, 0x10, 5a c6 b3 17 e2 0d f8 49]。
	writes, wpos := i2cWrites(t, calls)
	want10 := []byte{0xc0, 0x10, 0x5a, 0xc6, 0xb3, 0x17, 0xe2, 0x0d, 0xf8, 0x49}
	i10 := -1
	for j, w := range writes {
		if bytes.Equal(w, want10) {
			i10 = wpos[j]
			break
		}
	}
	if i10 < 0 {
		t.Fatalf("10B 書き込み [0xc0, 0x10, 5a c6 b3 17 e2 0d f8 49] がない: %x", writes)
	}
	if !(i05 < i10 && i10 < iFilter) {
		t.Fatalf("10B 書き込みの順序が違う（0x05 %d、10B %d、フィルタ %d）", i05, i10, iFilter)
	}
	// フィルタ経路の順序：0x04（66B 読み、wValue=0x0080）→ 0x09（wValue=0x0101）
	// → 0x05×3（wValue=0x00bf/0x1fc1/0x1fc3、wIndex=0x000f/0x00ff/0x00ff）。
	i04 := findCall(calls, func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqFilterRead && c.Value == 0x0080 && len(c.Data) == 66
	})
	i09 := findCall(calls, func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqFilterReset && c.Value == 0x0101
	})
	if i04 < 0 {
		t.Fatalf("フィルタ表の読み出し（0x04、wValue=0x0080、66B）がない")
	}
	if i09 < 0 || i09 < i04 {
		t.Fatalf("フィルタのリセット（0x09、wValue=0x0101）が 0x04 のあとにない")
	}
	wantWrites := []struct {
		value, index uint16
	}{
		{0x00bf, 0x000f},
		{0x1fc1, 0x00ff},
		{0x1fc3, 0x00ff},
	}
	pos := i09
	for j, w := range wantWrites {
		k := -1
		for i := pos + 1; i < len(calls); i++ {
			c := calls[i]
			if c.Request == asv5211.ReqFilterWrite && c.Value == w.value && c.Index == w.index && len(c.Data) == 3 {
				k = i
				break
			}
		}
		if k < 0 {
			t.Fatalf("フィルタの書き込み %d（wValue=%#04x、wIndex=%#04x）がない", j, w.value, w.index)
		}
		pos = k
	}
	// ConfirmStart で要求 0x06 が 1 回だけ送られること。
	if err := s.ConfirmStart(); err != nil {
		t.Fatalf("ConfirmStart: %v", err)
	}
	var reg06 int
	for _, c := range mock.Calls {
		if c.Request == asv5211.ReqStreamStart {
			reg06++
			if c.Value != 0x0001 {
				t.Fatalf("要求 0x06 の wValue は 0x0001 のはずが %#04x", c.Value)
			}
		}
	}
	if reg06 != 1 {
		t.Fatalf("要求 0x06 は 1 回のはずが %d 回", reg06)
	}
}

// fakeStream は Capture の試験用の受信。決まったチャンクを流して閉じる。
// stats は、試験で決めた受信の統計（Stats の試験用）。
type fakeStream struct {
	ch    chan []byte
	stats StreamStats
}

func (f *fakeStream) Chunks() <-chan []byte { return f.ch }
func (f *fakeStream) Stop()                 {}
func (f *fakeStream) Stats() StreamStats    { return f.stats }

type fakeSource struct {
	chunks [][]byte
	stats  StreamStats
}

func (f *fakeSource) StartStream(endpoint uint8, count, size, queue int) (ChunkStream, error) {
	ch := make(chan []byte, len(f.chunks))
	for _, c := range f.chunks {
		ch <- c
	}
	close(ch)
	return &fakeStream{ch: ch, stats: f.stats}, nil
}

func TestCapture(t *testing.T) {
	p1 := make([]byte, PacketSize)
	p1[0] = 0x47
	for i := 1; i < PacketSize; i++ {
		p1[i] = 0x11
	}
	p2 := make([]byte, PacketSize)
	p2[0] = 0x47
	for i := 1; i < PacketSize; i++ {
		p2[i] = 0x22
	}
	// ゴミ＋パケット 2 個を 1 チャンクで送る。
	var data []byte
	data = append(data, 0x00, 0x01)
	data = append(data, p1...)
	data = append(data, p2...)
	src := &fakeSource{chunks: [][]byte{data}}
	var out bytes.Buffer
	packets, n, err := Capture(src, 0x81, nil, 5*time.Second, &out)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if packets != 2 {
		t.Fatalf("パケットは 2 個のはずが %d 個", packets)
	}
	if n != int64(len(data)) {
		t.Fatalf("読み出しは %d バイトのはずが %d バイト", len(data), n)
	}
	if out.Len() != 2*PacketSize {
		t.Fatalf("出力は %d バイトのはずが %d バイト", 2*PacketSize, out.Len())
	}
	if !bytes.Equal(out.Bytes()[:PacketSize], p1) || !bytes.Equal(out.Bytes()[PacketSize:], p2) {
		t.Fatalf("出力のパケットが違う")
	}
}

func TestLookupSeed(t *testing.T) {
	if _, err := LookupSeed("a"); err != nil {
		t.Fatalf("a: %v", err)
	}
	if _, err := LookupSeed("b"); err != nil {
		t.Fatalf("b: %v", err)
	}
	if _, err := LookupSeed("c"); err != nil {
		t.Fatalf("c: %v", err)
	}
	if _, err := LookupSeed("d"); err == nil {
		t.Fatalf("d が通ってしまった")
	}
	// シード a の鍵が coax シードの鍵と一致すること。
	a, _ := LookupSeed("a")
	if !bytes.Equal(a.KeyHead, []byte{0x0c, 0xac, 0x70, 0xe0, 0x0c, 0x68, 0x30, 0xa0}) {
		t.Fatalf("シード a の鍵（先頭）が違う: % x", a.KeyHead)
	}
	if !bytes.Equal(a.KeyTail, []byte{0xac, 0x04, 0x90, 0x84, 0x80, 0x04, 0x80, 0xc0}) {
		t.Fatalf("シード a の鍵（末尾）が違う: % x", a.KeyTail)
	}
	if !a.HasDES() {
		t.Fatalf("シード a は DES 鍵があるはず")
	}
	b, _ := LookupSeed("b")
	if !b.HasDES() {
		t.Fatalf("シード b は DES 鍵があるはず")
	}
	// シード c は観測シードで、DES 鍵は無い。
	c, _ := LookupSeed("c")
	if c.Seed != seed.ObservedSeed {
		t.Fatalf("シード c は観測シードのはずが %x", c.Seed)
	}
	if c.HasDES() {
		t.Fatalf("シード c は DES 鍵が無い（未確定の）はず")
	}
	if c.PlainZeroFirst {
		t.Fatalf("シード c は平文の 0 書きをしないはず")
	}
}

// sequenceSource は TrySeeds の試験用の受信。StartStream が呼ばれるたびに、
// 次のチャンクの組を流して閉じる。組が尽きたら空のまま閉じる。
// stats は、試験で決めた受信の統計。onStart は、StartStream が呼ばれるたびに
// 呼ぶフック（呼び出し順の試験用。nil なら呼ばない）。
type sequenceSource struct {
	sets    [][]byte
	stats   StreamStats
	onStart func()
	n       int
}

func (s *sequenceSource) StartStream(endpoint uint8, count, size, queue int) (ChunkStream, error) {
	if s.onStart != nil {
		s.onStart()
	}
	var chunks [][]byte
	if s.n < len(s.sets) {
		chunks = [][]byte{s.sets[s.n]}
		s.n++
	}
	ch := make(chan []byte, len(chunks))
	for _, c := range chunks {
		ch <- c
	}
	close(ch)
	return &fakeStream{ch: ch, stats: s.stats}, nil
}

func packetOf(fill byte) []byte {
	p := make([]byte, PacketSize)
	p[0] = 0x47
	for i := 1; i < PacketSize; i++ {
		p[i] = fill
	}
	return p
}

// recordingTune は TrySeeds の選局フック（選局だけ）の試験用。呼ばれるたびに、
// その時点のガード付き書き込み数と 0x04 の読み出し数を記録する。
// 選局は解除のあと・フィルタ経路の前に呼ばれていれば、
// ガード付きは 54 回×試行回数、0x04 は試行回数-1 回になっているはず
// （1 試行の Unlock はガード付き 54 回、フィルタ経路は 0x04 を 1 回）。
func recordingTune(mock *usbdev.Mock) (func() error, *[][2]int) {
	checks := new([][2]int)
	return func() error {
		g, f := 0, 0
		for _, c := range mock.Calls {
			if c.Request == asv5211.ReqGuardedWrite {
				g++
			}
			if c.Request == asv5211.ReqFilterRead {
				f++
			}
		}
		*checks = append(*checks, [2]int{g, f})
		return nil
	}, checks
}

// recordingWaitLock は TrySeeds のロック待ちフックの試験用。呼ばれるたびに、
// その時点のガード付き書き込み数と 0x04 の読み出し数と 0x06 の送信数を記録する。
// ロック待ちはフィルタ経路のあとに呼ばれていれば、
// ガード付きは 54 回×試行回数、0x04 は試行回数、0x06 は試行回数に
// なっているはず（1 試行の Unlock はガード付き 54 回、フィルタ経路は 0x04 を
// 1 回、フィルタ経路の直後に 0x06 を 1 回送る）。
func recordingWaitLock(mock *usbdev.Mock) (func() error, *[][3]int) {
	checks := new([][3]int)
	return func() error {
		g, f, s := 0, 0, 0
		for _, c := range mock.Calls {
			if c.Request == asv5211.ReqGuardedWrite {
				g++
			}
			if c.Request == asv5211.ReqFilterRead {
				f++
			}
			if c.Request == asv5211.ReqStreamStart {
				s++
			}
		}
		*checks = append(*checks, [3]int{g, f, s})
		return nil
	}, checks
}

func TestTrySeeds(t *testing.T) {
	// 0x1a の nonce は固定の値を返す。
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqNonce {
			out := make([]byte, 16)
			for i := range out {
				out[i] = byte(i)
			}
			return out, nil
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		return out, nil
	}}
	starter := NewStarter(asv5211.New(mock), 0x4a)
	starter.Reg05 = 0xa0
	// 1 回目は 0 パケット、2 回目は 2 パケット、3 回目は呼ばれないはず。
	empty := []byte{0x00, 0x01, 0x02}
	two := append(packetOf(0x11), packetOf(0x22)...)
	// StartStream が呼ばれるたびに、その時点の 0x04（フィルタ表の読み出し）の
	// 回数を記録する。受信はフィルタ経路の前に始めるため、試行 1 回目では
	// 0 回、2 回目では 1 回（1 回目のフィルタ経路の分）のはず。
	var startFilterReads []int
	src := &sequenceSource{sets: [][]byte{empty, two, packetOf(0x33)}, onStart: func() {
		n := 0
		for _, c := range mock.Calls {
			if c.Request == asv5211.ReqFilterRead {
				n++
			}
		}
		startFilterReads = append(startFilterReads, n)
	}}
	seeds := []Seed{
		{Name: "calc:table2:1", Seed: [16]byte{0x01}},
		{Name: "calc:table1:1", Seed: [16]byte{0x02}},
		{Name: "calc:table2:63", Seed: [16]byte{0x03}},
	}
	var log bytes.Buffer
	tune, tuneChecks := recordingTune(mock)
	waitLock, waitLockChecks := recordingWaitLock(mock)
	winner, results := TrySeeds(starter, src, 0x81, seeds, 5*time.Second, &log, tune, waitLock)
	if winner == nil {
		t.Fatalf("2 個目の候補でパケットが流れたはず")
	}
	if winner.Name != "calc:table1:1" {
		t.Fatalf("勝った候補は calc:table1:1 のはずが %s", winner.Name)
	}
	if len(results) != 2 {
		t.Fatalf("試行は 2 回のはずが %d 回", len(results))
	}
	// 選局フックは試行ごとに 1 回、解除のあと・フィルタ経路の前に
	// 呼ばれていること（1 回目：ガード付き 54 回・0x04 0 回、
	// 2 回目：ガード付き 108 回・0x04 1 回）。
	if len(*tuneChecks) != 2 {
		t.Fatalf("選局は 2 回のはずが %d 回", len(*tuneChecks))
	}
	for i, want := range [][2]int{{54, 0}, {108, 1}} {
		if (*tuneChecks)[i] != want {
			t.Fatalf("試行 %d の選局はガード付き %d 回・0x04 %d 回のときのはずが %v", i, want[0], want[1], (*tuneChecks)[i])
		}
	}
	// ロック待ちフックは試行ごとに 1 回、フィルタ経路のあとに
	// 呼ばれていること（1 回目：ガード付き 54 回・0x04 1 回・0x06 1 回、
	// 2 回目：ガード付き 108 回・0x04 2 回・0x06 2 回）。
	// 0x06 がロック待ちの時点で既に送られていることは、0x06 がフィルタ経路の
	// 直後に送られ、初回チャンクのフックでは送られていないことの証拠。
	if len(*waitLockChecks) != 2 {
		t.Fatalf("ロック待ちは 2 回のはずが %d 回", len(*waitLockChecks))
	}
	for i, want := range [][3]int{{54, 1, 1}, {108, 2, 2}} {
		if (*waitLockChecks)[i] != want {
			t.Fatalf("試行 %d のロック待ちはガード付き %d 回・0x04 %d 回・0x06 %d 回のときのはずが %v", i, want[0], want[1], want[2], (*waitLockChecks)[i])
		}
	}
	// 受信の開始は試行ごとに 1 回、フィルタ経路の前に呼ばれていること
	// （1 回目：0x04 は 0 回、2 回目：0x04 は 1 回）。
	if len(startFilterReads) != 2 {
		t.Fatalf("受信の開始は 2 回のはずが %d 回", len(startFilterReads))
	}
	for i, want := range []int{0, 1} {
		if startFilterReads[i] != want {
			t.Fatalf("試行 %d の受信の開始は 0x04 が %d 回のときのはずが %d 回", i, want, startFilterReads[i])
		}
	}
	if results[0].Packets != 0 || results[0].Row != "calc:table2:1" {
		t.Fatalf("1 回目は 0 パケットのはずが %+v", results[0])
	}
	if results[1].Packets != 2 || results[1].Row != "calc:table1:1" {
		t.Fatalf("2 回目は 2 パケットのはずが %+v", results[1])
	}
	// 3 回目は試していない（Start は 2 回のはず）。
	// 要求 0x06 は試行ごとにフィルタ経路の直後に 1 回だけ送られること。
	// 2 回目の試行ではパケットが流れる（初回チャンクが届く）が、フックで
	// 0x06 を送らないため、合計は 2 回のままであること。
	var starts, stops int
	for _, c := range mock.Calls {
		if c.Request == asv5211.ReqStreamStart {
			starts++
		}
		if c.Request == asv5211.ReqStreamStop {
			stops++
		}
	}
	if starts != 2 {
		t.Fatalf("要求 0x06 は 2 回のはずが %d 回", starts)
	}
	if stops != 2 {
		t.Fatalf("要求 0x07 は 2 回のはずが %d 回", stops)
	}
	// 計算シードは平文の 0 書きをしない（ベンダーの解除関数の手順と同じ）。
	// ガード付き書き込みは候補ごとに 54 回のはず（設定 5B 呼び出し 10 回、
	// 設定 9B 呼び出し 14 回、シード 16 回、末尾の 9B 呼び出し 14 回）。
	var guarded int
	for _, c := range mock.Calls {
		if c.Request == asv5211.ReqGuardedWrite {
			guarded++
		}
	}
	if guarded != 108 {
		t.Fatalf("ガード付き書き込みは 108 回のはずが %d 回", guarded)
	}
}

func TestTrySeedsAllZero(t *testing.T) {
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqNonce {
			out := make([]byte, 16)
			for i := range out {
				out[i] = byte(i)
			}
			return out, nil
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		return out, nil
	}}
	starter := NewStarter(asv5211.New(mock), 0x4a)
	// どの候補でも 0 パケット（空のチャンク）。
	src := &sequenceSource{sets: [][]byte{{0x00}, {0x00}, {0x00}}}
	seeds := []Seed{
		{Name: "calc:table2:1", Seed: [16]byte{0x01}},
		{Name: "calc:table1:1", Seed: [16]byte{0x02}},
	}
	tune, tuneChecks := recordingTune(mock)
	waitLock, waitLockChecks := recordingWaitLock(mock)
	winner, results := TrySeeds(starter, src, 0x81, seeds, 5*time.Second, io.Discard, tune, waitLock)
	if winner != nil {
		t.Fatalf("どの候補でも流れないはずが、勝者が %s", winner.Name)
	}
	if len(results) != 2 {
		t.Fatalf("試行は 2 回のはずが %d 回", len(results))
	}
	// 選局フックは試行ごとに 1 回、解除のあと・フィルタ経路の前に呼ばれていること。
	if len(*tuneChecks) != 2 {
		t.Fatalf("選局は 2 回のはずが %d 回", len(*tuneChecks))
	}
	for i, want := range [][2]int{{54, 0}, {108, 1}} {
		if (*tuneChecks)[i] != want {
			t.Fatalf("試行 %d の選局はガード付き %d 回・0x04 %d 回のときのはずが %v", i, want[0], want[1], (*tuneChecks)[i])
		}
	}
	// ロック待ちフックは試行ごとに 1 回、フィルタ経路のあとに呼ばれていること。
	// 0x06 がロック待ちの時点で既に送られていることは、0x06 がフィルタ経路の
	// 直後に送られ、初回チャンクのフックでは送られていないことの証拠。
	if len(*waitLockChecks) != 2 {
		t.Fatalf("ロック待ちは 2 回のはずが %d 回", len(*waitLockChecks))
	}
	for i, want := range [][3]int{{54, 1, 1}, {108, 2, 2}} {
		if (*waitLockChecks)[i] != want {
			t.Fatalf("試行 %d のロック待ちはガード付き %d 回・0x04 %d 回・0x06 %d 回のときのはずが %v", i, want[0], want[1], want[2], (*waitLockChecks)[i])
		}
	}
	for _, r := range results {
		if r.Packets != 0 || r.Err != nil {
			t.Fatalf("0 パケット・エラーなしのはずが %+v", r)
		}
	}
}

func TestCaptureWithHook(t *testing.T) {
	two := append(packetOf(0x11), packetOf(0x22)...)
	src := &fakeSource{chunks: [][]byte{two}}
	var out bytes.Buffer
	hooked := 0
	packets, n, err := CaptureWithHook(src, 0x81, nil, 5*time.Second, &out, func() { hooked++ })
	if err != nil {
		t.Fatalf("CaptureWithHook: %v", err)
	}
	if packets != 2 {
		t.Fatalf("パケットは 2 個のはずが %d 個", packets)
	}
	if n != int64(len(two)) {
		t.Fatalf("読み出しは %d バイトのはずが %d バイト", len(two), n)
	}
	if hooked != 1 {
		t.Fatalf("フックは初回チャンクで 1 回だけのはずが %d 回", hooked)
	}
	// チャンクが無ければフックは呼ばれない。
	empty := &fakeSource{chunks: [][]byte{}}
	hooked = 0
	packets, _, err = CaptureWithHook(empty, 0x81, nil, 5*time.Second, &out, func() { hooked++ })
	if err != nil {
		t.Fatalf("CaptureWithHook（空）: %v", err)
	}
	if packets != 0 {
		t.Fatalf("パケットは 0 個のはずが %d 個", packets)
	}
	if hooked != 0 {
		t.Fatalf("チャンクが無ければフックは呼ばれないはずが %d 回", hooked)
	}
}

func TestCaptureStream(t *testing.T) {
	two := append(packetOf(0x11), packetOf(0x22)...)
	src := &fakeSource{chunks: [][]byte{two}, stats: StreamStats{Errors: 2, LastError: errors.New("パイプが壊れた"), Dropped: 1}}
	// ストリームは呼び出し側が開始し、呼び出し側が止める。
	s, err := src.StartStream(0x81, 8, 4096, 8)
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	var out bytes.Buffer
	hooked := 0
	packets, n, err := CaptureStream(s, nil, 5*time.Second, &out, func() { hooked++ })
	if err != nil {
		t.Fatalf("CaptureStream: %v", err)
	}
	if packets != 2 {
		t.Fatalf("パケットは 2 個のはずが %d 個", packets)
	}
	if n != int64(len(two)) {
		t.Fatalf("読み出しは %d バイトのはずが %d バイト", len(two), n)
	}
	if hooked != 1 {
		t.Fatalf("フックは初回チャンクで 1 回だけのはずが %d 回", hooked)
	}
	// 統計は Stop のあとで読む。
	s.Stop()
	got := s.Stats()
	if got.Errors != 2 || got.Dropped != 1 || got.LastError == nil || got.LastError.Error() != "パイプが壊れた" {
		t.Fatalf("統計が違う: %+v", got)
	}
	// 0 パケットのときの診断の 1 行に、失敗・破棄の数が入ること。
	if want := "URB の失敗 2 回"; !strings.Contains(got.String(), want) {
		t.Fatalf("統計の表示に %q が無いはずがない: %s", want, got.String())
	}
	if want := "パイプが壊れた"; !strings.Contains(got.String(), want) {
		t.Fatalf("統計の表示に %q が無いはずがない: %s", want, got.String())
	}
	if want := "破棄 1 回"; !strings.Contains(got.String(), want) {
		t.Fatalf("統計の表示に %q が無いはずがない: %s", want, got.String())
	}
}

func TestTrySeedsStats(t *testing.T) {
	// 0x1a の nonce は固定の値を返す。
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqNonce {
			out := make([]byte, 16)
			for i := range out {
				out[i] = byte(i)
			}
			return out, nil
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		return out, nil
	}}
	starter := NewStarter(asv5211.New(mock), 0x4a)
	// どの候補でも 0 パケット（空のチャンク）。受信の統計は 0 ではない値を入れる。
	src := &sequenceSource{
		sets:  [][]byte{{0x00}, {0x00}},
		stats: StreamStats{Errors: 3, LastError: errors.New("パイプが壊れた"), Dropped: 1},
	}
	seeds := []Seed{
		{Name: "calc:table2:1", Seed: [16]byte{0x01}},
		{Name: "calc:table1:1", Seed: [16]byte{0x02}},
	}
	var log bytes.Buffer
	winner, results := TrySeeds(starter, src, 0x81, seeds, 5*time.Second, &log, nil, nil)
	if winner != nil {
		t.Fatalf("どの候補でも流れないはずが、勝者が %s", winner.Name)
	}
	if len(results) != 2 {
		t.Fatalf("試行は 2 回のはずが %d 回", len(results))
	}
	// 0 パケットの試行では、受信の統計がログに出ること。
	for _, want := range []string{"バルク受信の統計", "URB の失敗 3 回", "パイプが壊れた", "破棄 1 回"} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("ログに %q が無いはずがない: %s", want, log.String())
		}
	}
}

// guardedReadResp は、ガード付き読み出し（0x1b）の答えを作る。
// c = 0 として、b1 = b2 = value ^ guard[0] ^ nonce[0]。
func guardedReadResp(value byte, nonce []byte) []byte {
	guard := asv5211.GuardTable()
	b2 := value ^ guard[0] ^ nonce[0]
	return []byte{1, b2, b2}
}

func TestObserveCommandBlock(t *testing.T) {
	// ログのバッチ2 の 40B ブロック（固定部 11B＋可変部 29B）と、
	// その直後の読み返し（29B）の値。
	data := []byte{
		0x00, 0x00, 0x24, 0x09, 0x2c, 0x00, 0x00, 0x78, 0x00, 0x78, 0x80,
		0xce, 0xe6, 0x30, 0x62, 0x7d, 0x95, 0xe0, 0xa1, 0xf4, 0xfa, 0x37, 0x28, 0x35, 0xfa, 0x93,
		0x25, 0x7b, 0x66, 0xe9, 0x61, 0xc6, 0xde, 0x7b, 0xdb, 0x07, 0xa2, 0xe5, 0x00, 0x57,
	}
	resp := []byte{
		0x00, 0x00, 0x98, 0x00, 0xa8, 0x00, 0x00, 0x10, 0x00, 0xb8, 0x13, 0x2a, 0x8f, 0x90, 0x6f,
		0xae, 0xca, 0x96, 0xb9, 0x8a, 0xd4, 0xb2, 0x03, 0x1d, 0x2e, 0x80, 0x09, 0x00, 0xcf,
	}
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqNonce {
			return append([]byte(nil), nonce...), nil
		}
		if c.Request == asv5211.ReqGuardedRead {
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
			return guardedReadResp(v, nonce), nil
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		return out, nil
	}}
	s := NewStarter(asv5211.New(mock), 0x4a)
	s.Sleep = func(time.Duration) {}
	got, err := s.ObserveCommandBlock(data)
	if err != nil {
		t.Fatalf("ObserveCommandBlock: %v", err)
	}
	if !bytes.Equal(got, resp) {
		t.Fatalf("応答は % x のはずが % x", resp, got)
	}
	// 書き込みの順序：0x02=40、0x38=0、0x3a=0、40B を 0x40〜0x67 へ、
	// 0x00=0x0a、続けて 0x3a=0x00、0x00=0x0c。
	pairs := guardedPairs(t, mock.Calls, 0x4a, nonce)
	want := [][2]byte{{0x02, 0x28}, {0x38, 0x00}, {0x3a, 0x00}}
	for i, b := range data {
		want = append(want, [2]byte{0x40 + byte(i), b})
	}
	want = append(want, [2]byte{0x00, 0x0a}, [2]byte{0x3a, 0x00}, [2]byte{0x00, 0x0c})
	if len(pairs) < len(want) {
		t.Fatalf("ガード付き書き込みは少なくとも %d 回のはずが %d 回", len(want), len(pairs))
	}
	for i, w := range want {
		if pairs[i] != w {
			t.Fatalf("書き込み %d は reg %#02x=%#02x のはずが reg %#02x=%#02x", i, w[0], w[1], pairs[i][0], pairs[i][1])
		}
	}
}

// TestUnlockBothCards は、解除ラウンドが両チューナー分をベンダーの順序で
// 行うことを確かめる。mAgicTV 起動時の USB キャプチャの解除ラウンド
// （125.532–126.658s）では、設定 5B/9B 呼び出しと末尾の 9B 呼び出しは
// 1 系統目（0x4a）だけに送られ、2 系統目（0x4c）にはシード 16 回だけが
// 送られている（キャプチャ全体で 0x4c へのガード付き書き込みはその 16 回だけ）。
// 0x4a：設定 5B（10 回）→設定 9B（14 回）→シード 16 回→reg 0x05→直接 I2C、
// 0x4c：シード 16 回→reg 0x05→直接 I2C、最後に 0x4a へ末尾の 9B（14 回）。
func TestUnlockBothCards(t *testing.T) {
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqNonce {
			return append([]byte(nil), nonce...), nil
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		return out, nil
	}}
	s := NewStarter(asv5211.New(mock), 0x4a)
	s.Channel = 1
	s.Sleep = func(time.Duration) {}
	s.CardAddrs = []byte{0x4a, 0x4c}
	sd, err := LookupSeed("c")
	if err != nil {
		t.Fatalf("LookupSeed: %v", err)
	}
	if err := s.Unlock(sd); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	calls := mock.Calls
	config5 := [][2]byte{
		{0x00, 0x0c}, {0x02, 0x05}, {0x38, 0x00}, {0x3a, 0x00},
		{0x40, 0x00}, {0x41, 0x83}, {0x42, 0x80}, {0x43, 0x7f}, {0x44, 0x7c}, {0x00, 0x0a},
	}
	config9 := [][2]byte{
		{0x00, 0x0c}, {0x02, 0x09}, {0x38, 0x00}, {0x3a, 0x00},
		{0x40, 0x00}, {0x41, 0x00}, {0x42, 0xa0}, {0x43, 0x09}, {0x44, 0x4c},
		{0x45, 0x00}, {0x46, 0x00}, {0x47, 0x00}, {0x48, 0xe5}, {0x00, 0x0a},
	}
	final9 := [][2]byte{
		{0x00, 0x0c}, {0x02, 0x09}, {0x38, 0x00}, {0x3a, 0x00},
		{0x40, 0x00}, {0x41, 0x02}, {0x42, 0xa0}, {0x43, 0x09}, {0x44, 0x0c},
		{0x45, 0x00}, {0x46, 0x00}, {0x47, 0x00}, {0x48, 0xa7}, {0x00, 0x0a},
	}
	var seed16 [][2]byte
	for i, b := range sd.Seed {
		seed16 = append(seed16, [2]byte{0x10 + byte(i), b})
	}
	want4a := append(append(append(append([][2]byte{}, config5...), config9...), seed16...), final9...)
	if got := guardedPairs(t, calls, 0x4a, nonce); !equalPairs(got, want4a) {
		t.Fatalf("0x4a のガード付き書き込みは %d 回（設定 5B→設定 9B→シード→末尾 9B）のはずが %d 回: %v", len(want4a), len(got), got)
	}
	// 2 系統目には設定呼び出しが無く、シード 16 回だけ。
	if got := guardedPairs(t, calls, 0x4c, nonce); !equalPairs(got, seed16) {
		t.Fatalf("0x4c のガード付き書き込みはシード 16 回だけのはずが %d 回: %v", len(got), got)
	}
	// 系統をまたぐ順序：0x4a のシードの最後 → 0x4c のシードの最初 →
	// 末尾の 9B（0x41=0x02 が目印）→ reg 0x05 の書き込みは各シードのあと。
	guardedIdx := func(addr, reg byte, val byte, after int) int {
		for i := after + 1; i < len(calls); i++ {
			c := calls[i]
			if c.Request == asv5211.ReqGuardedWrite && byte(c.Value) == addr && byte(c.Value>>8) == reg {
				if val == 0xff || unguardStream(c.Index, nonce) == val {
					return i
				}
			}
		}
		return -1
	}
	i4aSeedLast := guardedIdx(0x4a, 0x1f, 0xff, -1)
	i4cSeedFirst := guardedIdx(0x4c, 0x10, 0xff, -1)
	iFinal := guardedIdx(0x4a, 0x41, 0x02, -1)
	if !(i4aSeedLast > 0 && i4aSeedLast < i4cSeedFirst && i4cSeedFirst < iFinal) {
		t.Fatalf("解除ラウンドの系統の順序が違う（0x4a シード末尾 %d、0x4c シード先頭 %d、末尾 9B %d）", i4aSeedLast, i4cSeedFirst, iFinal)
	}
	i05a := findCall(calls, func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqRegWrite && c.Value == 0x054a && c.Index == 0x00a0
	})
	i05c := findCall(calls, func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqRegWrite && c.Value == 0x054c && c.Index == 0x00a0
	})
	i4cSeedLast := guardedIdx(0x4c, 0x1f, 0xff, -1)
	if !(i4aSeedLast < i05a && i05a < i4cSeedFirst && i4cSeedLast < i05c && i05c < iFinal) {
		t.Fatalf("reg 0x05 の書き込みの順序が違う（0x4a %d、0x4c %d、末尾 9B %d）", i05a, i05c, iFinal)
	}
	// チューナー直接 I2C の 10B 書き込みは両系統分（2 回）。
	// モックのプローブ読みは 0 が 4 バイトなので、どちらも
	// [0xc0, 0x10, 5a c6 b3 17 e2 0d f8 49]。
	writes, _ := i2cWrites(t, calls)
	want10 := []byte{0xc0, 0x10, 0x5a, 0xc6, 0xb3, 0x17, 0xe2, 0x0d, 0xf8, 0x49}
	var n10 int
	for _, w := range writes {
		if bytes.Equal(w, want10) {
			n10++
		}
	}
	if n10 != 2 {
		t.Fatalf("10B 書き込みは両系統分で 2 回のはずが %d 回: %x", n10, writes)
	}
	// ガード付き書き込みの総数：0x4a が 54 回、0x4c が 16 回で 70 回。
	var guarded int
	for _, c := range calls {
		if c.Request == asv5211.ReqGuardedWrite {
			guarded++
		}
	}
	if guarded != 70 {
		t.Fatalf("ガード付き書き込みは 70 回のはずが %d 回", guarded)
	}
}

func equalPairs(a, b [][2]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestRecordOrder は、record の順序がベンダー（mAgicTV キャプチャ）と
// 同じであることを確かめる：復調器の初期化 → 解除ラウンド →
// 選局 → フィルタ経路 → ロック待ち。ベンダーではフィルタ経路を
// ロックが取れる前にやる（選局 174s → フィルタ経路 174.939s →
// 初回 BULK 175.097s → ロック待ち 175.097–177.976s）。
// 選局・ロックのあとにフィルタ経路をやる順序では、ロックは取れても
// TS が 0 パケットだった。
func TestRecordOrder(t *testing.T) {
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	// 復調器 0x30 の読み出しに決まった値を返す Mock。
	// [0x30, reg] の 2 バイトの溜め送りのあとの 0x19 の読み出しで、
	// 0x80=0x00、0xb0=0xa9（ロック）を返す。
	// チューナー直接 I2C の確認 [0xc0, 0x00] の読み出しは 0 を返す。
	var lastReg byte = 0xff
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqNonce {
			return append([]byte(nil), nonce...), nil
		}
		if c.Request == asv5211.ReqI2CFill && len(c.Data)-1 == 2 {
			if byte(c.Value>>8) == 0x30 {
				lastReg = byte(c.Index)
			} else {
				lastReg = 0xff
			}
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		if c.Request == asv5211.ReqRawI2CRead {
			switch lastReg {
			case 0x80:
				out[1] = 0x00
			case 0xb0:
				out[1] = 0xa9
			}
		}
		return out, nil
	}}
	br := asv5211.New(mock)
	f := frontend.New(br, 0x30)
	f.Sleep = func(time.Duration) {}
	s := NewStarter(br, 0x4a)
	s.Channel = 0
	s.Sleep = func(time.Duration) {}
	sd, err := LookupSeed("c")
	if err != nil {
		t.Fatalf("LookupSeed: %v", err)
	}
	if err := f.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := s.Unlock(sd); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if err := f.Tune(557142857); err != nil {
		t.Fatalf("Tune: %v", err)
	}
	if err := s.FilterPathStart(); err != nil {
		t.Fatalf("FilterPathStart: %v", err)
	}
	// record の順序：フィルタ経路の直後に 0x06 を 1 回送る。
	if err := s.ConfirmStart(); err != nil {
		t.Fatalf("ConfirmStart: %v", err)
	}
	if _, _, err := f.WaitLock(5 * time.Second); err != nil {
		t.Fatalf("WaitLock: %v", err)
	}
	calls := mock.Calls
	writes, wpos := i2cWrites(t, calls)
	// 初期化表の先頭 [0x30, 0x03, 0x80]、選局ステップ 1 [0x30, 0x25, 0x00]、
	// 選局の 10B 書き込み [0xc0, 0x10, 5a c6 b3 17 e2 0d f8 49] の位置。
	findWrite := func(want []byte) int {
		for j, w := range writes {
			if bytes.Equal(w, want) {
				return wpos[j]
			}
		}
		return -1
	}
	iInitFirst := findWrite([]byte{0x30, 0x03, 0x80})
	iTuneStep1 := findWrite([]byte{0x30, 0x25, 0x00})
	// 10B 書き込みは解除ラウンドの tunerProbe と選局の Tune で 2 回出る
	// （モックの読みはどちらも 0 なのでバイト列は同じ）。
	// 選局のほうは後ろのもの。
	iTune10 := -1
	for j, w := range writes {
		if bytes.Equal(w, []byte{0xc0, 0x10, 0x5a, 0xc6, 0xb3, 0x17, 0xe2, 0x0d, 0xf8, 0x49}) {
			iTune10 = wpos[j]
		}
	}
	if iInitFirst < 0 || iTuneStep1 < 0 || iTune10 < 0 {
		t.Fatalf("初期化・選局の書き込みが見つからない（初期化 %d、ステップ 1 %d、10B %d）", iInitFirst, iTuneStep1, iTune10)
	}
	// 最初のシード書き込み（0x4a、reg 0x10）と、最後のガード付き書き込み
	// （解除ラウンドの末尾の 9B）の位置。
	iSeedFirst := findCall(calls, func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqGuardedWrite && byte(c.Value) == 0x4a && byte(c.Value>>8) == 0x10
	})
	iGuardLast := -1
	for i, c := range calls {
		if c.Request == asv5211.ReqGuardedWrite {
			iGuardLast = i
		}
	}
	// ロックのポーリング（[0x30, 0x80] / [0x30, 0xb0] のあとの 0x19 読み）
	// の最後の位置と、フィルタ表の読み出し（0x04）の位置。
	var lastReg2 byte = 0xff
	iLockPollLast := -1
	iFilter := -1
	for i, c := range calls {
		if c.Request == asv5211.ReqI2CFill && len(c.Data)-1 == 2 {
			if byte(c.Value>>8) == 0x30 {
				lastReg2 = byte(c.Index)
			} else {
				lastReg2 = 0xff
			}
		}
		if c.Request == asv5211.ReqRawI2CRead && (lastReg2 == 0x80 || lastReg2 == 0xb0) {
			iLockPollLast = i
		}
		if c.Request == asv5211.ReqFilterRead && iFilter < 0 {
			iFilter = i
		}
	}
	// 初期化 → 解除（シード）→ 選局（10B・ステップ 1）→ フィルタ経路（0x04）→
	// ロック待ちの順であること。
	if !(iInitFirst < iSeedFirst && iSeedFirst < iGuardLast && iGuardLast < iTune10 && iTune10 < iTuneStep1 && iTuneStep1 < iFilter && iFilter < iLockPollLast) {
		t.Fatalf("record の順序が違う（初期化 %d、シード %d、解除末尾 %d、10B %d、ステップ 1 %d、フィルタ %d、ロック待ち %d）",
			iInitFirst, iSeedFirst, iGuardLast, iTune10, iTuneStep1, iFilter, iLockPollLast)
	}
	// 要求 0x06 はフィルタ経路（0x04）のあと・ロック待ちの前に 1 回だけ
	// 送られること（wValue=0x0001）。
	var i06, n06 int = -1, 0
	for i, c := range calls {
		if c.Request == asv5211.ReqStreamStart {
			n06++
			// wValue はチャンネル番号（ここはチューナー0 なので 0x0000。
			// チューナー1 なら 0x0001。TestStartSequence 参照）。
			if c.Value != 0x0000 {
				t.Fatalf("要求 0x06 の wValue は 0x0000 のはずが %#04x", c.Value)
			}
			if i06 < 0 {
				i06 = i
			}
		}
	}
	if n06 != 1 {
		t.Fatalf("要求 0x06 は 1 回のはずが %d 回", n06)
	}
	if !(iFilter < i06 && i06 < iLockPollLast) {
		t.Fatalf("要求 0x06 の順序が違う（フィルタ %d、0x06 %d、ロック待ち %d）", iFilter, i06, iLockPollLast)
	}
}

func TestRecordOrderStreamFirst(t *testing.T) {
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	// 復調器 0x30 の読み出しに決まった値を返す Mock。
	// [0x30, reg] の 2 バイトの溜め送りのあとの 0x19 の読み出しで、
	// 0x80=0x00、0xb0=0xa9（ロック）を返す。
	// チューナー直接 I2C の確認 [0xc0, 0x00] の読み出しは 0 を返す。
	var lastReg byte = 0xff
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqNonce {
			return append([]byte(nil), nonce...), nil
		}
		if c.Request == asv5211.ReqI2CFill && len(c.Data)-1 == 2 {
			if byte(c.Value>>8) == 0x30 {
				lastReg = byte(c.Index)
			} else {
				lastReg = 0xff
			}
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		if c.Request == asv5211.ReqRawI2CRead {
			switch lastReg {
			case 0x80:
				out[1] = 0x00
			case 0xb0:
				out[1] = 0xa9
			}
		}
		return out, nil
	}}
	br := asv5211.New(mock)
	f := frontend.New(br, 0x30)
	f.Sleep = func(time.Duration) {}
	s := NewStarter(br, 0x4a)
	s.Channel = 0
	s.Sleep = func(time.Duration) {}
	sd, err := LookupSeed("c")
	if err != nil {
		t.Fatalf("LookupSeed: %v", err)
	}
	// record の順序：初期化→解除→選局→受信の開始→フィルタ経路→ロック待ち。
	// ロック待ちのあいだに届いたチャンクは DrainWhile でためておく。
	if err := f.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := s.Unlock(sd); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if err := f.Tune(557142857); err != nil {
		t.Fatalf("Tune: %v", err)
	}
	// バルク受信をフィルタ経路の前に始める。始めた時点の USB 呼び出し数を記録する。
	startAt := len(mock.Calls)
	two := append(packetOf(0x11), packetOf(0x22)...)
	src := &fakeSource{chunks: [][]byte{two}}
	bulk, err := src.StartStream(0x81, 8, 4096, 8)
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	if err := s.FilterPathStart(); err != nil {
		t.Fatalf("FilterPathStart: %v", err)
	}
	// record の順序：フィルタ経路の直後に 0x06 を 1 回送る。
	if err := s.ConfirmStart(); err != nil {
		t.Fatalf("ConfirmStart: %v", err)
	}
	// フィルタ表の読み出し（0x04）は、受信の開始よりあとであること。
	// startAt は受信の開始時点の呼び出し数なので、それより前の
	// 位置（インデックス < startAt）にフィルタの読み出しがあってはならない。
	iFilter := findCall(mock.Calls, func(c usbdev.ControlCall) bool {
		return c.Request == asv5211.ReqFilterRead
	})
	if iFilter < 0 {
		t.Fatalf("フィルタ表の読み出しが見つからない")
	}
	if iFilter < startAt {
		t.Fatalf("フィルタ経路は受信の開始よりあとのはず（受信の開始 %d、フィルタ %d）", startAt, iFilter)
	}
	// ロック待ち（フィルタ経路のあと）。待ちのあいだに届いたチャンクは
	// DrainWhile でためておく。ためたチャンクを先に流してから受信すると、
	// パケットが流れること。
	pre, err := DrainWhile(bulk, func() error {
		_, _, err := f.WaitLock(5 * time.Second)
		return err
	})
	if err != nil {
		t.Fatalf("WaitLock: %v", err)
	}
	var out bytes.Buffer
	// record では 0x06 に初回チャンクのフックを使わない（フィルタ経路の
	// 直後に 1 回送り済み）。nil を渡してもパケットが流れること。
	packets, _, err := CaptureStreamBuffered(bulk, pre, nil, nil, 5*time.Second, &out, nil)
	if err != nil {
		t.Fatalf("CaptureStream: %v", err)
	}
	if packets != 2 {
		t.Fatalf("パケットは 2 個のはずが %d 個", packets)
	}
	// 要求 0x06 はフィルタ経路（0x04）のあと・ロック待ちの前に 1 回だけ
	// 送られること。チャンクが流れたあとも、フックで 2 回目が送られてはならない。
	var i06, n06 int = -1, 0
	var lastReg2 byte = 0xff
	iLockPollFirst := -1
	for i, c := range mock.Calls {
		if c.Request == asv5211.ReqStreamStart {
			n06++
			// wValue はチャンネル番号（ここはチューナー0 なので 0x0000。
			// チューナー1 なら 0x0001。TestStartSequence 参照）。
			if c.Value != 0x0000 {
				t.Fatalf("要求 0x06 の wValue は 0x0000 のはずが %#04x", c.Value)
			}
			if i06 < 0 {
				i06 = i
			}
		}
		if c.Request == asv5211.ReqI2CFill && len(c.Data)-1 == 2 {
			if byte(c.Value>>8) == 0x30 {
				lastReg2 = byte(c.Index)
			} else {
				lastReg2 = 0xff
			}
		}
		if c.Request == asv5211.ReqRawI2CRead && (lastReg2 == 0x80 || lastReg2 == 0xb0) && iLockPollFirst < 0 {
			iLockPollFirst = i
		}
	}
	if n06 != 1 {
		t.Fatalf("要求 0x06 は 1 回のはずが %d 回", n06)
	}
	if iLockPollFirst < 0 {
		t.Fatalf("ロックのポーリングが見つからない")
	}
	if !(iFilter < i06 && i06 < iLockPollFirst) {
		t.Fatalf("要求 0x06 の順序が違う（フィルタ %d、0x06 %d、ロック待ち %d）", iFilter, i06, iLockPollFirst)
	}
	// 統計は Stop のあとで読む。
	bulk.Stop()
	if got := bulk.Stats(); got.Errors != 0 || got.Dropped != 0 || got.LastError != nil {
		t.Fatalf("統計は 0 のはずが %+v", got)
	}
}

// TestDrainWhile は、fn が動いているあいだに届いたチャンクをためて返し、
// あとで CaptureStreamBuffered に渡すと先に流れることを確かめる。
// ベンダーでは初回 BULK 51B がロック待ちのあいだに届くため、
// ロック待ちのあいだも読む人を置いておく必要がある。
func TestDrainWhile(t *testing.T) {
	// チャンクを、fn が動いているあいだに少しずつ流すストリーム。
	ch := make(chan []byte, 4)
	s := &fakeStream{ch: ch}
	p1 := packetOf(0x11)
	p2 := packetOf(0x22)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ch <- p1
		time.Sleep(50 * time.Millisecond)
		ch <- p2
		close(ch)
	}()
	pre, err := DrainWhile(s, func() error {
		// fn が動いているあいだにチャンクが届く。
		time.Sleep(120 * time.Millisecond)
		return nil
	})
	if err != nil {
		t.Fatalf("DrainWhile: %v", err)
	}
	<-done
	if len(pre) != 2 {
		t.Fatalf("ためたチャンクは 2 個のはずが %d 個", len(pre))
	}
	if !bytes.Equal(pre[0], p1) || !bytes.Equal(pre[1], p2) {
		t.Fatalf("ためたチャンクの中身が違う")
	}
	// ためたチャンクを先に流すと、パケットが 2 個出ること。
	// ストリームは閉じているので、時間切れの受信の窓はすぐ終わる。
	var out bytes.Buffer
	hooked := 0
	packets, _, err := CaptureStreamBuffered(s, pre, nil, nil, 5*time.Second, &out, func() { hooked++ })
	if err != nil {
		t.Fatalf("CaptureStreamBuffered: %v", err)
	}
	if packets != 2 {
		t.Fatalf("パケットは 2 個のはずが %d 個", packets)
	}
	if hooked != 1 {
		t.Fatalf("フックは初回チャンクで 1 回だけのはずが %d 回", hooked)
	}
	// fn がエラーを返しても、ためたチャンクは返すこと。
	ch2 := make(chan []byte, 1)
	s2 := &fakeStream{ch: ch2}
	ch2 <- p1
	close(ch2)
	pre2, err := DrainWhile(s2, func() error { return errors.New("ロックしない") })
	if err == nil {
		t.Fatalf("fn のエラーが返るはず")
	}
	if len(pre2) != 1 {
		t.Fatalf("ためたチャンクは 1 個のはずが %d 個", len(pre2))
	}
	if !bytes.Equal(pre2[0], p1) {
		t.Fatalf("ためたチャンクの中身が違う")
	}
}

// TestCaptureStreamBuffered は、pre のチャンクとあとから届くチャンクの
// 両方が流れること、フックは初回チャンクで 1 回だけ呼ばれることを確かめる。
func TestCaptureStreamBuffered(t *testing.T) {
	p1 := packetOf(0x11)
	p2 := packetOf(0x22)
	// あとから届くチャンク（p2）を入れて閉じたストリーム。
	ch := make(chan []byte, 1)
	ch <- p2
	close(ch)
	s := &fakeStream{ch: ch}
	var out bytes.Buffer
	hooked := 0
	packets, n, err := CaptureStreamBuffered(s, [][]byte{p1}, nil, nil, 5*time.Second, &out, func() { hooked++ })
	if err != nil {
		t.Fatalf("CaptureStreamBuffered: %v", err)
	}
	if packets != 2 {
		t.Fatalf("パケットは 2 個のはずが %d 個", packets)
	}
	if n != int64(len(p1)+len(p2)) {
		t.Fatalf("読み出しは %d バイトのはずが %d バイト", len(p1)+len(p2), n)
	}
	if hooked != 1 {
		t.Fatalf("フックは初回チャンクで 1 回だけのはずが %d 回", hooked)
	}
	if !bytes.Equal(out.Bytes()[:PacketSize], p1) || !bytes.Equal(out.Bytes()[PacketSize:], p2) {
		t.Fatalf("出力の順序が違う（pre が先のはず）")
	}
	// pre が空なら CaptureStream と同じ（TestCaptureStream で確認済み）。
}

// fakeCWCard は CW 交換の試験用の偽のカード。
type fakeCWCard struct {
	mu    sync.Mutex
	calls [][]byte // 渡された ECM の列
	cw    [16]byte
	err   error
}

func (f *fakeCWCard) ProcessECM(ecm []byte) ([16]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]byte(nil), ecm...))
	if f.err != nil {
		return [16]byte{}, f.err
	}
	return f.cw, nil
}

func (f *fakeCWCard) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// fakeECMSource は CW 交換の試験用の偽の ECM の元。
type fakeECMSource struct {
	mu  sync.Mutex
	ecm []byte
	ok  bool
}

func (f *fakeECMSource) Latest() ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.ok {
		return nil, false
	}
	return append([]byte(nil), f.ecm...), true
}

func (f *fakeECMSource) set(ecm []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ecm = append([]byte(nil), ecm...)
	f.ok = true
}

// waitCWCalls は、fakeCWCard の呼び出し回数が n になるまで待つ。
func waitCWCalls(t *testing.T, f *fakeCWCard, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if f.callCount() >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("ProcessECM の呼び出しが %d 回にならない（いま %d 回）", n, f.callCount())
}

func TestCWExchangerExchangesNewECM(t *testing.T) {
	ecm := make([]byte, 30)
	for i := range ecm {
		ecm[i] = byte(i)
	}
	src := &fakeECMSource{}
	src.set(ecm)
	card := &fakeCWCard{cw: [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}}
	var log bytes.Buffer
	x := NewCWExchanger(card, src)
	x.Interval = 30 * time.Millisecond
	x.Log = &log
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.Run(ctx)
	}()
	// 1 回の交換を待ってから、数回分の間隔だけ待つ。
	// ECM が変わらなければ、2 回目の交換はしない。
	waitCWCalls(t, card, 1)
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done
	if got := card.callCount(); got != 1 {
		t.Fatalf("ECM が変わらなければ交換は 1 回だけのはずが %d 回", got)
	}
	cw, ok := x.LatestCW()
	if !ok {
		t.Fatalf("交換が成功したのに CW が取れない")
	}
	if cw != card.cw {
		t.Fatalf("CW は % x のはずが % x", card.cw, cw)
	}
	if !strings.Contains(log.String(), "CW 交換") || !strings.Contains(log.String(), "0102030405060708") {
		t.Fatalf("成功のログに CW 交換と CW がない：%q", log.String())
	}
}

func TestCWExchangerECMChange(t *testing.T) {
	ecm1 := make([]byte, 30)
	for i := range ecm1 {
		ecm1[i] = byte(i)
	}
	ecm2 := make([]byte, 30)
	for i := range ecm2 {
		ecm2[i] = byte(0x80 + i)
	}
	src := &fakeECMSource{}
	src.set(ecm1)
	card := &fakeCWCard{cw: [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}}
	var log bytes.Buffer
	x := NewCWExchanger(card, src)
	x.Interval = 30 * time.Millisecond
	x.Log = &log
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.Run(ctx)
	}()
	// 1 回目の交換を待ってから ECM を変え、2 回目の交換を待つ。
	waitCWCalls(t, card, 1)
	src.set(ecm2)
	waitCWCalls(t, card, 2)
	cancel()
	<-done
	if got := card.callCount(); got != 2 {
		t.Fatalf("ECM が変われば交換は 2 回のはずが %d 回", got)
	}
	if !strings.Contains(log.String(), "CW が変わった") {
		t.Fatalf("CW が変わったログがない：%q", log.String())
	}
}

func TestCWExchangerRunFastFirstCW(t *testing.T) {
	// Run は、ECM を短い間隔（既定 200 ms）で確認する。
	// ECM が録画の開始直後に現れても、すぐ（1 秒以内に）交換する。
	ecm := make([]byte, 30)
	for i := range ecm {
		ecm[i] = byte(i)
	}
	src := &fakeECMSource{} // 最初は ECM が無い。
	card := &fakeCWCard{cw: [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}}
	x := NewCWExchanger(card, src)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.Run(ctx)
	}()
	// 100 ms 後に ECM が現れる（録画の開始直後に PAT→PMT→ECM が
	// 見つかるのと同じ）。
	time.AfterFunc(100*time.Millisecond, func() { src.set(ecm) })
	// 1 秒以内に CW が取れること。
	deadline := time.Now().Add(1 * time.Second)
	for {
		if _, ok := x.LatestCW(); ok {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("ECM が現れてから 1 秒たっても CW が取れない")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := card.callCount(); got != 1 {
		t.Fatalf("最初の CW は 1 回の交換のはずが %d 回", got)
	}
}

func TestCWExchangerSecondECMFast(t *testing.T) {
	// 最初の CW のあとも、確認の間隔は短いまま。
	// 2 秒に緩むと、新しい ECM を見逃して切り替えのあと最大 2 秒
	// あいだ古い CW で復号してしまい、フレームが壊れる。
	// 200 ms の間隔なら、ECM が変わって 500 ms 以内に交換する。
	ecm1 := make([]byte, 30)
	for i := range ecm1 {
		ecm1[i] = byte(i)
	}
	ecm2 := make([]byte, 30)
	for i := range ecm2 {
		ecm2[i] = byte(0x80 + i)
	}
	src := &fakeECMSource{}
	src.set(ecm1)
	card := &fakeCWCard{cw: [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}}
	x := NewCWExchanger(card, src)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.Run(ctx)
	}()
	waitCWCalls(t, card, 1)
	changed := time.Now()
	src.set(ecm2)
	deadline := changed.Add(500 * time.Millisecond)
	for {
		if card.callCount() >= 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("ECM が変わってから 500 ms たっても 2 回目の交換が無い")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := card.callCount(); got != 2 {
		t.Fatalf("ECM が変われば交換は 2 回のはずが %d 回", got)
	}
}

func TestCWExchangerNoECM(t *testing.T) {
	src := &fakeECMSource{} // ECM はまだ来ていない。
	card := &fakeCWCard{}
	x := NewCWExchanger(card, src)
	x.Interval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.Run(ctx)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	if got := card.callCount(); got != 0 {
		t.Fatalf("ECM が無ければ交換はしないはずが %d 回", got)
	}
	if _, ok := x.LatestCW(); ok {
		t.Fatalf("交換していないのに CW がある")
	}
}

func TestCWExchangerFailureContinues(t *testing.T) {
	ecm := make([]byte, 30)
	for i := range ecm {
		ecm[i] = byte(i)
	}
	src := &fakeECMSource{}
	src.set(ecm)
	card := &fakeCWCard{err: errors.New("カードが応答しない")}
	var log bytes.Buffer
	x := NewCWExchanger(card, src)
	x.Interval = 30 * time.Millisecond
	x.Log = &log
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.Run(ctx)
	}()
	// 失敗しても、ECM が変わっていないため次の間隔でまた試す。
	waitCWCalls(t, card, 2)
	cancel()
	<-done
	if !strings.Contains(log.String(), "CW 交換に失敗") {
		t.Fatalf("失敗の警告ログがない：%q", log.String())
	}
	if _, ok := x.LatestCW(); ok {
		t.Fatalf("失敗したのに CW がある")
	}
}

func TestCWExchangerExchangeNow(t *testing.T) {
	// ExchangeNow は、ゴルーチンを始める前に 1 回だけ同期的に交換する。
	// ECM があればすぐ CW が取れ、変わっていなければ 2 回目は送らない。
	// ECM がまだ無ければ何もしない。
	ecm := make([]byte, 30)
	for i := range ecm {
		ecm[i] = byte(i)
	}
	src := &fakeECMSource{}
	card := &fakeCWCard{cw: [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}}
	var log bytes.Buffer
	x := NewCWExchanger(card, src)
	x.Log = &log
	// ECM が無ければ何もしない。
	x.ExchangeNow()
	if got := card.callCount(); got != 0 {
		t.Fatalf("ECM が無ければ交換はしないはずが %d 回", got)
	}
	if _, ok := x.LatestCW(); ok {
		t.Fatalf("交換していないのに CW がある")
	}
	// ECM が来たら、ExchangeNow ですぐ 1 回交換する。
	src.set(ecm)
	x.ExchangeNow()
	if got := card.callCount(); got != 1 {
		t.Fatalf("ExchangeNow で 1 回交換するはずが %d 回", got)
	}
	cw, ok := x.LatestCW()
	if !ok {
		t.Fatalf("ExchangeNow が成功したのに CW が取れない")
	}
	if cw != card.cw {
		t.Fatalf("CW は % x のはずが % x", card.cw, cw)
	}
	// ECM が変わっていなければ、もう 1 回呼んでも送らない。
	x.ExchangeNow()
	if got := card.callCount(); got != 1 {
		t.Fatalf("ECM が変わらなければ 2 回目は送らないはずが %d 回", got)
	}
	// そのあと Run を始めても、ECM が変わっていないので即座の交換はしない。
	x.Interval = 30 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.Run(ctx)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	if got := card.callCount(); got != 1 {
		t.Fatalf("Run の即座の交換も ECM が変わっていなければ送らないはずが %d 回", got)
	}
}
