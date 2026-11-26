# rechz2w

GV-MVP/HZ2W（I-O DATA の地デジ・BS/CS 2 チューナー）の地上波の録画を試す、
低レベル確認用の開発用コマンド。Go（Linux 専用、cgo なし、pure Go）。
USB は Linux の usbfs を直接使う（libusb 依存なし）。

recgvmvp（GV-MVP/VZ 用の録画コマンド）の HZ2W 相当を目指したもので、
コマンドの位置づけも同じ：ふつうの録画ソフトではなく、
基板の起動・選局・ストリーム開始を 1 つずつ確かめるためのもの。

## 実機未検証の範囲

**このリポジトリのコードは、実機（GV-MVP/HZ2W）での動作確認がまだない。**
開発した VM にはチューナーが無く、`go test ./...` はモック USB での試験だけである。

| 機能 | 状態 |
|---|---|
| ファームウェア送信（cold → warm） | 実機未確認（手順は HZ2W の記録による） |
| 基板の起動（GPIO・GetCusInfo・ASIE5606 の版確認） | 実機未確認 |
| keepalive | 実機未確認 |
| カードの検出・ATR・T=1 | 実機未確認（手順は HZ2W の記録による） |
| 選局・ロック・C/N | 手順は HZ2W で実機確認済み（2026-11-27、27ch でロック）。このツールでの実行は未確認 |
| ストリーム開始（record） | **実験的機能。実機未検証。** TS が流れるかどうかは分からない |

`record` は、既知のシードを直接書く方式の試作である。
ドライバーの解除関数が作る本物のシードは、起動時の乱数から作られるため
ホスト側で再計算できない（NOTES.md 参照）。そのため、効くかどうかは実機で試すしかない。

## 使い方

```sh
# ビルド
go build ./...

# 機器の確認（cold ならファームウェアを送って warm にする）
./rechz2w probe --firmware /path/to/asv5211-firmware.bin

# 選局と C/N（27ch）
./rechz2w tune --channel 27 --firmware /path/to/asv5211-firmware.bin

# 録画の試作（10 秒、coax シード）
./rechz2w record --channel 27 --out /tmp/test.ts --firmware /path/to/asv5211-firmware.bin

# カード情報
./rechz2w card --firmware /path/to/asv5211-firmware.bin
```

warm の機器がすでにつながっている場合は、`--warm` でファームウェア送信を省略できる。
機器ファイルを直接指定するには `--device /dev/bus/usb/BBB/DDD` を使う。

### 共通のフラグ

| フラグ | 意味 |
|---|---|
| `--firmware FILE` | ファームウェアの場所（cold の機器に送る） |
| `--tuner 0\|1` | チューナー系統（既定 0。1 系統目は 0x30/0x4a、2 系統目は 0x34/0x4c） |
| `--warm` | ファームウェア送信を省略し、warm の機器をそのまま使う |
| `--device PATH` | warm の機器ファイルを直接指定する |

### tune

```
rechz2w tune --channel N | --freq-mhz F [--skip-demod-init] [--lock-timeout SEC]
```

- `--channel` は UHF の物理チャンネル（13〜62）。`--freq-mhz` は中心周波数（MHz）。
- `--skip-demod-init` は復調器初期化表を送らない。初期化表は recgvmvp の
  SMT-LJ100/101 用の表を写したもので、HZ2W の SMT-MJ110 にそのまま使えるかは未検証。
- ロックは 0x80 と 0xb0 を 250 ms 間隔でポーリングする（既定 30 秒）。

### record（実験的機能）

```
rechz2w record --channel N | --freq-mhz F --out FILE [--seed a|b] [--duration SEC] [--reg05 HEX] [--no-des] [--skip-demod-init]
```

- `--seed a`（既定）：coax のシード＋DES 鍵（確信度：中）。
- `--seed b`：全部 0 のシード＋ whitening・DES 鍵（確信度：低〜中）。
- `--reg05` はレジスタ 0x05 に書く値（16 進数、既定 `a0`。`80`・`20` も選べる）。
- `--no-des` は DES の復号をしない（生のまま出す）。
- `--duration` は受信する秒数（既定 10）。
- パケットが 0 個のときは、シードやレジスタ 0x05 を変えて試すこと。
  それでも流れない場合は、NOTES.md の未解決点（要求 0x06 の未特定など）を見ること。

出力は TS の 188 バイトパケットで、0x47 同期で区切り合わせをしている。
DES を外したあとの TS は、放送のスクランブル（ARIB STD-B25）がかかったままである。
復号には別途 B-CAS カードの処理が要る（このツールでは行わない）。

### card

```
rechz2w card
```

カードの電源を入れ、ATR、IFS 要求の応答、カード情報の問い合わせの応答を表示する。
1 系統目（0x4a）のみが B-CAS スロットにつながっているとみられる。

## ファームウェア

ファームウェア（`asv5211-firmware.bin`）は I-O DATA の著作物で、
このリポジトリには含まれない。`--firmware` で利用者指定のファイルを読むこと。

取り出しは、maimainoue の fwtool（`asv5211fw`）を参照のこと。
maimainoue/px4_drv の `docs/devices/hz2w.md` にも、ファームウェアの版と
起動アドレス（既知の版は 0x5583、古い版は 0x515f）の記録がある。

## 実機での確認手順

実機（GV-MVP/HZ2W）がある環境での確認の例（Docker VM を使う場合）：

1. チューナーをつないだ VM で、`/dev/bus/usb` が見えるコンテナを用意する。
2. ファームウェアを用意する（上記参照）。
3. `./rechz2w probe --firmware /path/to/asv5211-firmware.bin` を実行する。
   基板情報と ATR が表示されれば、起動とカードの読み出しが通ったことになる。
4. `./rechz2w tune --channel 27` で、ロックと C/N を確認する。
   （27ch は HZ2W でロックの再現が確認されているチャンネル。受信できる
   チャンネルに合わせて変えること。）
5. `./rechz2w record --channel 27 --out /tmp/test.ts` で、TS が流れるか確認する。
   パケットが 0 個のときは、`--seed b` や `--reg05 80` / `--reg05 20` を試す。
   流れた TS は、188 バイト・0x47 同期であることと、
   `ffprobe` などで中身が見えることを確認する。

USB の制御転送の記録を見るには、環境変数 `RECHZ2W_USB_TRACE=1` を付けて実行する
（標準エラーに、送った要求と答えの先頭 2 バイトを書く）。

## 開発

```sh
gofmt -l .
go vet ./...
go test ./...
```

実機なしで `go test ./...` が通るよう、USB トランスポートは
インターフェース化し、モック USB による試験を書いてある。

## ライセンスと出典

新規のコードは MIT（LICENSE 参照）。

流用した公開コードは、各ファイルの頭に著作権表示とライセンス条件を残してある。

- waya0125/recfriio（MIT）：`internal/usbfs`（usbfs の制御転送とバルク受信）、
  `internal/asv5211`（ベンダーリクエストの形）、`internal/stream/cipher.go`
  （DES の外し方、シード全部 0 のときの鍵の組）。
- waya0125/recgvmvp（MIT）：`internal/frontend`（選局 9 ステップ、周波数ワードの
  丸め式、ロック判定、C/N の換算式、復調器初期化表）、`internal/stream`
  （TS の区切り合わせの考え方）。
- Till0196/coax（Apache-2.0 OR GPL-2.0-or-later）：`internal/asv5211`
  （ガード付き読み書き、ガード表、生 I2C の形）、`internal/asv5211/firmware.go`
  （ファームウェアの送り分け）、`internal/stream`（coax シードと DES 鍵の組）。

手順と値の一次資料は、maimainoue/px4_drv の `docs/devices/hz2w.md` と、
I-O DATA の BDA ドライバーの静的解析（`~/workspace/hz2w-bda-analysis/UNLOCK_ANALYSIS.md`）
である。各ファイルのコメントに出典を書いてある。
