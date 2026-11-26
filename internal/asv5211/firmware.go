// SPDX-License-Identifier: Apache-2.0 OR GPL-2.0-or-later
// Copyright (c) 2026 Till0196
// Copyright (c) 2026 musemugi1980
//
// このファイルは Till0196/coax の internal/coaxd/usb/bridge/asv5211/firmware.go
// （Apache-2.0 OR GPL-2.0-or-later）を HZ2W 用に写したものである。
// 変更点：HZ2W の主のファームウェア（SHA-256 39428b36…、起動アドレス 0x5583）を
// 既知の版として追加したこと。取り出しの道具は maimainoue/px4_drv の
// fwtool/asv5211fw を参照すること。

// Package asv5211 のこのファイルは、ASV5211 のファームウェアの読み取り・検証・送信を扱う。
package asv5211

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
)

const (
	// FirmwareFile は、ファイル名を指定しなかったときに探すファイル名。
	// coax との互換のため、同じ名前を使う。
	FirmwareFile = "asv5211-firmware.bin"

	// HZ2WFirmwareIndex は HZ2W の主のファームウェアの起動アドレス。
	// x86 のローダーで、ファームウェアの 8 バイト前に格納された 2 バイトの値から確認した
	// （maimainoue/px4_drv の docs/devices/hz2w.md）。
	HZ2WFirmwareIndex = 0x5583
	// UnusedFirmwareIndex は、どのローダーにも含まれるが送られない古い版の起動アドレス。
	UnusedFirmwareIndex = 0x515f
	// LinuxFirmwareIndex は PLEX の Linux ローダーの版の起動アドレス。
	LinuxFirmwareIndex = 0x5399
	// BDAFirmwareIndex は PLEX の Windows BDA ローダーの版の起動アドレス。
	BDAFirmwareIndex = 0x55d6
	// PBDAFirmwareIndex は PLEX の Windows PBDA ローダーの版の起動アドレス。
	PBDAFirmwareIndex = 0x55d8

	firmwareSize = 0x4000
)

// knownFirmware は、ファームウェアの SHA-256 から起動アドレスへの対応表。
// 起動アドレスはファームウェアの版で決まり、機種では決まらない。
var knownFirmware = map[string]struct {
	index       uint16
	description string
}{
	// HZ2W の主の版。I-O DATA の GV-MVP/HVX サポートソフト gvmvphvx419.exe 内の
	// IODATA_AS11Loader.sys（x86・x64 のどちらからも同じ版が取り出せる）。
	"39428b362d6be2284814d418e57ad86274749973eaf4c68d459c02b072488e41": {
		HZ2WFirmwareIndex, "I-O DATA GV-MVP/HZ2W 用ドライバー 1.12.04.19 (2012-04-19) の firmware",
	},
	// 古い版。送られない。Quixun と PLEX のローダーにも含まれる。
	"d134890df91427d405ad5619588e63e3220e21f972ede18a9701fec5686b4816": {
		UnusedFirmwareIndex, "古い版（送られない）",
	},
	// PLEX の Linux ローダーの版。
	"b45d510200a1690b3ca358d93de13f40e1d3567b663c17e773349ad96f597aa8": {
		LinuxFirmwareIndex, "PLEX の Linux ローダー (loader.ko) の firmware",
	},
	// PLEX の Windows BDA ローダーの版。
	"5db39facda140bdcb3a238dad10da5aac752a1ba3aaf17e2239f8d79a0ad6a2a": {
		BDAFirmwareIndex, "PLEX の Windows BDA ローダーが送る firmware",
	},
	// PLEX の Windows PBDA ローダーの版。
	"f4848c8c091634897f9829e50d2ff8e5dc28792c6b20cf095d38d40379518c7a": {
		PBDAFirmwareIndex, "PLEX の Windows PBDA ローダーが送る firmware",
	},
}

// firmwareHoles は、送信では送らない範囲。どのファームウェアでも 0 で埋まっており、
// ブート ROM へは送らない。この 2 か所が 0 になる位置を、ファームウェアの候補とする。
var firmwareHoles = [...]struct{ start, end int }{
	{0x0c00, 0x2000},
	{0x2400, 0x2800},
}

// Firmware は、構造の検査を通ったファームウェアと、その起動アドレス。
type Firmware struct {
	Image []byte
	Index uint16
	// Known は、Index が認識した版から決まったかどうか。
	// false のとき Index は 0 で、呼び出し側がアドレスを指定しなければならない。
	Known bool
	// Description は、認識した版の説明。空のこともある。
	Description string
	// Source は、読んだファイルの場所（診断用）。
	Source string
}

// Digest はファームウェアの SHA-256。
func (firmware Firmware) Digest() string {
	sum := sha256.Sum256(firmware.Image)
	return hex.EncodeToString(sum[:])
}

// ReadFirmware は、復号済みの 0x4000 バイトのファームウェアをファイルから読む。
func ReadFirmware(path string) (Firmware, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return Firmware{}, fmt.Errorf("ASV5211 のファームウェア %s を読めない: %w", path, err)
	}
	return FirmwareFrom(content, path)
}

// FirmwareFrom は ReadFirmware の、メモリ上の内容に対する版。
func FirmwareFrom(content []byte, source string) (Firmware, error) {
	firmware := Firmware{Image: content, Source: source}
	if err := validateFirmware(firmware.Image, source); err != nil {
		return Firmware{}, err
	}
	if known, recognised := knownFirmware[firmware.Digest()]; recognised {
		firmware.Index, firmware.Known, firmware.Description = known.index, true, known.description
	}
	return firmware, nil
}

// validateFirmware は、ファームウェアらしくないファイルを弾く。
// 間違った 0x4000 バイトを送って違うアドレスで起動すると、USB の抜き差しが要る。
func validateFirmware(image []byte, path string) error {
	if len(image) != firmwareSize {
		return fmt.Errorf("ASV5211 のファームウェア %s は %#x バイト；%#x バイトが要る", path, len(image), firmwareSize)
	}
	for _, hole := range firmwareHoles {
		for offset := hole.start; offset < hole.end; offset++ {
			if image[offset] != 0 {
				return fmt.Errorf("ASV5211 のファームウェア %s は %#04x にデータがある；%#04x..%#04x の穴は送らないので、ファームウェアらしくない",
					path, offset, hole.start, hole.end)
			}
		}
	}
	return nil
}

type firmwareSegment struct {
	offset  uint16
	length  int
	request byte
}

var firmwareSegments = [...]firmwareSegment{
	{offset: 0x0000, length: 0x0c00, request: 0xab},
	{offset: 0x2000, length: 0x0400, request: 0xab},
	{offset: 0x2800, length: 0x1000, request: 0xab},
	{offset: 0x3800, length: 0x0800, request: 0xac},
}

// UploadFirmwareAt は、復号済みの 0x4000 バイトのファームウェアを、
// 起動アドレスとともに送る。0 で埋まった穴は送らない。
// 最後の要求でブリッジが起動し、ふつう cold の USB ID から
// 機器自身の ID へ再列挙する。
func UploadFirmwareAt(device Transport, firmware []byte, firmwareIndex uint16) error {
	if len(firmware) != firmwareSize {
		return fmt.Errorf("ASV5211 のファームウェアの大きさが %#x；%#x が要る", len(firmware), firmwareSize)
	}
	for _, segment := range firmwareSegments {
		start := int(segment.offset)
		data := firmware[start : start+segment.length]
		written, err := device.Control(requestTypeOut, segment.request, segment.offset, firmwareIndex, data, Timeout)
		if err != nil {
			return fmt.Errorf("ASV5211 のファームウェア（%#04x から）: %w", segment.offset, err)
		}
		if written != len(data) {
			return fmt.Errorf("ASV5211 のファームウェア（%#04x から）: %#x バイト書けた；%#x バイト欲しい", segment.offset, written, len(data))
		}
	}
	return nil
}
