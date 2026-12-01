package stream

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"rechz2w/internal/multi2"
)

// MULTI2 の試験用の鍵。recfriio の testdata/arib25-multi2.txt の
// sys・cbc・key と同じ値（作り物の鍵）。
var (
	testMulti2SysKey = []byte{
		0xdc, 0x04, 0x65, 0xaa, 0x1f, 0xad, 0x1d, 0x5a,
		0xda, 0xe5, 0xac, 0x1b, 0x1e, 0x5f, 0x13, 0x70,
		0x79, 0x6c, 0xfd, 0x10, 0xff, 0x19, 0xaf, 0x60,
		0x1d, 0x04, 0xac, 0xb4, 0x1d, 0x02, 0x2b, 0x46,
	}
	testMulti2InitCBC = []byte{0x78, 0x73, 0x3a, 0xf2, 0xdf, 0x5f, 0xae, 0xb7}
	testMulti2CW1     = [16]byte{
		0x08, 0x59, 0xd1, 0xee, 0x39, 0x10, 0xcb, 0x48,
		0x95, 0xb5, 0xcc, 0x89, 0x29, 0x11, 0xff, 0x06,
	}
	testMulti2CW2 = [16]byte{
		0x18, 0x69, 0xe1, 0xfe, 0x49, 0x20, 0xdb, 0x58,
		0xa5, 0xc5, 0xdc, 0x99, 0x39, 0x21, 0x0f, 0x16,
	}
)

// testScrambledPacket は、平文のペイロードを持つ TS パケットを作り、
// ペイロードを MULTI2 で暗号化して返す。sc はスクランブル制御ビット
// （2=偶数鍵、3=奇数鍵）。afl は適応フィールド長（0 なら適応フィールド無し）。
// 返り値は、暗号化されたパケットと、暗号化する前の平文パケット。
func testScrambledPacket(t *testing.T, sc int, afl int, cw [16]byte) (scrambled, plain []byte) {
	t.Helper()
	plain = make([]byte, PacketSize)
	plain[0] = 0x47
	plain[1] = 0x41 // PID 0x0100（映像）。
	plain[2] = 0x00
	if afl == 0 {
		plain[3] = 0x10 // ペイロードのみ。スクランブル制御ビットは 0（復号後の姿）。
	} else {
		plain[3] = 0x30 // 適応フィールド＋ペイロード。
		plain[4] = byte(afl)
		for i := 5; i < 5+afl; i++ {
			plain[i] = 0x00 // 適応フィールドは平文のまま。
		}
	}
	off := 4
	if afl > 0 {
		off += 1 + afl
	}
	for i := off; i < PacketSize; i++ {
		plain[i] = byte(i * 7) // 平文のペイロード。
	}
	scrambled = append([]byte(nil), plain...)
	// 暗号化する側は、スクランブル制御ビットを立ててからペイロードを暗号化する。
	scrambled[3] = byte(sc<<6) | (plain[3] & 0x3f)
	c := multi2.New(testMulti2SysKey, testMulti2InitCBC, 4)
	c.SetScrambleKey(cw[:])
	c.Encrypt(sc, scrambled[off:])
	return scrambled, plain
}

func TestMulti2DecryptPacket(t *testing.T) {
	for _, sc := range []int{2, 3} {
		scrambled, plain := testScrambledPacket(t, sc, 0, testMulti2CW1)
		d := NewMulti2Decryptor(testMulti2SysKey, testMulti2InitCBC, func() ([16]byte, bool) {
			return testMulti2CW1, true
		})
		got := append([]byte(nil), scrambled...)
		if !d.DecryptPacket(got) {
			t.Fatalf("sc=%d: 復号しなかった", sc)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("sc=%d: 復号したら平文に戻らない", sc)
		}
		if got[3]&0xc0 != 0 {
			t.Fatalf("sc=%d: スクランブル制御ビットが 0 にならない（%#02x）", sc, got[3])
		}
	}
}

func TestMulti2DecryptPacketWithAdaptation(t *testing.T) {
	// 適応フィールド長 5 で、ペイロードは 178 バイト（8 の倍数ではない）。
	// 末尾の 2 バイトは OFB で復号する。末尾を残すと平文に戻らない。
	scrambled, plain := testScrambledPacket(t, 3, 5, testMulti2CW1)
	d := NewMulti2Decryptor(testMulti2SysKey, testMulti2InitCBC, func() ([16]byte, bool) {
		return testMulti2CW1, true
	})
	got := append([]byte(nil), scrambled...)
	if !d.DecryptPacket(got) {
		t.Fatalf("適応フィールド付きのパケットを復号しなかった")
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("適応フィールド付きのパケットが平文に戻らない（末尾の OFB が要る）")
	}
	// 適応フィールド自体は変わらない。
	if !bytes.Equal(got[4:10], plain[4:10]) {
		t.Fatalf("適応フィールドが変わってしまった")
	}
}

func TestMulti2DecryptPacketClear(t *testing.T) {
	// sc=0（平文）のパケットはそのまま。
	p := make([]byte, PacketSize)
	p[0] = 0x47
	p[1] = 0x40
	p[2] = 0x00
	p[3] = 0x10
	for i := 4; i < PacketSize; i++ {
		p[i] = byte(i)
	}
	d := NewMulti2Decryptor(testMulti2SysKey, testMulti2InitCBC, func() ([16]byte, bool) {
		return testMulti2CW1, true
	})
	before := append([]byte(nil), p...)
	if d.DecryptPacket(p) {
		t.Fatalf("平文のパケットを復号したと返した")
	}
	if !bytes.Equal(p, before) {
		t.Fatalf("平文のパケットが変わってしまった")
	}
}

func TestMulti2DecryptPacketNoPayload(t *testing.T) {
	// 適応フィールドのみ（ペイロード無し、afc=2）のパケットはそのまま。
	p := make([]byte, PacketSize)
	p[0] = 0x47
	p[1] = 0x41
	p[2] = 0x00
	p[3] = 0xc0 | 0x20 // sc=3、適応フィールドのみ。
	p[4] = 183
	d := NewMulti2Decryptor(testMulti2SysKey, testMulti2InitCBC, func() ([16]byte, bool) {
		return testMulti2CW1, true
	})
	before := append([]byte(nil), p...)
	if d.DecryptPacket(p) {
		t.Fatalf("ペイロード無しのパケットを復号したと返した")
	}
	if !bytes.Equal(p, before) {
		t.Fatalf("ペイロード無しのパケットが変わってしまった")
	}
}

func TestMulti2DecryptPacketNoCW(t *testing.T) {
	scrambled, _ := testScrambledPacket(t, 3, 0, testMulti2CW1)
	var log bytes.Buffer
	d := NewMulti2Decryptor(testMulti2SysKey, testMulti2InitCBC, func() ([16]byte, bool) {
		return [16]byte{}, false
	})
	d.Log = &log
	// CW が無くても、パケットは捨てずにそのまま出す。
	before := append([]byte(nil), scrambled...)
	if d.DecryptPacket(scrambled) {
		t.Fatalf("CW が無いのに復号したと返した")
	}
	if !bytes.Equal(scrambled, before) {
		t.Fatalf("CW が無いのにパケットが変わってしまった")
	}
	// 警告は 1 回だけ。
	d.DecryptPacket(scrambled)
	if got := log.String(); strings.Count(got, "CW がまだ無い") != 1 {
		t.Fatalf("CW 無しの警告は 1 回のはずが、ログは %q", got)
	}
}

func TestMulti2DecryptPacketCWChange(t *testing.T) {
	// CW が ECM ごとに変わる。パケットごとに最新の CW を見ること。
	current := testMulti2CW1
	d := NewMulti2Decryptor(testMulti2SysKey, testMulti2InitCBC, func() ([16]byte, bool) {
		return current, true
	})
	scrambled1, plain1 := testScrambledPacket(t, 3, 0, testMulti2CW1)
	got1 := append([]byte(nil), scrambled1...)
	if !d.DecryptPacket(got1) || !bytes.Equal(got1, plain1) {
		t.Fatalf("1 枚目の CW での復号に失敗した")
	}
	// CW が変わる。2 枚目は新しい CW で暗号化してある。
	current = testMulti2CW2
	scrambled2, plain2 := testScrambledPacket(t, 2, 0, testMulti2CW2)
	got2 := append([]byte(nil), scrambled2...)
	if !d.DecryptPacket(got2) || !bytes.Equal(got2, plain2) {
		t.Fatalf("CW が変わったあとの復号に失敗した（古い CW のまま）")
	}
}

func TestCaptureStreamBufferedWithMulti2(t *testing.T) {
	// 受信の配線：スクランブルされたパケットが CaptureStreamBuffered を
	// 通ると、平文になって sc=0 で出る。平文のパケットはそのまま。
	scrambled, plain := testScrambledPacket(t, 3, 0, testMulti2CW1)
	clearPacket := make([]byte, PacketSize)
	clearPacket[0] = 0x47
	clearPacket[1] = 0x40
	clearPacket[2] = 0x00
	clearPacket[3] = 0x10
	for i := 4; i < PacketSize; i++ {
		clearPacket[i] = 0x33
	}
	ch := make(chan []byte, 1)
	ch <- append(append([]byte(nil), scrambled...), clearPacket...)
	close(ch)
	s := &fakeStream{ch: ch}
	m2 := NewMulti2Decryptor(testMulti2SysKey, testMulti2InitCBC, func() ([16]byte, bool) {
		return testMulti2CW1, true
	})
	var out bytes.Buffer
	packets, _, err := CaptureStreamBuffered(s, nil, nil, m2, 5*time.Second, &out, nil)
	if err != nil {
		t.Fatalf("CaptureStreamBuffered: %v", err)
	}
	if packets != 2 {
		t.Fatalf("パケットは 2 個のはずが %d 個", packets)
	}
	if out.Len() != 2*PacketSize {
		t.Fatalf("出力は %d バイトのはずが %d バイト", 2*PacketSize, out.Len())
	}
	if got := out.Bytes()[:PacketSize]; !bytes.Equal(got, plain) {
		t.Fatalf("1 枚目が平文に戻らない")
	}
	if got := out.Bytes()[PacketSize:]; !bytes.Equal(got, clearPacket) {
		t.Fatalf("2 枚目（平文）が変わってしまった")
	}
}

func TestCaptureStreamBufferedWithoutMulti2(t *testing.T) {
	// m2 が nil なら、スクランブルされたパケットはそのまま出る（以前の挙動）。
	scrambled, _ := testScrambledPacket(t, 3, 0, testMulti2CW1)
	ch := make(chan []byte, 1)
	ch <- append([]byte(nil), scrambled...)
	close(ch)
	s := &fakeStream{ch: ch}
	var out bytes.Buffer
	packets, _, err := CaptureStreamBuffered(s, nil, nil, nil, 5*time.Second, &out, nil)
	if err != nil {
		t.Fatalf("CaptureStreamBuffered: %v", err)
	}
	if packets != 1 {
		t.Fatalf("パケットは 1 個のはずが %d 個", packets)
	}
	if got := out.Bytes(); !bytes.Equal(got, scrambled) {
		t.Fatalf("m2 が nil なのにパケットが変わってしまった")
	}
}
