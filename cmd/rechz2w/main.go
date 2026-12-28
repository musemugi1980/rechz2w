// Copyright (c) 2026 musemugi1980
// SPDX-License-Identifier: MIT
//
// rechz2w は GV-MVP/HZ2W の地上波の録画を試す、低レベル確認用の開発用コマンド。
// recgvmvp の cmd/gvmvp-probe / gvmvp-tune と同じ位置づけで、
// ふつうの録画ソフトではなく、基板の起動・選局・ストリーム開始を
// 1 つずつ確かめるためのものである。
//
// ストリーム開始（record）は 2026-12-01 に実機確認済み。
// チューナー 0（--seed b）は DES・ECM・CW・MULTI2 まで通り、映像・音声とも
// 復号できる。チューナー 1 は --no-card-init で TS が流れる（カードは
// 0x4a 側にしかないため、メインは MULTI2 のまま。1seg は出る）。

// Command rechz2w は GV-MVP/HZ2W の低レベル確認用の開発用コマンド。
package main

import (
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/musemugi1980/reccommon/usbfs"
	"rechz2w/internal/board"
	"rechz2w/internal/card"
	"rechz2w/internal/ecm"
	"rechz2w/internal/frontend"
	"rechz2w/internal/seed"
	"rechz2w/internal/stream"
)

const usage = `rechz2w — GV-MVP/HZ2W の地上波の録画を試す開発用コマンド

使い方:
  rechz2w probe   [共通]
  rechz2w tune    --channel N | --freq-mhz F [共通] [--skip-demod-init] [--lock-timeout SEC]
  rechz2w record  --channel N | --freq-mhz F --out FILE [共通] [--seed a|b|c|calc] [--duration SEC] [--reg05 HEX] [--no-des] [--skip-demod-init] [--no-card-init] [--bulk-ep 81|82]
  rechz2w card    [共通]
  rechz2w seed    [--input2 HEX] [--tgt39 HEX|auto] [--row all|table1:1|table1:63|table2:1|table2:63] [共通]

共通のフラグ:
  --firmware FILE, --fw FILE   ファームウェア（asv5211-firmware.bin）の場所。cold の機器に送る
  --tuner 0|1                  チューナー系統（既定 0。0 は 0x30/0x4a、1 は 0x34/0x4c）
  --warm                       ファームウェア送信を省略し、warm の機器をそのまま使う
  --device PATH                warm の機器ファイル（/dev/bus/usb/BBB/DDD）。空なら自動で探す
  --debug                      USB の制御転送の記録を stderr に出す（RECHZ2W_USB_TRACE=1 と同じ）

コマンド:
  probe   ファームウェア送信→基板の起動→基板情報→カード検出・ATR を表示する。
  tune    選局→ロック待ち→C/N を表示する。
  record  初期化→カード電源投入→解除→選局→フィルタ経路→ロック待ち→指定秒数受信→TS ファイルへ書き出す。
  card    カード情報の問い合わせと ATR を表示する。
  seed    解除シードをホスト側で計算して表示する（デバイスは --tgt39 auto のときだけ使う）。
          --input2 と --tgt39 の既定値は、mAgicTV 起動時の USB キャプチャで
          確かめられた値（01..10、00000000000003ff）である。
          既定値で計算した table2:1 のシードは、観測シード 1605a7ae… と一致する。

firmware は I-O DATA の著作物で、リポジトリには含まれない。
--firmware（--fw）で利用者指定のファイルを読むこと。
取り出しは maimainoue の fwtool（asv5211fw）を参照のこと。
`

// --input2 / --tgt39 の既定値（seed.DefaultInput2 / seed.DefaultTgt39 の 16 進表記）。
// mAgicTV 起動時の USB キャプチャで確かめられた値。
var (
	defaultInput2Hex = hex.EncodeToString(seed.DefaultInput2[:])
	defaultTgt39Hex  = hex.EncodeToString(seed.DefaultTgt39[:])
)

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
	case "seed":
		err = runSeed(os.Args[2:])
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
// recgvmvp と同じく、--firmware には --fw の短縮形があり、
// --debug は USB の制御転送の記録を stderr に出す（環境変数
// RECHZ2W_USB_TRACE=1 と同じ）。
type deviceFlags struct {
	firmware string
	fw       string // --firmware の短縮形
	tuner    int
	warm     bool
	device   string
	debug    bool
}

func addDeviceFlags(fs *flag.FlagSet, df *deviceFlags) {
	fs.StringVar(&df.firmware, "firmware", "", "ファームウェア（asv5211-firmware.bin）の場所。cold の機器に送る")
	fs.StringVar(&df.fw, "fw", "", "--firmware の短縮形")
	fs.IntVar(&df.tuner, "tuner", 0, "チューナー系統（0 か 1）")
	fs.BoolVar(&df.warm, "warm", false, "ファームウェア送信を省略し、warm の機器をそのまま使う")
	fs.StringVar(&df.device, "device", "", "warm の機器ファイル（/dev/bus/usb/BBB/DDD）。空なら自動で探す")
	fs.BoolVar(&df.debug, "debug", false, "USB の制御転送の記録を stderr に出す（RECHZ2W_USB_TRACE=1 と同じ）")
}

// openBoard は、共通の機器の開き方で Board を返す。
// cold の機器が見つかればファームウェアを送って warm を待ち、
// warm の機器を開いて基板を起動する。
func openBoard(df *deviceFlags) (*board.Board, *board.CustomerInfo, error) {
	tuner := board.Tuner(df.tuner)
	if tuner != 0 && tuner != 1 {
		return nil, nil, fmt.Errorf("--tuner は 0 か 1（%d）", df.tuner)
	}
	// --fw は --firmware の短縮形（recgvmvp と同じ）。
	firmware := df.firmware
	if firmware == "" {
		firmware = df.fw
	}
	path := df.device
	if !df.warm && path == "" {
		cold, err := usbfs.Find(board.ColdID)
		if err != nil {
			return nil, nil, err
		}
		if len(cold) > 0 {
			if firmware == "" {
				return nil, nil, fmt.Errorf("cold の機器（%s）が見つかった。--firmware でファームウェアを指定するか、--warm で warm の機器をそのまま使うこと", board.ColdID)
			}
			fmt.Fprintf(os.Stderr, "cold の機器 %s にファームウェアを送る…\n", cold[0])
			if err := board.UploadFirmware(cold[0], firmware); err != nil {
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
	// --debug は USB の制御転送の記録を stderr に出す（環境変数
	// RECHZ2W_USB_TRACE=1 と同じ。asv5211.New は環境変数だけを見るため、
	// フラグの場合はここで Trace を付ける）。
	if df.debug {
		b.Bridge().Trace = os.Stderr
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
	freqKHz int
}

func addFreqFlags(fs *flag.FlagSet, ff *freqFlags) {
	fs.IntVar(&ff.channel, "channel", 0, "UHF の物理チャンネル（13〜62）")
	fs.Float64Var(&ff.freqMHz, "freq-mhz", 0, "中心周波数（MHz）。--channel の代わりに指定する")
	fs.IntVar(&ff.freqKHz, "freq-khz", 0, "中心周波数（kHz）。--channel の代わりに指定する")
}

// freqHz は、--channel または --freq-mhz から周波数（Hz）を返す。
func (ff *freqFlags) freqHz() (uint32, error) {
	specified := 0
	for _, v := range []bool{ff.channel != 0, ff.freqMHz != 0, ff.freqKHz != 0} {
		if v {
			specified++
		}
	}
	if specified > 1 {
		return 0, fmt.Errorf("--channel / --freq-mhz / --freq-khz はどれか一つだけ")
	}
	if ff.freqKHz != 0 {
		return uint32(ff.freqKHz) * 1000, nil
	}
	if ff.channel != 0 {
		return frontend.UHFChannelHz(ff.channel)
	}
	if ff.freqMHz != 0 {
		if ff.freqMHz < 90 || ff.freqMHz > 774 {
			return 0, fmt.Errorf("--freq-mhz は 90〜774 MHz（%v MHz）", ff.freqMHz)
		}
		return uint32(ff.freqMHz * 1e6), nil
	}
	return 0, fmt.Errorf("--channel / --freq-mhz / --freq-khz のどれかを指定すること")
}

// parseHexFlag は 16 進文字列のフラグを nbytes バイトに変換する。
func parseHexFlag(s string, nbytes int, name string) ([]byte, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%s は 16 進文字列で指定すること", name)
	}
	if len(b) != nbytes {
		return nil, fmt.Errorf("%s は %d バイト（%d hex 文字）であること", name, nbytes, nbytes*2)
	}
	return b, nil
}

// tgt39FromInfo は GetCusInfo の 58 バイトから、target+0x3e39 の 8 バイト
// （オフセット 0x31–0x38）を取る。
func tgt39FromInfo(info *board.CustomerInfo) ([8]byte, error) {
	var out [8]byte
	if info == nil || len(info.Raw) < 0x39 {
		return out, fmt.Errorf("GetCusInfo の 58 バイトが読めていない")
	}
	copy(out[:], info.Raw[0x31:0x39])
	return out, nil
}

// ecmFeedWriter は、TS をファイルに書くと同時に ECM の抽出器に流す。
// 録画の受信ループは、そろった 188 バイトのパケットをここに書く。
// 抽出器は PAT→PMT→CA 記述子から ECM の PID を見つけ、最新の ECM を持つ。
// ready が nil でなければ、ready() が真になるまでファイルには書かない
// （抽出器には常に流す）。MULTI2 復号があるときは、最初の CW が取れる
// まで書き出さない。CW が無いパケットをファイルに入れると、
// スクランブルされたまま PES に混ざり、MPEG-2 のシーケンスヘッダや
// H.264 の SPS/PPS を壊して復号できなくなる。ready() は、有限の時間で
// 真になること（CW が来なくても書き出しを始める）。
// dropped は、書き出さなかったパケットの数。
type ecmFeedWriter struct {
	w   io.Writer
	ext *ecm.Extractor

	ready   func() bool
	dropped int
}

func (e *ecmFeedWriter) Write(p []byte) (int, error) {
	e.ext.Feed(p)
	if e.ready != nil && !e.ready() {
		e.dropped++
		return len(p), nil
	}
	return e.w.Write(p)
}

// feedPreToExtractor は、DrainWhile でためた pre チャンクを抽出器に先に流す。
// pre はロック待ちのあいだの TS（DES 暗号化されたまま）で、ECM（sc=0、
// DES 復号で読める）が入っている。これをしないと、CW 交換は
// CaptureStreamBuffered が始まってからでないと ECM を見られず、最初の
// ティック（最大 2 秒後）まで CW が無い。そのあいだのパケットは
// スクランブルされたまま PES に混ざり、MPEG-2 のシーケンスヘッダや
// H.264 の SPS/PPS を壊して復号できなくなる（2026-12-01 の実機で確認）。
// pre のチャンク自体はこのあと CaptureStreamBuffered がそのまま流すので、
// ここでは抽出器にだけ流し、ファイルには書かない。同じパケットを 2 回
// 流しても、抽出器は冪等（PAT・PMT は初回だけ記録し、ECM は変わった
// ときだけ更新する）なので害はない。cipher が nil（--seed calc など、
// DES 復号なし）のときは ECM が読めないので何もしない。
// 戻り値は、流したパケットの数と、ECM が見つかったかどうか。
// ただしロック待ちはごく短い（ロックは選局のあとにほぼ取れているため、
// WaitLock は初回のポーリングで返る）うえ、機器はロック後にやっと TS を
// 流し始める（初回 BULK は 51B）ため、pre には ECM が入っていないことが
// 多い（2026-12-01 18:36 の実機で確認）。その場合は、ECM は録画の開始後に
// ライブから見つけることになり、最初の CW まではファイルへの書き出しを
// 待つ（ecmFeedWriter の ready）。
func feedPreToExtractor(pre [][]byte, cipher *stream.StreamCipher, ext *ecm.Extractor) (packets int, ecmFound bool) {
	if cipher == nil {
		return 0, false
	}
	aligner := &stream.Aligner{}
	tmp := make([]byte, stream.PacketSize)
	for _, chunk := range pre {
		for _, p := range aligner.Feed(chunk) {
			cipher.DecryptPacket(tmp, p)
			ext.Feed(tmp)
			packets++
		}
	}
	_, ecmFound = ext.Latest()
	return packets, ecmFound
}

// startCWExchange は、録画中の ECM→CW の交換を別のゴルーチンで始める。
// cardObj が nil（--no-card-init）のときは何もしない（exchanger は nil）。
// N(S) は、直前に送った INT（90 30）が残したカウンタをそのまま使う。
// INT が成功すれば次は N(S)=1、却下・失敗すればカードの期待する N(S)
// （GetSystemKey が合わせたもの）になる。ここで SetNextNS(0) を呼ぶと、
// 成功した INT のあとで最初の ECM が N(S)=0 になって再送扱いになるため、
// 呼ばない。GetSystemKey を呼ばずにここを呼んではいけない。
// 最初の 1 回は同期的に交換する。呼び出し側は、DrainWhile でためた
// pre チャンクを抽出器に先に流してあるため、ECM があればここで CW が取れ、
// CaptureStreamBuffered の最初のパケットから MULTI2 復号ができる。
// 返す cancel を呼ぶと交換が止まる。呼び出し側は、録画のあとで cancel を
// 呼ぶこと（defer でもよい）。exchanger は、MULTI2 復号のための
// LatestCW の口として返す。
func startCWExchange(cardObj *card.Card, ext *ecm.Extractor) (*stream.CWExchanger, context.CancelFunc) {
	if cardObj == nil {
		return nil, func() {}
	}
	exchanger := stream.NewCWExchanger(cardObj, ext)
	exchanger.Log = os.Stderr
	exchanger.ExchangeNow()
	ctx, cancel := context.WithCancel(context.Background())
	go exchanger.Run(ctx)
	fmt.Fprintln(os.Stderr, "CW 交換を始めた（ECM→CW、0.2 秒ごとに確認）。")
	return exchanger, cancel
}

// initFrontend は、復調器の初期化だけをする（選局はまだしない）。
// ベンダーの順序では解除ラウンドが選局より前に来るため、
// record では init → 解除 → 選局の順にする。
// チューナー 1（0x34）のときは、ベンダー（mAgicTV）の順序に合わせて
// 0x30 の復調器も先に初期化する。ベンダーは 0x30（122.031s）→
// 0x34（123.000s）の順に両方初期化しており、0x34 が 0x30 の初期化で
// 整う共有の状態に依存している可能性がある。rechz2w はこれまで
// チューナー 1 のときに 0x34 しか初期化せず、ロックしなかった
// （0x80=0xaf、0xb0=0xa0 のまま）。
func initFrontend(b *board.Board, skipDemodInit bool) (*frontend.Frontend, error) {
	if b.Tuner().DemodAddr() == 0x34 {
		f0 := frontend.New(b.Bridge(), board.Tuner(0).DemodAddr())
		f0.SkipDemodInit = skipDemodInit
		f0.Log = os.Stderr
		fmt.Fprintln(os.Stderr, "0x30 の復調器も先に初期化する（チューナー 1 のため）。")
		if err := f0.Init(); err != nil {
			return nil, err
		}
	}
	f := frontend.New(b.Bridge(), b.Tuner().DemodAddr())
	f.SkipDemodInit = skipDemodInit
	f.Log = os.Stderr
	if err := f.Init(); err != nil {
		return nil, err
	}
	return f, nil
}

// tuneOnly は、選局だけをする（ロック待ちはしない）。
// ベンダーの順序では、選局のあとにフィルタ経路をやってからロックを待つため、
// record では tuneOnly と waitLockAndCNR を分けて呼ぶ。
// tune サブコマンドは tuneAndLock を使う（挙動は変わらない）。
func tuneOnly(f *frontend.Frontend, ff *freqFlags) error {
	hz, err := ff.freqHz()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%d Hz に選局する…\n", hz)
	return f.Tune(hz)
}

// waitLockAndCNR は、ロック待ちと C/N の表示をする。
func waitLockAndCNR(f *frontend.Frontend, lockTimeout time.Duration) (float64, error) {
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

// tuneAndLock は、選局とロック待ちと C/N の表示をする。
func tuneAndLock(f *frontend.Frontend, ff *freqFlags, lockTimeout time.Duration) (float64, error) {
	if err := tuneOnly(f, ff); err != nil {
		return 0, err
	}
	return waitLockAndCNR(f, lockTimeout)
}

// tuneFrontend は、復調器の初期化と選局とロック待ちをする。
func tuneFrontend(b *board.Board, ff *freqFlags, skipDemodInit bool, lockTimeout time.Duration) (float64, error) {
	f, err := initFrontend(b, skipDemodInit)
	if err != nil {
		return 0, err
	}
	return tuneAndLock(f, ff, lockTimeout)
}

func runProbe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	var df deviceFlags
	addDeviceFlags(fs, &df)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "使い方: rechz2w probe [共通]\n\nオプション:\n")
		fs.PrintDefaults()
	}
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
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "使い方: rechz2w tune --channel N | --freq-mhz F [共通] [--skip-demod-init] [--lock-timeout SEC]\n\nオプション:\n")
		fs.PrintDefaults()
	}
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
	out := fs.String("out", "-", "TS の書き出し先のファイル（\" -\" は標準出力）")
	seedName := fs.String("seed", "a", "シードの候補（a: coax シード、b: 全部 0、c: 観測シード、calc: 計算シード）")
	input2Hex := fs.String("input2", defaultInput2Hex, "32B 入力の後半 16B（32 hex 文字）。--seed calc のときだけ使う。既定は 01..10")
	tgt39Hex := fs.String("tgt39", defaultTgt39Hex, "target+0x3e39 の 8B（16 hex 文字）または auto（デバイスの GetCusInfo から読む）。--seed calc のときだけ使う。既定は 00000000000003ff")
	trialSec := fs.Int("trial-sec", 5, "--seed calc のとき、候補ごとに試す秒数")
	durationSec := fs.Int("duration", 10, "受信する秒数")
	reg05 := fs.String("reg05", "a0", "レジスタ 0x05 に書く値（16 進数、既定 a0。80・20 も選べる）")
	noDES := fs.Bool("no-des", false, "DES の復号をしない（生のまま出す）")
	skipDemodInit := fs.Bool("skip-demod-init", false, "復調器初期化表を送らない（HZ2W への適用は未検証のため）")
	noCardInit := fs.Bool("no-card-init", false, "カードの電源投入（ATR）をしない（以前の挙動。カードの電源投入が失敗するときの回避用）")
	bulkEpHex := fs.String("bulk-ep", "", "TS を受けるバルク IN エンドポイント（16 進数、81・82 のみ。既定はチューナーの BulkEndpoint()）")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "使い方: rechz2w record --channel N | --freq-mhz F --out FILE [共通] [--seed a|b|c|calc] [--duration SEC] [--reg05 HEX] [--no-des] [--skip-demod-init] [--no-card-init] [--bulk-ep 81|82]\n\nオプション:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return fmt.Errorf("--out を指定すること")
	}
	if *seedName != "a" && *seedName != "b" && *seedName != "c" && *seedName != "calc" {
		return fmt.Errorf("--seed は a、b、c、calc のどれか（%q）", *seedName)
	}
	calc := *seedName == "calc"
	if !calc && (*input2Hex != defaultInput2Hex || *tgt39Hex != defaultTgt39Hex) {
		return fmt.Errorf("--input2 / --tgt39 は --seed calc のときだけ指定できる")
	}
	if calc && *trialSec <= 0 {
		return fmt.Errorf("--trial-sec は 1 以上（%d）", *trialSec)
	}
	var reg05Val uint64
	if _, err := fmt.Sscanf(*reg05, "%x", &reg05Val); err != nil || reg05Val > 0xff {
		return fmt.Errorf("--reg05 は 16 進数の 1 バイト（%q）", *reg05)
	}
	// --bulk-ep は 81 か 82（16 進数）だけを受け付ける。0x の接頭辞はあってもなくてもよい。
	// 既定（空文字）はチューナーの BulkEndpoint()（0x81 + チューナー番号）。
	var bulkEpOverride uint8
	if *bulkEpHex != "" {
		s := strings.TrimPrefix(strings.TrimPrefix(*bulkEpHex, "0x"), "0X")
		b, err := parseHexFlag(s, 1, "--bulk-ep")
		if err != nil {
			return err
		}
		if b[0] != 0x81 && b[0] != 0x82 {
			return fmt.Errorf("--bulk-ep は 81 か 82（16 進数）であること（%q）", *bulkEpHex)
		}
		bulkEpOverride = b[0]
	}
	var calcInput2 [16]byte
	if calc {
		b, err := parseHexFlag(*input2Hex, 16, "--input2")
		if err != nil {
			return err
		}
		copy(calcInput2[:], b)
	}
	b, info, err := openBoard(&df)
	if err != nil {
		return err
	}
	defer b.Close()
	// ベンダーの順序（mAgicTV キャプチャ）：カードの電源投入（122s ごろ）→
	// 復調器の初期化（125s より前）→解除ラウンド（125s）→選局（174s）→
	// フィルタ経路（174.939s）→初回 BULK（175.097s）→ロック待ち
	// （175.097–177.976s）→本格的な流れ（177.976s）。
	// ロックが取れる前にフィルタ経路をやるのがベンダーの順序で、
	// 選局・ロックのあとにフィルタ経路をやる順序では、ロックは取れても
	// TS が 0 パケットだった（フィルタ表の読み出しが復調器のロック状態に
	// 依存する可能性があるため）。
	// 以前の選局→解除の順でも、ロックは取れても TS が 0 パケットだった。
	fe, err := initFrontend(b, *skipDemodInit)
	if err != nil {
		return err
	}
	// カードの電源投入（ATR）とセッションの確立（IFS 要求・カード情報）。
	// ベンダーはいつもカードの初期化（ATR・IFS 要求・カード情報）を
	// 解除ラウンドより前に行う。record はこれまでカードのリセットと版確認
	// だけしかしておらず、T=1 のセッションが始まっていなかった。
	// ASIE5606 のストリーム変換は、カードのセッションが始まってからでないと
	// TS を出さない可能性がある。ATR だけでは 2026-12-01 の実機で 0 パケット
	// だったので、IFS 要求とカード情報まで行う。
	// 選んだチューナーのカードだけ電源を入れる（録画する TS はその系統のもの）。
	// もう一方のカードはリセットだけのまま。両方のカードの電源投入が要るか
	// どうかは、選んだ系統だけでパケットが流れるかどうかを見て決める。
	// --no-card-init なら電源投入・IFS・カード情報をすべてせず、以前の挙動
	// （リセットと版確認だけ）にする。
	// なおここで c.Close() は呼ばない。カードのセッションは録画中も開いた
	// ままにしておく（ベンダーも視聴中は開いたまま。終わりの Close は
	// defer b.Close() のベンダー手順にまかせる）。
	// cardObj は録画中の CW 交換でも使うため、ブロックの外に出す。
	// --no-card-init なら nil のまま（CW 交換もしない）。
	var cardObj *card.Card
	if !*noCardInit {
		c := card.New(b.Bridge(), b.Tuner().CardAddr(), b.Tuner().ResetMask())
		c.Log = os.Stderr
		atr, err := c.PowerOn()
		if err != nil {
			return fmt.Errorf("カードの電源投入: %w", err)
		}
		fmt.Fprintf(os.Stderr, "ATR: % x\n", atr)
		resp, err := c.IFSRequest()
		if err != nil {
			return fmt.Errorf("IFS 要求: %w", err)
		}
		fmt.Fprintf(os.Stderr, "IFS 応答: % x\n", resp)
		info, err := c.CardInfo()
		if err != nil {
			return fmt.Errorf("カード情報の問い合わせ: %w", err)
		}
		fmt.Fprintf(os.Stderr, "カード情報の応答: % x\n", info)
		cardObj = c
	}
	starter := stream.NewStarter(b.Bridge(), b.Tuner().CardAddr())
	starter.Channel = uint8(b.Tuner().Channel())
	starter.Reg05 = byte(reg05Val)
	starter.SkipDES = *noDES
	starter.Log = os.Stderr
	// 解除ラウンドは両チューナー分行う（ベンダーの順序。1 系統目 0x4a、2 系統目 0x4c）。
	starter.CardAddrs = []byte{board.Tuner(0).CardAddr(), board.Tuner(1).CardAddr()}
	// 2026-12-01 に実機確認済み（チューナー 0 は --seed b で全層通り、映像も
	// 復号できる。チューナー 1 は --no-card-init で TS が流れる）。
	// TS を受けるバルク IN エンドポイント。既定はチューナーの
	// BulkEndpoint()（0x81 + チューナー番号）だが、チューナー 0 → 0x81 は
	// 未検証の仮定（ベンダーのキャプチャで確かめられているのは
	// チューナー 1 → 0x82 だけ）なので、--bulk-ep で上書きできる。
	bulkEp := b.Tuner().BulkEndpoint()
	if bulkEpOverride != 0 {
		bulkEp = bulkEpOverride
	}
	fmt.Fprintf(os.Stderr, "バルク IN エンドポイント: 0x%02x\n", bulkEp)
	if calc {
		return runRecordCalc(b, info, fe, &ff, starter, cardObj, calcInput2, *tgt39Hex, *trialSec, *durationSec, *out, bulkEp)
	}
	seed, err := stream.LookupSeed(*seedName)
	if err != nil {
		return err
	}
	// 解除ラウンド（選局の前に行う）。
	if err := starter.Unlock(seed); err != nil {
		return err
	}
	// 選局だけをする。ロック待ちはフィルタ経路のあと（ベンダーの順序）。
	if err := tuneOnly(fe, &ff); err != nil {
		return err
	}
	// バルク受信をフィルタ経路の前に始めておく（URB を投げておく）。
	// 機器は、フィルタのリセット（0x09）のときに URB が待っていると
	// ストリームを流し始めるらしい。フィルタ経路のあとで受信を始める
	// 順序では、ロックは取れても TS が 0 パケットだった。
	// 途中で失敗しても URB を止める（defer）。受信のあとで明示的に止めた
	// あとは、defer の Stop は何もしない。
	src := stream.DeviceStreamSource{Dev: b.Device()}
	bulk, err := src.StartStream(bulkEp, 8, 4096, 8)
	if err != nil {
		return fmt.Errorf("ストリームの開始: %w", err)
	}
	defer bulk.Stop()
	// フィルタ経路（選局のあと、ロック待ちの前）。
	if err := starter.FilterPathStart(); err != nil {
		return err
	}
	defer starter.Stop()
	// 要求 0x06 をフィルタ経路の直後に 1 回送る。ベンダーでは初回 BULK の
	// あとに送っているが、rechz2w は初回 BULK を受け取ったことがなく、
	// 初回チャンクのフックだけでは 0x06 が一度も送られなかった。
	// 失敗しても警告だけ出して録画を続ける。
	if err := starter.ConfirmStart(); err != nil {
		fmt.Fprintf(os.Stderr, "要求 0x06 に失敗（警告。録画は続ける）: %v\n", err)
	}
	var cipher *stream.StreamCipher
	if !*noDES && seed.HasDES() {
		c, err := stream.NewStreamCipher(seed.Whitening, seed.KeyHead, seed.KeyTail)
		if err != nil {
			return err
		}
		cipher = c
	} else if !seed.HasDES() {
		// 観測シード c は DES 鍵の導出が未確定のため、生のまま録画する。
		fmt.Fprintln(os.Stderr, "シード c は DES 鍵が未確定のため、DES 復号なし（生のまま）で録画する。")
	}
	var f *os.File
	if *out == "-" {
		f = os.Stdout
	} else {
		var err error
		f, err = os.Create(*out)
		if err != nil {
			return err
		}
		defer f.Close()
	}
	// ECM の抽出器。TS をファイルに書くと同時に、ECM の PID を見つけて
	// 最新の ECM を持つ。CW 交換の元になる。
	// Log を stderr につなぐ（つながないと、PAT→PMT→ECM の進み具合や
	// ECM の却下が見えず、CW 交換が走らない原因が分からない）。
	ext := ecm.New()
	ext.Log = os.Stderr
	outWriter := &ecmFeedWriter{w: f, ext: ext}
	// ロック待ち（フィルタ経路のあと）。待ちのあいだに届いたチャンクは
	// DrainWhile でためておく。ベンダーでは初回 BULK 51B がロック待ちの
	// あいだに届く。受信のチャンネルは 8 個しかためられず、読む人が
	// いなければあふれた分は捨てられるため、ロック待ちのあいだも読む人を
	// 置いておく。ためたチャンクは、受信の窓の最初に流す（捨てない）。
	pre, err := stream.DrainWhile(bulk, func() error {
		_, err := waitLockAndCNR(fe, 30*time.Second)
		return err
	})
	if err != nil {
		return err
	}
	// pre のチャンクを抽出器に先に流し、ECM を早めに見つける。
	// こうしないと、最初の CW が取れるまで（最大 2 秒）パケットが
	// スクランブルされたまま PES に混ざる。
	// ただし pre には ECM が入っていないことが多い（上の
	// feedPreToExtractor の注記を参照）。pre の大きさと ECM の有無を
	// ログに出し、次回の試行で確かめられるようにする。
	prePackets, preECM := feedPreToExtractor(pre, cipher, ext)
	preBytes := 0
	for _, c := range pre {
		preBytes += len(c)
	}
	preECMStr := "見つからなかった"
	if preECM {
		preECMStr = "見つかった"
	}
	fmt.Fprintf(os.Stderr, "ロック待ちのあいだの pre チャンク：%d 個、%d バイト、%d パケット。ECM は%s。\n", len(pre), preBytes, prePackets, preECMStr)
	// INT（90 30）でシステム鍵と CBC 初期値を取る。CW 交換のゴルーチンを
	// 始める前に送る。GetSystemKey は、カードの期待する N(S) で INT を送り、
	// カウンタを CW 交換の最初の ECM に合う値に残す（成功すれば N(S)=1、
	// 却下・失敗すればカードの期待する N(S)）。失敗しても警告だけで、
	// MULTI2 なしで録画を続ける。
	var sysKey *card.SystemKeyInfo
	if cardObj != nil {
		info, err := cardObj.GetSystemKey()
		if err != nil {
			fmt.Fprintf(os.Stderr, "INT（90 30）に失敗（警告。MULTI2 復号なしで録画する）: %v\n", err)
		} else {
			sysKey = &info
			fmt.Fprintf(os.Stderr, "INT: システム鍵と CBC 初期値を取った（カード ID %012x）。\n", info.CardID)
		}
	}
	// CW 交換（ECM→CW）は、録画のあいだ 0.2 秒ごとに ECM を確認し、変わったら交換する。
	// 別のゴルーチンで動き、録画を止めない。失敗しても警告だけで続ける。
	// 受信のあとで止める。
	exchanger, stopCWExchange := startCWExchange(cardObj, ext)
	defer stopCWExchange()
	// MULTI2 復号器（INT が取れて、CW 交換が動いているときだけ）。
	// CW はパケットごとに LatestCW から最新のものを取る。
	var m2 *stream.Multi2Decryptor
	if sysKey != nil && exchanger != nil {
		m2 = stream.NewMulti2Decryptor(sysKey.SystemKey[:], sysKey.InitCBC[:], exchanger.LatestCW)
		m2.Log = os.Stderr
		// 最初の CW が取れるまで、ファイルへの書き出しを待つ。
		// CW が無いパケットをファイルに入れると、スクランブルされた
		// まま PES に混ざって復号できなくなる。DES 復号が無いときは
		// ECM が読めず CW は来ないので、待たない（--seed c、--no-des）。
		// 5 秒たっても CW が来なければ、書き出しを始める
		// （CW 交換の故障で空のファイルにならないように）。
		if cipher != nil {
			deadline := time.Now().Add(5 * time.Second)
			outWriter.ready = func() bool {
				_, ok := exchanger.LatestCW()
				return ok || time.Now().After(deadline)
			}
		}
	}
	// 受信の窓（--duration）は、ロック待ちのあとから数える。
	// ロック待ちのあいだに届いたチャンク（pre）は、窓の最初に流す。
	packets, n, err := stream.CaptureStreamBuffered(bulk, pre, cipher, m2, time.Duration(*durationSec)*time.Second, outWriter, nil)
	bulk.Stop()
	stopCWExchange()
	if err != nil {
		return err
	}
	if outWriter.dropped > 0 {
		fmt.Fprintf(os.Stderr, "最初の CW が来る前の %d パケットは書き出さなかった（スクランブルされたままになるため）。\n", outWriter.dropped)
	}
	stats := bulk.Stats()
	fmt.Fprintf(os.Stderr, "受信：%d パケット、%d バイト → %s\n", packets, n, *out)
	if packets == 0 {
		fmt.Fprintln(os.Stderr, stats)
		fmt.Fprintln(os.Stderr, "パケットが 0 個だった。シード（--seed b/c）やレジスタ 0x05（--reg05 80/20）を変えて試すか、NOTES.md の未解決点を見ること。")
	}
	return nil
}

// runRecordCalc は --seed calc の録画をする。計算シードの 4 候補を
// TrySeeds で順に試し、パケットが流れた候補があれば、その候補で
// 本番の録画（--duration 秒）に進む。
// 計算シードに対する DES 鍵の導出関数（DTV_5606B2_KeyTransfer1/2）は
// どのコードにも無く、導出できないため、試行も本番も DES 復号なし
// （生パケットのまま）で録画する。
func runRecordCalc(b *board.Board, info *board.CustomerInfo, fe *frontend.Frontend, ff *freqFlags, starter *stream.Starter, cardObj *card.Card, input2 [16]byte, tgt39Flag string, trialSec, durationSec int, out string, bulkEp uint8) error {
	var tgt39 [8]byte
	if tgt39Flag == "" || tgt39Flag == "auto" {
		t, err := tgt39FromInfo(info)
		if err != nil {
			return fmt.Errorf("--tgt39 auto: %w", err)
		}
		tgt39 = t
		fmt.Fprintf(os.Stderr, "--tgt39 auto: GetCusInfo の 0x31–0x38 を使う（%x）。\n", tgt39)
	} else {
		tb, err := parseHexFlag(tgt39Flag, 8, "--tgt39")
		if err != nil {
			return err
		}
		copy(tgt39[:], tb)
	}
	cands, err := seed.Candidates(input2, tgt39, seed.TrialRowNames())
	if err != nil {
		return err
	}
	// ベンダーの解除関数と同じく、シードはガード付き書き込みだけで書く
	// （平文の 0 書きはしない）。
	var trialSeeds []stream.Seed
	for _, c := range cands {
		trialSeeds = append(trialSeeds, stream.Seed{
			Name:           "calc:" + c.Row,
			Seed:           c.Seed,
			PlainZeroFirst: false,
		})
	}
	fmt.Fprintln(os.Stderr, "計算シードの 4 候補を順に試す（table2:1、table1:1、table2:63、table1:63）。DES 復号なしでパケットの数だけ数える。")
	// 試行もベンダーの順序（解除→選局→フィルタ経路→ロック待ち）で行う。
	// 解除のあと・フィルタ経路の前に選局を、フィルタ経路のあとに
	// ロック待ちを挟む。
	tune := func() error {
		return tuneOnly(fe, ff)
	}
	waitLock := func() error {
		_, err := waitLockAndCNR(fe, 30*time.Second)
		return err
	}
	winner, results := stream.TrySeeds(starter, stream.DeviceStreamSource{Dev: b.Device()}, bulkEp, trialSeeds, time.Duration(trialSec)*time.Second, os.Stderr, tune, waitLock)
	if winner == nil {
		fmt.Fprintln(os.Stderr, "どの候補でもパケットが流れなかった。候補ごとの結果：")
		for _, r := range results {
			if r.Err != nil {
				fmt.Fprintf(os.Stderr, "  %s: 失敗（%v）\n", r.Row, r.Err)
			} else {
				fmt.Fprintf(os.Stderr, "  %s: %d パケット\n", r.Row, r.Packets)
			}
		}
		return nil
	}
	fmt.Fprintf(os.Stderr, "候補 %s でパケットが流れた。この候補で本番の録画をする（DES 復号なし）。\n", winner.Name)
	// 本番もベンダーの順序（解除→選局→フィルタ経路→ロック待ち）で始める。
	// バルク受信はフィルタ経路の前に始めておく（URB を投げておく）。
	// 機器は、フィルタのリセット（0x09）のときに URB が待っていると
	// ストリームを流し始めるらしい。
	if err := starter.Unlock(*winner); err != nil {
		return err
	}
	// 選局だけをする。ロック待ちはフィルタ経路のあと（ベンダーの順序）。
	if err := tuneOnly(fe, ff); err != nil {
		return err
	}
	src := stream.DeviceStreamSource{Dev: b.Device()}
	bulk, err := src.StartStream(bulkEp, 8, 4096, 8)
	if err != nil {
		return fmt.Errorf("ストリームの開始: %w", err)
	}
	defer bulk.Stop()
	// フィルタ経路（選局のあと、ロック待ちの前）。
	if err := starter.FilterPathStart(); err != nil {
		return err
	}
	defer starter.Stop()
	// 要求 0x06 をフィルタ経路の直後に 1 回送る。ベンダーでは初回 BULK の
	// あとに送っているが、rechz2w は初回 BULK を受け取ったことがなく、
	// 初回チャンクのフックだけでは 0x06 が一度も送られなかった。
	// 失敗しても警告だけ出して録画を続ける。
	if err := starter.ConfirmStart(); err != nil {
		fmt.Fprintf(os.Stderr, "要求 0x06 に失敗（警告。録画は続ける）: %v\n", err)
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	// ECM の抽出器。TS をファイルに書くと同時に、ECM の PID を見つけて
	// 最新の ECM を持つ。CW 交換の元になる。
	// Log を stderr につなぐ（つながないと、PAT→PMT→ECM の進み具合や
	// ECM の却下が見えず、CW 交換が走らない原因が分からない）。
	ext := ecm.New()
	ext.Log = os.Stderr
	outWriter := &ecmFeedWriter{w: f, ext: ext}
	// ロック待ち（フィルタ経路のあと）。待ちのあいだに届いたチャンクは
	// DrainWhile でためておく（ベンダーでは初回 BULK 51B がロック待ちの
	// あいだに届く）。
	pre, err := stream.DrainWhile(bulk, func() error {
		_, err := waitLockAndCNR(fe, 30*time.Second)
		return err
	})
	if err != nil {
		return err
	}
	// pre のチャンクを抽出器に先に流す。計算シードでは DES を外して
	// いないため、ECM は読めず何も起きない（feedPreToExtractor は
	// cipher が nil なら何もしない）。
	feedPreToExtractor(pre, nil, ext)
	// INT（90 30）でシステム鍵と CBC 初期値を取る。CW 交換のゴルーチンを
	// 始める前に送る。GetSystemKey は、カードの期待する N(S) で INT を送り、
	// カウンタを CW 交換の最初の ECM に合う値に残す（成功すれば N(S)=1、
	// 却下・失敗すればカードの期待する N(S)）。失敗しても警告だけで、
	// MULTI2 なしで録画を続ける。
	// 計算シードでは DES を外していないため、ECM が抽出できず CW も来ない
	// ことが多いが、配線は通常の録画と同じにする。
	var sysKey *card.SystemKeyInfo
	if cardObj != nil {
		info, err := cardObj.GetSystemKey()
		if err != nil {
			fmt.Fprintf(os.Stderr, "INT（90 30）に失敗（警告。MULTI2 復号なしで録画する）: %v\n", err)
		} else {
			sysKey = &info
			fmt.Fprintf(os.Stderr, "INT: システム鍵と CBC 初期値を取った（カード ID %012x）。\n", info.CardID)
		}
	}
	// CW 交換（ECM→CW）は、録画のあいだ 0.2 秒ごとに ECM を確認し、変わったら交換する。
	// 別のゴルーチンで動き、録画を止めない。失敗しても警告だけで続ける。
	// 受信のあとで止める。
	exchanger, stopCWExchange := startCWExchange(cardObj, ext)
	defer stopCWExchange()
	// MULTI2 復号器（INT が取れて、CW 交換が動いているときだけ）。
	var m2 *stream.Multi2Decryptor
	if sysKey != nil && exchanger != nil {
		m2 = stream.NewMulti2Decryptor(sysKey.SystemKey[:], sysKey.InitCBC[:], exchanger.LatestCW)
		m2.Log = os.Stderr
	}
	// 受信の窓（--duration）は、ロック待ちのあとから数える。
	// ロック待ちのあいだに届いたチャンク（pre）は、窓の最初に流す。
	packets, n, err := stream.CaptureStreamBuffered(bulk, pre, nil, m2, time.Duration(durationSec)*time.Second, outWriter, nil)
	bulk.Stop()
	stopCWExchange()
	if err != nil {
		return err
	}
	stats := bulk.Stats()
	fmt.Fprintf(os.Stderr, "受信：%d パケット、%d バイト → %s（候補 %s、DES なし）\n", packets, n, out, winner.Name)
	if packets == 0 {
		fmt.Fprintln(os.Stderr, stats)
		fmt.Fprintln(os.Stderr, "本番の録画ではパケットが 0 個だった。NOTES.md の未解決点を見ること。")
	}
	return nil
}

func runCard(args []string) error {
	fs := flag.NewFlagSet("card", flag.ExitOnError)
	var df deviceFlags
	addDeviceFlags(fs, &df)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "使い方: rechz2w card [共通]\n\nオプション:\n")
		fs.PrintDefaults()
	}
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

// runSeed は、解除シードをホスト側で計算して表示する。
// Python 試作（~/workspace/hz2w-bda-analysis/seed-calc/hz2w_seed.py）の
// `seed` と同じ出力。--tgt39 auto のときだけデバイスを開く
// （GetCusInfo の 58 バイトから target+0x3e39 を読む）。
func runSeed(args []string) error {
	fs := flag.NewFlagSet("seed", flag.ExitOnError)
	var df deviceFlags
	addDeviceFlags(fs, &df)
	input2Hex := fs.String("input2", defaultInput2Hex, "32B 入力の後半 16B（32 hex 文字）。既定は 01..10")
	tgt39Hex := fs.String("tgt39", defaultTgt39Hex, "target+0x3e39 の 8B（16 hex 文字）または auto（デバイスの GetCusInfo から読む）。既定は 00000000000003ff")
	row := fs.String("row", "all", "table1:1 / table1:63 / table2:1 / table2:63 / all（既定 all）")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "使い方: rechz2w seed [--input2 HEX] [--tgt39 HEX|auto] [--row all|table1:1|table1:63|table2:1|table2:63] [共通]\n\nオプション:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	input2b, err := parseHexFlag(*input2Hex, 16, "--input2")
	if err != nil {
		return err
	}
	var input2 [16]byte
	copy(input2[:], input2b)
	var tgt39 [8]byte
	if *tgt39Hex == "auto" {
		b, info, err := openBoard(&df)
		if err != nil {
			return err
		}
		defer b.Close()
		t, err := tgt39FromInfo(info)
		if err != nil {
			return fmt.Errorf("--tgt39 auto: %w", err)
		}
		tgt39 = t
		fmt.Fprintf(os.Stderr, "--tgt39 auto: GetCusInfo の 0x31–0x38 を使う（%x）。\n", tgt39)
	} else {
		tb, err := parseHexFlag(*tgt39Hex, 8, "--tgt39")
		if err != nil {
			return err
		}
		copy(tgt39[:], tb)
	}
	var rows []string
	if *row == "all" {
		rows = seed.RowNames()
	} else {
		rows = []string{*row}
	}
	cands, err := seed.Candidates(input2, tgt39, rows)
	if err != nil {
		return err
	}
	for _, c := range cands {
		fmt.Printf("[%s] d1in=%x\n", c.Row, c.D1Input)
		fmt.Printf("  digest1=%x\n", c.Digest1)
		fmt.Printf("  digest2=%x\n", c.Digest2)
		fmt.Printf("  digest3=%x\n", c.Digest3)
		fmt.Printf("  seed   =%x\n", c.Seed)
		fmt.Printf("  f      =%x  g=%x\n", c.F, c.G)
		// 観測シードとの照合。既定値（input2=01..10、tgt39=00000000000003ff）の
		// table2:1 は、キャプチャで観測されたシードと一致するはず。
		if c.Seed == seed.ObservedSeed {
			fmt.Printf("  ※ 観測シード（%x）と一致\n", seed.ObservedSeed)
		}
	}
	return nil
}
