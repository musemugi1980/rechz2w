# rechz2w

I-O DATA の USB テレビチューナー GV-MVP/HZ2W を Linux で使う、地上波の録画コマンドです。
Go だけで書いた 1 つのバイナリで、cgo・libusb を使わず、Linux の `usbfs` で機器を直接操作します。

recgvmvp（GV-MVP/VZ・HZ 用の録画コマンド）の HZ2W 相当を目指したもので、位置づけは
`gvmvp-probe` / `gvmvp-tune` と同じ開発用コマンドです。ふつうの録画ソフトではなく、
基板の起動・選局・ストリーム開始を 1 つずつ確かめるためのものです。

## 対応機種

| 機種 | USB ID | 放送波 | B-CAS | 詳細・動作確認 |
|---|---|---|---|---|
| I-O DATA GV-MVP/HZ2W | `1738:5211`（cold）→ `04bb:0526`（warm） | 地デジ（2 チューナー） | 本体のスロット（カードは 1 枚、チューナー 0 側のみ） | 下の「実機確認の結果」 |

## 参考にしたプロジェクト

- recgvmvp（VZ・HZ 用の録画コマンド）: [waya0125/recgvmvp](https://github.com/waya0125/recgvmvp)
- recfriio（DES・MULTI2 の実装の出典）: [waya0125/recfriio](https://github.com/waya0125/recfriio)
- Windows（TVTest・EDCB）で使う BonDriver: [BonDriver_GVMVPHZ](https://github.com/waya0125/BonDriver_GVMVPHZ)
- HZ2W の一次資料: maimainoue/px4_drv の [docs/devices/hz2w.md](https://github.com/maimainoue/px4_drv/blob/main/docs/devices/hz2w.md)

## 必要なもの

- 純正ドライバーに入っているファームウェア `asv5211-firmware.bin`（電源を入れた直後の機器を使うとき）
  - ファームウェアはメーカーの著作物なので、このリポジトリには含めていません。
  - 取り出しは、maimainoue の fwtool（`asv5211fw`）を参照のこと。
- B-CAS カード（チューナー 0 のスロットに 1 枚。チューナー 1 のスロットにはカードがありません）

## ビルド

```bash
go build -o rechz2w ./cmd/rechz2w
go build -o ecmcheck ./cmd/ecmcheck
go test ./...
```

## 使い方

```text
rechz2w probe   [共通]
rechz2w tune    --channel N | --freq-mhz F | --freq-khz K [共通] [--skip-demod-init] [--lock-timeout SEC]
rechz2w record  --channel N | --freq-mhz F | --freq-khz K [共通] [--out FILE] [--seed a|b|c|calc] [--duration SEC] [--reg05 HEX] [--no-des] [--skip-demod-init] [--no-card-init] [--bulk-ep 81|82]
rechz2w card    [共通]
rechz2w seed    [--input2 HEX] [--tgt39 HEX|auto] [--row all|table1:1|table1:63|table2:1|table2:63] [共通]

共通のフラグ:
  --firmware FILE, --fw FILE   ファームウェア（asv5211-firmware.bin）の場所。cold の機器に送る
  --tuner 0|1                  チューナー系統（既定 0。0 は 0x30/0x4a、1 は 0x34/0x4c）
  --warm                       ファームウェア送信を省略し、warm の機器をそのまま使う
  --device PATH                warm の機器ファイル（/dev/bus/usb/BBB/DDD）。空なら自動で探す
  --debug                      USB の制御転送の記録を stderr に出す（RECHZ2W_USB_TRACE=1 と同じ）
```

各サブコマンドの `-h` で、そのコマンドのオプション一覧が出ます（recgvmvp と同じ形）。

### 実行例

```bash
# 機器の確認（cold ならファームウェアを送って warm にする）
./rechz2w probe --firmware /path/to/asv5211-firmware.bin

# 選局と C/N（27ch）
./rechz2w tune --channel 27 --firmware /path/to/asv5211-firmware.bin

# 録画（10 秒、チューナー 0、--seed b が動く組み合わせ）
./rechz2w record --channel 27 --out /tmp/test.ts --seed b --firmware /path/to/asv5211-firmware.bin

# チューナー 1 の録画（カードが無いので --no-card-init が要る）
./rechz2w record --channel 27 --tuner 1 --no-card-init --seed b --out /tmp/test1_t1.ts --firmware /path/to/asv5211-firmware.bin

# 解除シードの計算だけする（デバイスは要らない）
./rechz2w seed

# カード情報
./rechz2w card --firmware /path/to/asv5211-firmware.bin
```

warm の機器がすでにつながっている場合は、`--warm` でファームウェア送信を省略できます。

### tune

```
rechz2w tune --channel N | --freq-mhz F | --freq-khz K [--skip-demod-init] [--lock-timeout SEC]
```

- `--channel` は UHF の物理チャンネル（13〜62）。`--freq-mhz` は中心周波数（MHz）、`--freq-khz` は中心周波数（kHz）。どれか一つだけ指定する。
- `--skip-demod-init` は復調器初期化表を送りません。
- チューナー 1 の選局は、0x30 の復調器を先に初期化します（0x34 は 0x30 の初期化で
  作られる共有状態に依存するため。ベンダーの順序 0x30→0x34 と同じ）。
- ロックは 0x80 と 0xb0 を 250 ms 間隔でポーリングします（既定 30 秒）。

### record

```
rechz2w record --channel N | --freq-mhz F | --freq-khz K [--out FILE] [--seed a|b|c|calc] [--duration SEC] [--reg05 HEX] [--no-des] [--skip-demod-init] [--no-card-init] [--bulk-ep 81|82]
```

- `--seed b`（シード全部 0）が動く組み合わせです。`--seed a`（coax）、`--seed c`
  （観測シード）、`--seed calc`（計算シード）は、DES 鍵の導出が未確定のため
  DES 復号なし（生のまま）で録画します。
- `--seed calc` は、4 候補を table2:1、table1:1、table2:63、table1:63 の順に試し、
  各候補を `--trial-sec` 秒（既定 5 秒）だけ受信してパケット数を数えます。
  パケットが流れた候補があれば、その候補で `--duration` 秒の本番の録画に進みます。
- `--reg05` はレジスタ 0x05 に書く値（16 進数、既定 `a0`。`80`・`20` も選べます）。
- `--no-des` は DES の復号をしません（生のまま出します）。
- `--no-card-init` はカードの初期化（電源投入・ATR・IFS 要求・カード情報）をしません。
  チューナー 1 にはカードが無いので、チューナー 1 の録画にはこれが要ります。
- `--bulk-ep` は TS を受けるバルク IN エンドポイント（16 進数、81・82 のみ。
  既定はチューナーの BulkEndpoint()＝0x81 + チューナー番号）。
- `--out` は TS の書き出し先（既定 "-" = 標準出力。進捗表示は stderr へ出す）。
- `--duration` は受信する秒数（既定 10）。受信の窓は、ロック待ちのあとから数えます。
- 出力は TS の 188 バイトパケットです。復号は 2 層あります。USB 転送の DES は
  `--seed b` で外し（`StreamCipher`）、放送のスクランブル（ARIB STD-B25、MULTI2）は、
  INT で取ったシステム鍵と CW 交換で得た CW でホスト側で外します。
  どちらかが欠けると、その層のスクランブルがかかったまま出ます。
- 録画の順序や CW 交換・MULTI2 の詳細は、[NOTES.md](NOTES.md) を見てください。

### card

```
rechz2w card
```

カードの電源を入れ、ATR、IFS 要求の応答、カード情報の問い合わせの応答を表示します。
1 系統目（0x4a）のみが B-CAS スロットにつながっているとみられます。

### seed

```
rechz2w seed [--input2 HEX] [--tgt39 HEX|auto] [--row all|table1:1|table1:63|table2:1|table2:63]
```

BDA ドライバーの解除シードを、ホスト側で計算して表示します。
`--input2` と `--tgt39` の既定値は、mAgicTV 起動時の USB キャプチャで確かめた値
（input2=01..10、tgt39=00000000000003ff）です。`--tgt39 auto` のときだけ
デバイスを開きます（GetCusInfo の 58 バイトから読む）。それ以外はデバイスに
アクセスしません。既定値で計算した table2:1 のシードは、キャプチャで観測された
シード（1605a7aec9e69279baede5ec63bcc8e6）と一致します。

## 実機確認の結果（2026-12-01）

実機（GV-MVP/HZ2W、Linux の Docker VM、B-CAS カード 1 枚挿入済み）で確認しました。
`go test ./...` は引き続きモック USB での試験です。

| 機能 | 状態 |
|---|---|
| ファームウェア送信（cold → warm） | 成功（0x5583 版） |
| 基板の起動（GPIO・GetCusInfo・ASIE5606 の版確認） | 成功（reg9=0x06）。開くときに両系統の ASIE5606 をリセットする |
| keepalive と閉じる手順 | 成功。機器は消えず、繰り返し open/close できる |
| カードの検出・ATR・T=1 | 成功（ATR 3b f0 12 00 ff 91 81 b1 7c 45 1f 03 99、IFS 要求・カード情報も成功） |
| 選局・ロック・C/N | 成功（両チューナー。ch27 で C/N 約 29 dB）。チューナー 1 は 0x30 の復調器を先に初期化する修正（461c973）でロックするようになった |
| 録画（チューナー 0、--seed b） | 成功。DES・ECM・CW・MULTI2 まで通り、メイン（MPEG-2 1440x1080）と 1seg（H.264 320x180）が復号できる。sc=0 |
| 録画（チューナー 1、--no-card-init、--seed b） | TS は流れる（約 108k パケット / 10 秒）。DES は外れ、ECM（PID 0x0901）も取れる。カードが無いのでメインは MULTI2 のまま。1seg は、最初の SPS から始めれば復号できる（下の「注意事項」参照） |
| 録画済み TS のオフライン復号 | b25 / libarib25 で可能（B-CAS カードを PC/SC リーダーに移す必要あり）。チューナー 1 のメインを見る経路 |

C/N の 25.00 dB は、生値 0 のときの既定値で、実測ではありません。

## 付属コマンド

| コマンド | 中身 |
|---|---|
| `cmd/rechz2w` | 録画・選局・カード・シードの開発用コマンド（この README のもの） |
| `cmd/ecmcheck` | 録画済みの TS ファイルを ECM の抽出器に流して、PAT→PMT→CA 記述子→ECM の鎖がどこまで進むか調べる診断コマンド（`go run ./cmd/ecmcheck /tmp/test.ts`） |

## 注意事項

- **止め方**: `SIGINT` / `SIGTERM`（Ctrl+C）で止めてください。`kill -9` などで止めると、
  閉じる手順が走らず、機器が USB から消えることがあります（その場合は USB の抜き差しで戻ります）。
- **B-CAS カードは 1 枚だけ**: チューナー 0 のスロット（0x4a）にしかありません。
  チューナー 1 の録画は `--no-card-init` が要り、メインは MULTI2 のまま出ます。
- **1seg の復号**: `--no-card-init` の録画は、書き出しのゲートが無いためファイルが
  ストリームの途中（NAL の真ん中）から始まります。ffmpeg で 1seg を復号するときは、
  最初の SPS（`00 00 01 67`）から始まるように切り詰めてください。
- **ファームウェアは著作物**: リポジトリには含めていません。`--firmware` / `--fw` で
  利用者指定のファイルを読んでください。

## 開発

```sh
gofmt -l .
go vet ./...
go test ./...
```

実機なしで `go test ./...` が通るよう、USB トランスポートは
インターフェース化し、モック USB による試験を書いてあります。

## ライセンスと出典

新規のコードは MIT（LICENSE 参照）。

流用した公開コードは、各ファイルの頭に著作権表示とライセンス条件を残してあります。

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
I-O DATA の BDA ドライバーの静的解析です。各ファイルのコメントに出典を書いてあります。
