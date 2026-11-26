// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// rechz2w は GV-MVP/HZ2W の地上波の録画を試す、低レベル確認用の開発用コマンド。
// recgvmvp の cmd/gvmvp-probe / gvmvp-tune と同じ位置づけで、
// ふつうの録画ソフトではなく、基板の起動・選局・ストリーム開始を
// 1 つずつ確かめるためのものである。
//
// ストリーム開始（record）は実機未検証の実験的機能である。
// 選局・ロック・C/N までは HZ2W で実機確認済みだが、
// TS が流れるかどうかは、実機での確認がまだない。

// Command rechz2w は GV-MVP/HZ2W の低レベル確認用の開発用コマンド。
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"rechz2w/internal/board"
	"rechz2w/internal/card"
	"rechz2w/internal/frontend"
	"rechz2w/internal/stream"
	"rechz2w/internal/usbfs"
)

const usage = `rechz2w — GV-MVP/HZ2W の地上波の録画を試す開発用コマンド

使い方:
  rechz2w probe   [--firmware FILE] [--tuner 0|1] [--warm] [--device PATH]
  rechz2w tune    --channel N | --freq-mhz F [--firmware FILE] [--tuner 0|1] [--warm] [--device PATH] [--skip-demod-init] [--lock-timeout SEC]
  rechz2w record  --channel N | --freq-mhz F --out FILE [--firmware FILE] [--tuner 0|1] [--warm] [--device PATH] [--seed a|b] [--duration SEC] [--reg05 HEX] [--no-des] [--skip-demod-init]
  rechz2w card    [--firmware FILE] [--tuner 0|1] [--warm] [--device PATH]

コマンド:
  probe   ファームウェア送信→基板の起動→基板情報→カード検出・ATR を表示する。
  tune    選局→ロック待ち→C/N を表示する。
  record  選局→ストリーム開始→指定秒数受信→TS ファイルへ書き出す。
          ストリーム開始は実機未検証の実験的機能。
  card    カード情報の問い合わせと ATR を表示する。

firmware は I-O DATA の著作物で、リポジトリには含まれない。
--firmware で利用者指定のファイルを読むこと。
取り出しは maimainoue の fwtool（asv5211fw）を参照のこと。
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "probe":
		err = runProbe(os.Args[2:])
	case "tune":
		err = runTune(os.Args[2:])
	case "record":
		err = runRecord(os.Args[2:])
	case "card":
		err = runCard(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "知らないサブコマンド: %s\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "rechz2w: %v\n", err)
		os.Exit(1)
	}
}

// deviceFlags は、機器の開き方に共通のフラグ。
type deviceFlags struct {
	firmware string
	tuner    int
	warm     bool
	device   string
}

func addDeviceFlags(fs *flag.FlagSet, df *deviceFlags) {
	fs.StringVar(&df.firmware, "firmware", "", "ファームウェア（asv5211-firmware.bin）の場所。cold の機器に送る")
	fs.IntVar(&df.tuner, "tuner", 0, "チューナー系統（0 か 1）")
	fs.BoolVar(&df.warm, "warm", false, "ファームウェア送信を省略し、warm の機器をそのまま使う")
	fs.StringVar(&df.device, "device", "", "warm の機器ファイル（/dev/bus/usb/BBB/DDD）。空なら自動で探す")
}

// openBoard は、共通の機器の開き方で Board を返す。
// cold の機器が見つかればファームウェアを送って warm を待ち、
// warm の機器を開いて基板を起動する。
func openBoard(df *deviceFlags) (*board.Board, *board.CustomerInfo, error) {
	tuner := board.Tuner(df.tuner)
	if tuner != 0 && tuner != 1 {
		return nil, nil, fmt.Errorf("--tuner は 0 か 1（%d）", df.tuner)
	}
	path := df.device
	if !df.warm && path == "" {
		cold, err := usbfs.Find(board.ColdID)
		if err != nil {
			return nil, nil, err
		}
		if len(cold) > 0 {
			if df.firmware == "" {
				return nil, nil, fmt.Errorf("cold の機器（%s）が見つかった。--firmware でファームウェアを指定するか、--warm で warm の機器をそのまま使うこと", board.ColdID)
			}
			fmt.Fprintf(os.Stderr, "cold の機器 %s にファームウェアを送る…\n", cold[0])
			if err := board.UploadFirmware(cold[0], df.firmware); err != nil {
				return nil, nil, err
			}
			fmt.Fprintln(os.Stderr, "ファームウェアを送った。warm の機器が現れるのを待つ…")
			p, err := board.WaitWarm(15 * time.Second)
			if err != nil {
				return nil, nil, err
			}
			path = p
		}
	}
	if path == "" {
		warm, err := usbfs.Find(board.WarmID)
		if err != nil {
			return nil, nil, err
		}
		if len(warm) == 0 {
			return nil, nil, fmt.Errorf("warm の機器（%s）が見つからない。cold の機器に --firmware でファームウェアを送るか、機器をつないでからやり直すこと", board.WarmID)
		}
		path = warm[0]
	}
	b, err := board.OpenWarm(path, tuner)
	if err != nil {
		return nil, nil, err
	}
	info, err := b.Open()
	if err != nil {
		b.Close()
		return nil, nil, err
	}
	return b, info, nil
}

// freqFlags は、選局の周波数の指定に共通のフラグ。
type freqFlags struct {
	channel int
	freqMHz float64
}

func addFreqFlags(fs *flag.FlagSet, ff *freqFlags) {
	fs.IntVar(&ff.channel, "channel", 0, "UHF の物理チャンネル（13〜62）")
	fs.Float64Var(&ff.freqMHz, "freq-mhz", 0, "中心周波数（MHz）。--channel の代わりに指定する")
}

// freqHz は、--channel または --freq-mhz から周波数（Hz）を返す。
func (ff *freqFlags) freqHz() (uint32, error) {
	if ff.channel != 0 && ff.freqMHz != 0 {
		return 0, fmt.Errorf("--channel と --freq-mhz はどちらか一方だけ")
	}
	if ff.channel != 0 {
		return frontend.UHFChannelHz(ff.channel)
	}
	if ff.freqMHz != 0 {
		if ff.freqMHz < 90 || ff.freqMHz > 773 {
			return 0, fmt.Errorf("--freq-mhz は 90〜773 MHz（%v MHz）", ff.freqMHz)
		}
		return uint32(ff.freqMHz * 1e6), nil
	}
	return 0, fmt.Errorf("--channel または --freq-mhz を指定すること")
}

// tuneFrontend は、復調器の初期化と選局とロック待ちをする。
func tuneFrontend(b *board.Board, ff *freqFlags, skipDemodInit bool, lockTimeout time.Duration) (float64, error) {
	hz, err := ff.freqHz()
	if err != nil {
		return 0, err
	}
	f := frontend.New(b.Bridge(), b.Tuner().DemodAddr())
	f.SkipDemodInit = skipDemodInit
	f.Log = os.Stderr
	if err := f.Init(); err != nil {
		return 0, err
	}
	fmt.Fprintf(os.Stderr, "%d Hz に選局する…\n", hz)
	if err := f.Tune(hz); err != nil {
		return 0, err
	}
	r80, rb0, err := f.WaitLock(lockTimeout)
	if err != nil {
		return 0, err
	}
	fmt.Fprintf(os.Stderr, "ロックした（0x80=%#02x 0xb0=%#02x）。\n", r80, rb0)
	db, raw, err := f.CNR()
	if err != nil {
		return 0, err
	}
	fmt.Fprintf(os.Stderr, "C/N: %.2f dB（生値 %d）。\n", db, raw)
	return db, nil
}

func runProbe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	var df deviceFlags
	addDeviceFlags(fs, &df)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	b, info, err := openBoard(&df)
	if err != nil {
		return err
	}
	defer b.Close()
	fmt.Printf("基板: %s（USB %04x:%04x）\n", strings.TrimRight(info.BoardName, "\x00 "), info.VendorID, info.Product)
	c := card.New(b.Bridge(), b.Tuner().CardAddr(), b.Tuner().ResetMask())
	c.Log = os.Stderr
	present, err := c.Detect()
	if err != nil {
		return fmt.Errorf("カードの検出: %w", err)
	}
	fmt.Printf("カード: %v\n", map[bool]string{true: "あり", false: "なし"}[present])
	if !present {
		return nil
	}
	atr, err := c.PowerOn()
	if err != nil {
		return fmt.Errorf("カードの電源投入: %w", err)
	}
	fmt.Printf("ATR: % x\n", atr)
	return nil
}

func runTune(args []string) error {
	fs := flag.NewFlagSet("tune", flag.ExitOnError)
	var df deviceFlags
	addDeviceFlags(fs, &df)
	var ff freqFlags
	addFreqFlags(fs, &ff)
	skipDemodInit := fs.Bool("skip-demod-init", false, "復調器初期化表を送らない（HZ2W への適用は未検証のため）")
	lockTimeoutSec := fs.Int("lock-timeout", 30, "ロック待ちの秒数")
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	b, _, err := openBoard(&df)
	if err != nil {
		return err
	}
	defer b.Close()
	db, err := tuneFrontend(b, &ff, *skipDemodInit, time.Duration(*lockTimeoutSec)*time.Second)
	if err != nil {
		return err
	}
	fmt.Printf("C/N: %.2f dB\n", db)
	return nil
}

func runRecord(args []string) error {
	fs := flag.NewFlagSet("record", flag.ExitOnError)
	var df deviceFlags
	addDeviceFlags(fs, &df)
	var ff freqFlags
	addFreqFlags(fs, &ff)
	out := fs.String("out", "", "TS の書き出し先のファイル（必須）")
	seedName := fs.String("seed", "a", "シードの候補（a: coax シード、b: 全部 0）")
	durationSec := fs.Int("duration", 10, "受信する秒数")
	reg05 := fs.String("reg05", "a0", "レジスタ 0x05 に書く値（16 進数、既定 a0。80・20 も選べる）")
	noDES := fs.Bool("no-des", false, "DES の復号をしない（生のまま出す）")
	skipDemodInit := fs.Bool("skip-demod-init", false, "復調器初期化表を送らない（HZ2W への適用は未検証のため）")
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return fmt.Errorf("--out を指定すること")
	}
	var reg05Val uint64
	if _, err := fmt.Sscanf(*reg05, "%x", &reg05Val); err != nil || reg05Val > 0xff {
		return fmt.Errorf("--reg05 は 16 進数の 1 バイト（%q）", *reg05)
	}
	seed, err := stream.LookupSeed(*seedName)
	if err != nil {
		return err
	}
	b, _, err := openBoard(&df)
	if err != nil {
		return err
	}
	defer b.Close()
	if _, err := tuneFrontend(b, &ff, *skipDemodInit, 30*time.Second); err != nil {
		return err
	}
	starter := stream.NewStarter(b.Bridge(), b.Tuner().CardAddr())
	starter.Channel = uint8(b.Tuner().Channel())
	starter.Reg05 = byte(reg05Val)
	starter.SkipDES = *noDES
	starter.Log = os.Stderr
	fmt.Fprintln(os.Stderr, "注意：ストリーム開始は実機未検証の実験的機能。TS が流れないことがある。")
	if err := starter.Start(seed); err != nil {
		return err
	}
	defer starter.Stop()
	var cipher *stream.StreamCipher
	if !*noDES {
		c, err := stream.NewStreamCipher(seed.Whitening, seed.KeyHead, seed.KeyTail)
		if err != nil {
			return err
		}
		cipher = c
	}
	f, err := os.Create(*out)
	if err != nil {
		return err
	}
	defer f.Close()
	packets, n, err := stream.Capture(stream.DeviceStreamSource{Dev: b.Device()}, b.Tuner().BulkEndpoint(), cipher, time.Duration(*durationSec)*time.Second, f)
	if err != nil {
		return err
	}
	fmt.Printf("受信：%d パケット、%d バイト → %s\n", packets, n, *out)
	if packets == 0 {
		fmt.Fprintln(os.Stderr, "パケットが 0 個だった。シード（--seed b）やレジスタ 0x05（--reg05 80/20）を変えて試すか、NOTES.md の未解決点を見ること。")
	}
	return nil
}

func runCard(args []string) error {
	fs := flag.NewFlagSet("card", flag.ExitOnError)
	var df deviceFlags
	addDeviceFlags(fs, &df)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	b, _, err := openBoard(&df)
	if err != nil {
		return err
	}
	defer b.Close()
	c := card.New(b.Bridge(), b.Tuner().CardAddr(), b.Tuner().ResetMask())
	c.Log = os.Stderr
	atr, err := c.PowerOn()
	if err != nil {
		return fmt.Errorf("カードの電源投入: %w", err)
	}
	fmt.Printf("ATR: % x\n", atr)
	resp, err := c.IFSRequest()
	if err != nil {
		return fmt.Errorf("IFS 要求: %w", err)
	}
	fmt.Printf("IFS 応答: % x\n", resp)
	info, err := c.CardInfo()
	if err != nil {
		return fmt.Errorf("カード情報の問い合わせ: %w", err)
	}
	fmt.Printf("カード情報の応答: % x\n", info)
	if err := c.Close(); err != nil {
		return fmt.Errorf("カードを閉じる: %w", err)
	}
	return nil
}
