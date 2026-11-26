package stream

import (
	"bytes"
	"testing"
	"time"

	"rechz2w/internal/asv5211"
	"rechz2w/internal/usbfs"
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

func TestStartSequence(t *testing.T) {
	// 0x1a の nonce は固定の値を返す。
	mock := &usbfs.Mock{Handler: func(c usbfs.ControlCall) ([]byte, error) {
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
	s := NewStarter(asv5211.New(mock), 0x4a)
	seed, err := LookupSeed("a")
	if err != nil {
		t.Fatalf("LookupSeed: %v", err)
	}
	if err := s.Start(seed); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// 呼び出しの順序を確かめる。
	// 1. レジスタ 0x05 = 0xa0（0x03）。
	// 2. 平文の 0 書き（0x0d/0x0e で [0x10, 0×16] を 17 バイト）。
	// 3. ガード付き書き込み（0x1c）16 回（シード）。
	// 4. CF：0x40=0（0x03）、0x41/0x43=0x1fff（0x03×4）。
	// 5. 要求 0x06。
	calls := mock.Calls
	if len(calls) == 0 {
		t.Fatalf("呼び出しがない")
	}
	if calls[0].Request != asv5211.ReqRegWrite || byte(calls[0].Value>>8) != 0x05 || byte(calls[0].Index) != 0xa0 {
		t.Fatalf("最初はレジスタ 0x05=0xa0 のはずが req=%#02x val=%#04x idx=%#04x", calls[0].Request, calls[0].Value, calls[0].Index)
	}
	var guarded, reg06 int
	for _, c := range calls {
		if c.Request == asv5211.ReqGuardedWrite {
			guarded++
		}
		if c.Request == asv5211.ReqStreamStart {
			reg06++
		}
	}
	if guarded != 16 {
		t.Fatalf("ガード付き書き込みは 16 回のはずが %d 回", guarded)
	}
	if reg06 != 1 {
		t.Fatalf("要求 0x06 は 1 回のはずが %d 回", reg06)
	}
	last := calls[len(calls)-1]
	if last.Request != asv5211.ReqStreamStart {
		t.Fatalf("最後は要求 0x06 のはずが %#02x", last.Request)
	}
}

// fakeStream は Capture の試験用の受信。決まったチャンクを流して閉じる。
type fakeStream struct {
	ch chan []byte
}

func (f *fakeStream) Chunks() <-chan []byte { return f.ch }
func (f *fakeStream) Stop()                 {}

type fakeSource struct {
	chunks [][]byte
}

func (f *fakeSource) StartStream(endpoint uint8, count, size, queue int) (ChunkStream, error) {
	ch := make(chan []byte, len(f.chunks))
	for _, c := range f.chunks {
		ch <- c
	}
	close(ch)
	return &fakeStream{ch: ch}, nil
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
	if _, err := LookupSeed("c"); err == nil {
		t.Fatalf("c が通ってしまった")
	}
	// シード a の鍵が coax シードの鍵と一致すること。
	a, _ := LookupSeed("a")
	if !bytes.Equal(a.KeyHead, []byte{0x0c, 0xac, 0x70, 0xe0, 0x0c, 0x68, 0x30, 0xa0}) {
		t.Fatalf("シード a の鍵（先頭）が違う: % x", a.KeyHead)
	}
	if !bytes.Equal(a.KeyTail, []byte{0xac, 0x04, 0x90, 0x84, 0x80, 0x04, 0x80, 0xc0}) {
		t.Fatalf("シード a の鍵（末尾）が違う: % x", a.KeyTail)
	}
}
