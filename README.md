# rechz2w

GV-MVP/HZ2W（I-O DATA の地デジ・BS/CS 2 チューナー）の地上波の録画を試す、
低レベル確認用の開発用コマンド。Go（Linux 専用、cgo なし、pure Go）。
USB は Linux の usbfs を直接使う（libusb 依存なし）。

recgvmvp（GV-MVP/VZ 用の録画コマンド）の HZ2W 相当を目指したもので、
コマンドの位置づけも同じ：ふつうの録画ソフトではなく、
基板の起動・選局・ストリーム開始を 1 つずつ確かめるためのもの。

## 実機確認の結果（2026-11-27）

実機（GV-MVP/HZ2W、Linux の Docker VM、HZ2W 実機 1 台、B-CAS カード挿入済み）で
確認した。`go test ./...` は引き続きモック USB での試験である。

| 機能 | 状態 |
|---|---|
| ファームウェア送信（cold → warm） | 成功（0x5583 版） |
| 基板の起動（GPIO・GetCusInfo・ASIE5606 の版確認） | 成功（reg9=0x06） |
| keepalive と閉じる手順 | 成功。機器は消えず、繰り返し open/close できた |
| カードの検出・ATR・T=1 | 成功（ATR 3b f0 12 00 ff 91 81 b1 7c 45 1f 03 99、IFS 要求・カード情報も成功） |
| 選局・ロック・C/N | 成功（修正後。受信できる ch で C/N 表示）。ただしロックが不安定で、同じチャンネルでも 3〜4 割で選局が効かない（0x80=af、0xb0=a0 のまま）。再試行すればロックする。電波か初期化のタイミングかは未切り分け |
| ストリーム開始（record） | **0 パケット。** シード a/b、reg05 a0/80/20、`--no-des` の 6 通りすべてで TS が 0 パケット。既知のシードを書くだけでは TS が出ない。計算シード（--seed calc）は実機未確認 |

C/N の 25.00 dB は、生値 0 のときの既定値で、実測ではない。

確認したのは 1 系統目（0x30 / 0x4a）だけ。2 系統目（0x34 / 0x4c）は未確認。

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

# 計算シードで録画を試す（--input2 は下記の seed の説明を参照）
./rechz2w record --channel 27 --out /tmp/test.ts --seed calc --input2 <32 hex> --firmware /path/to/asv5211-firmware.bin

# 解除シードの計算だけする（デバイスは要らない）
./rechz2w seed --input2 <32 hex> --tgt39 <16 hex>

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
- `--skip-demod-init` は復調器初期化表を送らない。初期化表はベンダーの BDA ドライバーが
  open 時に書く値の記録（2026-11-24 の usbmon、DTH10-series-driver の mj10x.rs の表と
  同じ）による。実機確認済み（2026-11-27）。
- ロックは 0x80 と 0xb0 を 250 ms 間隔でポーリングする（既定 30 秒）。

### record（実験的機能）

```
rechz2w record --channel N | --freq-mhz F --out FILE [--seed a|b|calc] [--input2 HEX] [--tgt39 HEX|auto] [--trial-sec SEC] [--duration SEC] [--reg05 HEX] [--no-des] [--skip-demod-init]
```

- `--seed a`（既定）：coax のシード＋DES 鍵（確信度：中）。
- `--seed b`：全部 0 のシード＋ whitening・DES 鍵（確信度：低〜中）。
- `--seed calc`：解除シードをホスト側で計算して試す。`--input2`（必須）と
  `--tgt39`（省略時はデバイスの GetCusInfo から自動で読む）を指定する。
  4 候補を table2:1、table1:1、table2:63、table1:63 の順に試し、各候補は
  `--trial-sec` 秒（既定 5 秒）だけ受信してパケット数を数える。
  パケットが流れた候補があれば、その候補で `--duration` 秒の本番の録画に進む。
  どの候補でも 0 パケットなら、候補ごとのパケット数を表示して終わる。
  計算シードに対する DES 鍵の導出関数（DTV_5606B2_KeyTransfer1/2）は
  どのコードにも無く、導出できないため、試行も本番も DES 復号なし
  （生パケットのまま）で録画する。`--no-des` の指定は要らない。
  計算シードは実機未確認。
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

### seed

```
rechz2w seed --input2 HEX --tgt39 HEX|auto [--row all|table1:1|table1:63|table2:1|table2:63]
```

BDA ドライバーの解除シードを、ホスト側で計算して表示する。
Python 試作（`~/workspace/hz2w-bda-analysis/seed-calc/hz2w_seed.py`）の
Go への移植で、出力は Python の `seed` と同じ形
（各候補の digest1/2/3、seed、f、g）。
`--row` の既定は all（4 候補すべて）。
`--tgt39 auto` のときだけデバイスを開く（GetCusInfo の 58 バイトから
target+0x3e39 を読む）。それ以外はデバイスにアクセスしない。

- `--input2`：32B 入力の後半 16B（32 hex 文字）。
  確実な入手経路は、ベンダーアプリが実際に解除するときの USB キャプチャで、
  KSPROPERTY Set Id 9 に渡される 32 バイトの後半を読むこと。
  候補として、プロパティ Get Id 14 の出力 16 バイトがある
  （RANDOM_SEED_ANALYSIS.md §2.2。**未確認の推論**で、digest2 の入力として
  使う候補というだけで、確かめられていない）。
- `--tgt39`：target+0x3e39 の 8B（16 hex 文字）。`auto` ならデバイスの
  GetCusInfo（要求 0x0c、58 バイト）のオフセット 0x31–0x38 から読む。

計算したシードが本物かどうかは、USB キャプチャで得た観測シード
（ガード付き書き込み 0x1c で送られる 16 バイト）との比較でしか
確かめられない。まだ実機での検証はない。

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
