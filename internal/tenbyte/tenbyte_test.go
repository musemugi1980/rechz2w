// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT

package tenbyte

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestPayload(t *testing.T) {
	cases := []struct {
		name string
		read string
		want string
	}{
		// 観測ペア（mAgicTV キャプチャ。報告書 §4.1）。
		{"A tuner 0 unlock", "95c5a099", "9f5c431227cdf8e6"},
		{"B tuner 1 unlock", "02288308", "d8fd199dc98578f3"},
		{"C tuner 1 tune", "c77b310d", "2d14ffcd58b0e86d"},
		// ランダム入力（実バイナリのエミュレータと一致。報告書 §4.2）。
		{"random 1", "d50598bc", "d197736b6feae855"},
		{"random 2", "ff6e5f83", "44cc12a2e36638e3"},
		// 端の値。0 と 0xff は同じ出力になる（ニブル混合の性質）。
		// 両方とも Python 参照実装と実バイナリのエミュレータで確認済み。
		{"zero read", "00000000", "5ac6b317e20df849"},
		{"ff read", "ffffffff", "5ac6b317e20df849"},
	}
	for _, c := range cases {
		rb, err := hex.DecodeString(c.read)
		if err != nil {
			t.Fatalf("%s: 読み値の hex がおかしい: %v", c.name, err)
		}
		var r [4]byte
		copy(r[:], rb)
		want, err := hex.DecodeString(c.want)
		if err != nil {
			t.Fatalf("%s: 期待値の hex がおかしい: %v", c.name, err)
		}
		if got := Payload(r); !bytes.Equal(got[:], want) {
			t.Errorf("%s: read %s は %s のはずが % x", c.name, c.read, c.want, got)
		}
	}
}

func TestK(t *testing.T) {
	// 固定定数は報告書 §3 の値（mtvManager.exe に即値でハードコード）。
	want := [8]byte{0xb3, 0x17, 0x5a, 0xc6, 0x0d, 0xe2, 0x49, 0xf8}
	if K != want {
		t.Fatalf("K は % x のはずが % x", want, K)
	}
}
