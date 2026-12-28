package board

import (
	"io"
	"testing"
	"time"

	"rechz2w/internal/asv5211"
	"github.com/musemugi1980/reccommon/usbdev"
)

func newTestBoard(mock *usbdev.Mock) *Board {
	return &Board{bridge: asv5211.New(mock), tuner: 0, Log: io.Discard, Sleep: func(time.Duration) {}}
}

func TestTunerAddresses(t *testing.T) {
	var t0 Tuner = 0
	var t1 Tuner = 1
	if t0.CardAddr() != 0x4a || t0.DemodAddr() != 0x30 || t0.ResetMask() != 0x11 || t0.BulkEndpoint() != 0x81 {
		t.Fatalf("チューナー 0 のアドレスが違う: card %#02x demod %#02x mask %#02x ep %#02x",
			t0.CardAddr(), t0.DemodAddr(), t0.ResetMask(), t0.BulkEndpoint())
	}
	if t1.CardAddr() != 0x4c || t1.DemodAddr() != 0x34 || t1.ResetMask() != 0x80 || t1.BulkEndpoint() != 0x82 {
		t.Fatalf("チューナー 1 のアドレスが違う: card %#02x demod %#02x mask %#02x ep %#02x",
			t1.CardAddr(), t1.DemodAddr(), t1.ResetMask(), t1.BulkEndpoint())
	}
}

func TestOpenSequence(t *testing.T) {
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqRegRead && (c.Value == 0x4a|0x09<<8 || c.Value == 0x4c|0x09<<8) {
			// ASIE5606 の版 0x06（B 版）。両系統とも。
			return []byte{1, 0x06}, nil
		}
		if c.Request == asv5211.ReqCustomerInfo {
			// 状態 1 に続く 0x39 バイト。+0x02 に USB ID、+0x06 に名前を入れる。
			out := make([]byte, 0x3a)
			out[0] = 1
			out[1+2] = 0x04
			out[1+3] = 0xbb
			out[1+4] = 0x05
			out[1+5] = 0x26
			copy(out[1+6:], "I-O DATA  ")
			return out, nil
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		return out, nil
	}}
	b := newTestBoard(mock)
	info, err := b.Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer b.Close()
	if info.VendorID != 0x04bb || info.Product != 0x0526 {
		t.Fatalf("GetCusInfo の USB ID は 04bb:0526 のはずが %04x:%04x", info.VendorID, info.Product)
	}
	// 転送の順序を確認する：起動時の GPIO（主・拡張）→ GetCusInfo → 0x17 →
	// リセットのパルス（ff・00・ff）→ 版の読み出し。両系統分（0x4a、0x4c）。
	var reqs []byte
	for _, c := range mock.Calls {
		reqs = append(reqs, c.Request)
	}
	want := []byte{
		asv5211.ReqGPIO, asv5211.ReqGPIOEx, asv5211.ReqCustomerInfo, asv5211.ReqSysCtrlRead,
		asv5211.ReqGPIO, asv5211.ReqGPIO, asv5211.ReqGPIO, asv5211.ReqRegRead,
		asv5211.ReqGPIO, asv5211.ReqGPIO, asv5211.ReqGPIO, asv5211.ReqRegRead,
	}
	if len(reqs) < len(want) {
		t.Fatalf("転送は %d 回以上のはずが %d 回: %x", len(want), len(reqs), reqs)
	}
	for i, w := range want {
		if reqs[i] != w {
			t.Fatalf("転送 %d は %#02x のはずが %#02x（全体: %x）", i, w, reqs[i], reqs)
		}
	}
	// 起動時の GPIO の値を確認する。
	if mock.Calls[0].Value != 0x07|0xfb<<8 {
		t.Fatalf("主 GPIO は値 0x07 mask 0xfb（wValue %#04x）のはずが %#04x", 0x07|0xfb<<8, mock.Calls[0].Value)
	}
	if mock.Calls[1].Value != 0x0d|0x02<<8 {
		t.Fatalf("拡張 GPIO は値 0x0d mask 0x02（wValue %#04x）のはずが %#04x", 0x0d|0x02<<8, mock.Calls[1].Value)
	}
}

func TestOpenResetsBothCards(t *testing.T) {
	// 選んだチューナーによらず、開くときに両系統のカードをリセットすること。
	for _, tuner := range []Tuner{0, 1} {
		mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
			if c.Request == asv5211.ReqRegRead && (c.Value == 0x4a|0x09<<8 || c.Value == 0x4c|0x09<<8) {
				return []byte{1, 0x06}, nil
			}
			out := make([]byte, len(c.Data))
			if len(out) > 0 {
				out[0] = 1
			}
			return out, nil
		}}
		b := &Board{bridge: asv5211.New(mock), tuner: tuner, Log: io.Discard, Sleep: func(time.Duration) {}}
		if _, err := b.Open(); err != nil {
			t.Fatalf("チューナー %d の Open: %v", tuner, err)
		}
		if err := b.Close(); err != nil {
			t.Fatalf("チューナー %d の Close: %v", tuner, err)
		}
		// リセットのパルスは GPIO の wValue = 値 | mask<<8。mask 0x11 が 0x4a 側、
		// mask 0x80 が 0x4c 側で、それぞれ値 ff・00・ff の順に送られること。
		var pulses [2][]uint8
		var reads []uint16
		for _, c := range mock.Calls {
			if c.Request == asv5211.ReqGPIO {
				switch uint8(c.Value >> 8) {
				case 0x11:
					pulses[0] = append(pulses[0], uint8(c.Value))
				case 0x80:
					pulses[1] = append(pulses[1], uint8(c.Value))
				}
			}
			if c.Request == asv5211.ReqRegRead && c.Value>>8 == 0x09 {
				reads = append(reads, c.Value)
			}
		}
		for i, want := range [][]uint8{{0xff, 0x00, 0xff}, {0xff, 0x00, 0xff}} {
			if len(pulses[i]) != len(want) {
				t.Fatalf("チューナー %d：カード %d のリセットのパルスは %v のはずが %v", tuner, i, want, pulses[i])
			}
			for j, v := range want {
				if pulses[i][j] != v {
					t.Fatalf("チューナー %d：カード %d のリセットのパルス %d は %#02x のはずが %#02x", tuner, i, j, v, pulses[i][j])
				}
			}
		}
		// 版の読み出しは 0x4a（0x094a）のあと 0x4c（0x094c）の順。
		if len(reads) != 2 || reads[0] != 0x4a|0x09<<8 || reads[1] != 0x4c|0x09<<8 {
			t.Fatalf("チューナー %d：版の読み出しは [0x094a 0x094c] のはずが %x", tuner, reads)
		}
	}
}

func TestOpenRejectsWrongRevision(t *testing.T) {
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqRegRead && c.Value == 0x4a|0x09<<8 {
			return []byte{1, 0x05}, nil
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		return out, nil
	}}
	b := newTestBoard(mock)
	if _, err := b.Open(); err == nil {
		t.Fatalf("版が 0x06 でないのに Open が通ってしまった")
	}
}

func TestCloseSequence(t *testing.T) {
	mock := &usbdev.Mock{Handler: func(c usbdev.ControlCall) ([]byte, error) {
		if c.Request == asv5211.ReqRegRead && (c.Value == 0x4a|0x09<<8 || c.Value == 0x4c|0x09<<8) {
			return []byte{1, 0x06}, nil
		}
		out := make([]byte, len(c.Data))
		if len(out) > 0 {
			out[0] = 1
		}
		return out, nil
	}}
	b := newTestBoard(mock)
	if _, err := b.Open(); err != nil {
		t.Fatalf("Open: %v", err)
	}
	openCalls := len(mock.Calls)
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closeCalls := mock.Calls[openCalls:]
	// 閉じる手順の順序：0x07（ch 0・1）→ 0x03（0x4c の 0x80）→ 0x21（値 1）→
	// 0x03（0x4a の 0x80・0x04・0x00）→ 0x21（値 0）→ GPIO（0xd4・0x08）。
	// keepalive の 437.5 ms 読み出しが間に入ることがあるため、
	// 0x02 の読み出しは無視して順序を確かめる。
	var reqs []byte
	for _, c := range closeCalls {
		if c.Request == asv5211.ReqRegRead {
			continue
		}
		reqs = append(reqs, c.Request)
	}
	want := []byte{
		asv5211.ReqStreamStop, asv5211.ReqStreamStop,
		asv5211.ReqRegWrite, asv5211.ReqReq21,
		asv5211.ReqRegWrite, asv5211.ReqRegWrite, asv5211.ReqRegWrite,
		asv5211.ReqReq21,
		asv5211.ReqGPIO, asv5211.ReqGPIO,
	}
	if len(reqs) != len(want) {
		t.Fatalf("閉じる転送は %d 回のはずが %d 回: %x", len(want), len(reqs), reqs)
	}
	for i, w := range want {
		if reqs[i] != w {
			t.Fatalf("閉じる転送 %d は %#02x のはずが %#02x（全体: %x）", i, w, reqs[i], reqs)
		}
	}
}
