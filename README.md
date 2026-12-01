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
| 基板の起動（GPIO・GetCusInfo・ASIE5606 の版確認） | 成功（reg9=0x06）。2026-12-01：開くときに両系統の ASIE5606 をリセットするようにした（以前は選んだチューナーのカードだけ）。解除を先にする順序では、選んでいない側のカードへのシード書き込みが状態 0x00 で失敗したため |
| keepalive と閉じる手順 | 成功。機器は消えず、繰り返し open/close できた |
| カードの検出・ATR・T=1 | 成功（ATR 3b f0 12 00 ff 91 81 b1 7c 45 1f 03 99、IFS 要求・カード情報も成功） |
| 選局・ロック・C/N | 成功（修正後。受信できる ch で C/N 表示）。ただしロックが不安定で、同じチャンネルでも 3〜4 割で選局が効かない（0x80=af、0xb0=a0 のまま）。再試行すればロックする。電波か初期化のタイミングかは未切り分け |
| ストリーム開始（record） | **0 パケット。** シード a/b、reg05 a0/80/20、`--no-des` の 6 通りすべてで TS が 0 パケット。既知のシードを書くだけでは TS が出ない。計算シード（--seed calc）は実機未確認。2026-11-30 の mAgicTV 起動時 USB キャプチャの解析で、ストリーム開始はフィルタ経路（0x04→0x09→0x05×3→BULK→0x06）、解除シードはセッション不変の定数でホスト側で再計算できることが分かり、実装をそれに合わせた（`--seed c` / `--seed calc`、既定 input2/tgt39）。この新しい手順での実機確認はまだない |

C/N の 25.00 dB は、生値 0 のときの既定値で、実測ではない。

確認したのは 1 系統目（0x30 / 0x4a）だけ。2 系統目（0x34 / 0x4c）は未確認。

`record` は、既知のシードを直接書く方式の試作である。
解除シードは、起動時の乱数に依存しないセッション不変の定数で
（観測シード 1605a7aec9e69279baede5ec63bcc8e6、両チューナー同一）、
ホスト側で再計算できる（`--seed c` がそのままの値、`--seed calc` が計算）。
それでも TS が流れるかどうかは実機で試すしかない。

## 使い方

```sh
# ビルド（`go build ./...` はバイナリを置かないので、`-o` で指定する）
go build -o rechz2w ./cmd/rechz2w

# 機器の確認（cold ならファームウェアを送って warm にする）
./rechz2w probe --firmware /path/to/asv5211-firmware.bin

# 選局と C/N（27ch）
./rechz2w tune --channel 27 --firmware /path/to/asv5211-firmware.bin

# 録画の試作（10 秒、coax シード）
./rechz2w record --channel 27 --out /tmp/test.ts --firmware /path/to/asv5211-firmware.bin

# 観測シード（mAgicTV 起動時キャプチャで確かめた値）で録画を試す
./rechz2w record --channel 27 --out /tmp/test.ts --seed c --firmware /path/to/asv5211-firmware.bin

# 計算シードで録画を試す（--input2 / --tgt39 は省略できる。既定は 01..10 / 00000000000003ff）
./rechz2w record --channel 27 --out /tmp/test.ts --seed calc --firmware /path/to/asv5211-firmware.bin

# 解除シードの計算だけする（デバイスは要らない。既定値で観測シードと一致する）
./rechz2w seed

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
- 初期化の最後の 0x1c 書き込みは系統で違う（0x30 は 0x2a、0x34 は 0x3a）。
  mAgicTV 起動時の USB キャプチャの記録（0x30 は 122.575s、0x34 は 123.145s・
  125.242s）による。以前は両系統とも 0x2a を書いており、チューナー 1 がロック
  しない有力な原因だった。
- ロックは 0x80 と 0xb0 を 250 ms 間隔でポーリングする（既定 30 秒）。

### record（実験的機能）

```
rechz2w record --channel N | --freq-mhz F --out FILE [--seed a|b|c|calc] [--input2 HEX] [--tgt39 HEX|auto] [--trial-sec SEC] [--duration SEC] [--reg05 HEX] [--no-des] [--skip-demod-init] [--no-card-init]
```

- `--seed a`（既定）：coax のシード＋DES 鍵（確信度：中）。
- `--seed b`：全部 0 のシード＋ whitening・DES 鍵（確信度：低〜中）。
- `--seed c`：mAgicTV 起動時の USB キャプチャで観測されたシード
  （1605a7aec9e69279baede5ec63bcc8e6、両チューナー同一・セッション不変）。
  DES 鍵の導出は未確定のため、DES 復号なし（生のまま）で録画する。
- `--seed calc`：解除シードをホスト側で計算して試す。`--input2` と
  `--tgt39` は省略でき、既定はキャプチャで確かめた値
  （input2=01..10、tgt39=00000000000003ff）。
  `auto` ならデバイスの GetCusInfo から読む。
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
- `--no-card-init` はカードの初期化（電源投入・ATR・IFS 要求・カード情報）をしない（以前の挙動。カードの初期化が失敗するときの回避用）。
- `--duration` は受信する秒数（既定 10）。
- パケットが 0 個のときは、シードやレジスタ 0x05 を変えて試すこと。
  それでも流れない場合は、NOTES.md の未解決点を見ること。

record の順序は、mAgicTV 起動時の USB キャプチャの記録に合わせた
（MTV_START_CAPTURE_ANALYSIS.md §6・§7）：復調器の初期化→カードの初期化（電源投入・ATR・
IFS 要求・カード情報）→解除（設定 5B 呼び出し→設定 9B 呼び出し→シード書き込み→
reg 0x05=0xa0→チューナー直接 I2C の交換（読み＋10B 書き込み）→末尾の 9B
呼び出し。設定呼び出しは 1 系統目（0x4a）だけ、シード・reg 0x05・直接 I2C
は両チューナー分）→選局・ロック→バルク受信の開始（URB を投げておく）→
フィルタ経路（0x04 読み→0x09→約 150 ms 待機→0x05×3→BULK 読み→初回 BULK
のあとに 0x06）で始める。
カードの初期化は、ベンダーが解除より前にいつも行うカードの初期化
（ATR・IFS 要求・カード情報）に合わせたもの。record はこれまでカードの
リセットと版確認だけしかしておらず、T=1 のセッションが始まっていなかった。
ASIE5606 のストリーム変換は、カードのセッションが始まってからでないと
TS を出さない可能性がある。選んだチューナーのカードだけ電源を入れる
（`--no-card-init` で以前の挙動に戻せる）。カードのセッションは録画中も
開いたままにする（終わりの Close は基板の Close のベンダー手順にまかせる）。
ATR だけの電源投入は 2026-12-01 に実機で試したが 0 パケットのままだった
（チューナー0、ロックは取れた）ため、IFS 要求とカード情報まで入れた。
カードのセッション全体（ATR・IFS・カード情報）ありでの実機確認はまだない。
受信をフィルタ経路の前に始めるのは、機器がフィルタのリセット（0x09）の
ときに URB が待っているとストリームを流し始めるらしいためで、フィルタ経路の
あとで受信を始める順序では、ロックは取れても TS が 0 パケットだった。
受信の窓（--duration）は、フィルタ経路のあとから数える（受信の開始からではない）。
以前の選局→解除の順では、ロックは取れても TS が 0 パケットだったため、2026-12-01 にベンダーの順序
（解除が選局より前）に変えた。新しい順序でも実機では 0 パケットだった（チューナー0、ロックは取れた）。
そのためバルク受信をフィルタ経路の前に始める順序に変えたが、それでも 0 パケットだった
（URB の失敗 0 回・破棄 0 回で、機器が送ってこないことが分かった）。2026-12-01 にカードの
電源投入（ATR）も入れたが、実機ではやはり 0 パケットだった（チューナー0、ロックは取れた）。
そのため IFS 要求とカード情報まで入れた。カードのセッション全体ありでの実機確認はまだない。
パケットが 0 個のときは、バルク受信の統計（URB の失敗・破棄の数）を出す。
失敗が 0 回なら、URB の失敗ではなく機器が送ってこないことが分かる。
10B 書き込みは、直前の 4B 読み値と固定定数 K = b3 17 5a c6 0d e2 49 f8 から
計算する（mtvManager.exe FUN_00510920 の規則。TEN_BYTE_WRITE_ANALYSIS.md §3）。
選局（`frontend.Tune`）でも同じ交換を、電源 on の前に行う。
40B コマンドブロックの周期処理は、可変部 29B の生成規則が未確定のため
観測のみで、能動的な周期書き込みは行わない（NOTES.md 参照）。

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
rechz2w seed [--input2 HEX] [--tgt39 HEX|auto] [--row all|table1:1|table1:63|table2:1|table2:63]
```

BDA ドライバーの解除シードを、ホスト側で計算して表示する。
Python 試作（`~/workspace/hz2w-bda-analysis/seed-calc/hz2w_seed.py`）の
Go への移植で、出力は Python の `seed` と同じ形
（各候補の digest1/2/3、seed、f、g）。
`--row` の既定は all（4 候補すべて）。
`--tgt39 auto` のときだけデバイスを開く（GetCusInfo の 58 バイトから
target+0x3e39 を読む）。それ以外はデバイスにアクセスしない。

- `--input2`：32B 入力の後半 16B（32 hex 文字）。既定は `01..10`
  （mAgicTV 起動時の USB キャプチャで確かめた値）。
- `--tgt39`：target+0x3e39 の 8B（16 hex 文字）。既定は
  `00000000000003ff`（同キャプチャで確かめた値）。`auto` ならデバイスの
  GetCusInfo（要求 0x0c、58 バイト）のオフセット 0x31–0x38 から読む。

既定値で計算した table2:1 のシードは、キャプチャで観測されたシード
（1605a7aec9e69279baede5ec63bcc8e6）と一致する。
計算したシードが観測シードと一致した場合は、その旨を表示する。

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
   パケットが 0 個のときは、`--seed c` や `--seed calc`、`--reg05 80` / `--reg05 20` を試す。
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
