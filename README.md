# naya

**Define your tools. Expose them as APIs.**

A lightweight, contract-first tool gateway for humans and AI agents.

naya（納屋）は、既存のHTTP APIやCLIツールを、宣言的に定義されたAPIとして公開する軽量なゲートウェイである。

## Motivation

AIエージェントが実世界のシステムを調査・操作するためには、さまざまな外部ツールへのアクセスが必要になる。

しかし、エージェントに直接CLIや認証情報を渡す方式には、以下の課題がある。

- 実行内容がエージェントの判断に依存する
- 入出力の形式が統一されない
- どの認証情報に依存しているかが見えにくい
- 実行可能な操作の範囲を制御しにくい
- 実行結果の解釈が曖昧になる

nayaは、ツールの実行とエージェントの意思決定を分離する。

## Design principles

- **Contract-first** — 入出力の形、失敗の区別、実行範囲を設定で宣言し、実行時に強制する。
- **Declarative** — ツールの定義をYAMLで管理する。
- **Deterministic execution** — 実行手順は設定で固定され、LLMに依存しない。
- **Explicit boundaries** — 入力、実行範囲、出力を明示的に制約する。
- **Secret non-disclosure** — 管理対象の認証情報を、応答、ログ、API定義に載せない。
- **Explicit credentials** — 既存のクレデンシャルに依存する場合は、設定に明示する。
- **Local-first** — ローカル環境での利用を基本とする。
- **Small footprint** — Goによる単一バイナリとして動作する。

## Architecture

```text
Human / AI Agent
       |
       | HTTP / OpenAPI
       v
      naya
       |
       +-- Operation resolution
       +-- Input validation
       +-- Credentials
       +-- Execution
       |     +-- HTTP executor
       |     +-- CLI executor
       +-- Response extraction
       +-- Output validation
       |
       v
 Structured response
```

## Security model

初期の想定は、localhostで、AIエージェントと同じユーザーとして動かすことである。

この配置でのnayaは、操作を限定し結果を明確にする**ガードレール**であり、隔離の境界ではない。シェルを使えるエージェントは、nayaを通さずに `aws` を実行したり、`~/.aws` を読んだりできる。分離が必要な場合は、nayaを別のユーザーかコンテナで動かす。

認証は2種類あり、互いに独立している。

- `server.auth` — 利用者からnayaへの認証。localhostでは `none` を選べる。
- `credentials` — nayaから外部APIやAWSなどへの認証。`server.auth: none` でも実行される。

詳細は [SPEC.md](SPEC.md) を参照。

## Use cases

- AWS CLIを利用したS3やDynamoDBのデータ取得
- SSH経由でのリモートデバイスの状態確認（リモートコマンドは固定する）
- Bearer認証を必要とする外部APIへのアクセス
- IoT機器の障害調査
- 読み取り専用の運用スクリプトのAPI化

## Usage

Go 1.27.5以降でビルドする。生成されるのは単一のバイナリである。

```bash
go build ./cmd/naya

./naya validate -c examples/naya.yaml              # 設定の構造だけを検査する
./naya validate -c examples/naya.yaml --check-env  # 環境変数とcommandの解決も検査する
./naya openapi -c examples/naya.yaml               # OpenAPI 3.1を標準出力に出す
./naya serve -c examples/naya.yaml [--debug]       # 全検査の後に起動する
```

`serve` と `--check-env` には、設定が参照する環境変数とコマンドが必要である。[設定例](examples/naya.yaml) では `DEVICE_API_TOKEN` とAWS CLI v2を使う。

```bash
export DEVICE_API_TOKEN=...
./naya serve -c examples/naya.yaml

curl http://127.0.0.1:8080/openapi.json
curl http://127.0.0.1:8080/devices/dev-1
```

- 成功は200で、抽出結果をそのまま返す。失敗は `{"error": {"code": ..., "message": ..., "request_id": ...}}` の形で、2xx以外で返す。
- 起動時ログには、待ち受けアドレス（`address`）、`ambient` に依存する操作（`ambient_operations`）、CLI操作ごとに解決した `command` の絶対パス（`commands`）を示す。
- ログはJSON Linesでstderrに出力する。`--debug` では、失敗したCLIのstderrの先頭も記録する。`ambient` の認証情報は検出できないため、通常は使わない。
- 終了コードは、成功が0、設定や環境の誤りが1、使い方の誤りが2である。
- SIGTERMかSIGINTで受付を止め、10秒の猶予後に残りの実行を終了する。Windowsでは次節を参照。

MVPは読み取り専用の操作とGETのみに対応する。動作環境はLinuxとWindows（x64）で、macOSは開発用途に限る。

## Windows

Windows 11とWindows Server 2022以降のx64に対応する。

```powershell
go build ./cmd/naya     # naya.exe ができる

$env:DEVICE_API_TOKEN = "..."
.\naya.exe validate -c examples\naya.yaml --check-env
.\naya.exe serve -c examples\naya.yaml

# 別のPowerShellから
curl.exe http://127.0.0.1:8080/devices/dev-1
```

### 終了

- Ctrl+CかCtrl+Breakで受付を止め、10秒の猶予後に残りの実行を終了する。
- コンソールのウィンドウを閉じた場合も同じ手順を始めるが、Windowsが猶予の途中でnayaを打ち切ることがある。実行中の操作を完了させたい場合はCtrl+Cを使う。
- naya自身が強制終了された場合も、実行中のCLIとその子孫プロセスは終了する。

### `command`

- コマンド名か、`C:\...` のような絶対パスを書く。YAMLでは引用符なしか単一引用符で書く（二重引用符の中の `\` はエスケープになる）。
- 名前は `PATH` から探す。カレントディレクトリからは探さない。
- `.exe` と `.com` は拡張子を省ける。スクリプトは `tool.cmd` のように拡張子まで書く。

`naya validate` は、どのOSでも同じ結果になるように設定の構造だけを検査する。`command` の解決と、次の環境変数の規則は `--check-env` と `serve` で検査する。

### `credentials` と環境変数

どちらの場合も、プログラムの動作に必要な `SystemRoot`、`TEMP`、`ProgramFiles` などを渡す。一覧は [SPEC.md](SPEC.md) §7.4にある。

- `ambient` — さらに `HOME`、`USERPROFILE`、`HOMEDRIVE`、`HOMEPATH`、`APPDATA`、`LOCALAPPDATA`、`USERNAME`、`PATH` を渡す。
- `explicit` — `HOME`、`USERPROFILE`、`APPDATA`、`LOCALAPPDATA` を存在しないパスにし、`PATH` の既定値を `System32` とWindowsのディレクトリにする。

`env` では、`HOME`、`USERPROFILE`、`HOMEDRIVE`、`HOMEPATH`、`APPDATA`、`LOCALAPPDATA` を指定できない。名前の大文字と小文字は区別しないので、`Path` と `PATH` を両方書くと起動エラーになる。

### スクリプト

`.cmd` と `.bat` はシステムの `cmd.exe`、`.ps1` はWindows PowerShell 5.1で実行する。命令として解釈される文字を防ぐため、次の入力値は `pattern` が許していても400になる。この制約はOpenAPIにも現れる。

| 拡張子 | 拒否する値 |
|---|---|
| `.cmd`、`.bat` | `"` `%` `!` `^` `&` `\|` `<` `>` を含む値、`\` で終わる値 |
| `.ps1` | `"` を含む値、`\` で終わる値、引数の先頭で `–` `—` `―` から始まる値 |

設定に書いた固定の引数にも同じ種類の制限があり、違反は起動エラーになる。バッチファイルでは、固定の引数とバッチファイルのパスに改行がある場合も起動エラーになる。

バッチファイルでは、引数を必ず `"%~1"` と書く。それ以外の書き方では、値が命令として解釈されないことを保証しない。`if %~1==x`、`for %%i in (%~1)`、条件が偽の `if` の括弧のブロックの中の `%~1`、`"%1"`（引用符が二重になる）では、許可される文字だけの値でも別の命令が実行されることを確認している。

```bat
@echo off
chcp 65001 >nul
tool.exe --id "%~1"
exit /b %ERRORLEVEL%
```

PowerShellでは、`-Id:{{id}}` のように名前と値をつなげず、`-Id` と `"{{id}}"` を別の引数にする。つなげた書き方は、値が空になりうる場合、後に続く引数の有無によらず起動エラーになる。値が空だと `-Id:` という名前だけが残り、後に引数があればそれが値として取り込まれ、最後の引数であれば引数そのものが失われるためである。

また、エラーで止まるようにし、呼び出したプログラムの終了コードを返す。何もしないと、途中で失敗しても終了コード0で終わり、成功とみなされることがある。

```powershell
param([string]$Id)
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false
tool.exe --id $Id
exit $LASTEXITCODE
```

- 引数をシステムのコードページに変換して受け取るプログラムでは、全角の `＂` や `－` などがASCIIの `"` や `-` に変わり、引数が分かれる可能性がある（未実測）。そのようなプログラムに渡す値は、`pattern` でASCIIに絞る。スクリプトを介さない場合も同じである。
- 出力はUTF-8に限る。他の文字コードは変換せず、失敗（`EXTRACTION_FAILED`）になる。
- PowerShellの実行ポリシーは変更しない。ポリシーが `.ps1` を禁止していれば `EXECUTION_FAILED` になる。
- PowerShell 5.1は、スクリプトから別のプログラムを呼ぶときに空文字の引数を落とす。
- PowerShell 7を使う場合は、`command: pwsh` とし、`args` に `-NoProfile`、`-File`、スクリプトのパスを書く。この場合、上の表の制約は自動では加わらず、`-Id:{{id}}` のようにつなげた引数も起動エラーにならない。値を `pattern` で絞り、`-名前:{{x}}` の形を避ける。
- 長すぎる引数（バッチファイルでは全体で約8000文字）は `EXECUTION_FAILED` になる。

## What naya does not guarantee

- エージェントがCLIや外部APIを直接使うことや、`~/.aws`（Windowsでは `%USERPROFILE%\.aws`）や環境変数を自分で読むことは防げない。
- 設定ファイルの改ざんは防げない。
- `server.auth: none` では、同じマシンの他のユーザーも操作を呼び出せる。共用マシンでは `bearer` を使う。
- 外部の応答は、スキーマを満たしても安全とは限らない。エージェントへの指示が含まれうる。
- 秘密の検出は、`secret_env` で読み込んだ値の原文だけが対象である。Base64化や分割などで変形された秘密と、`ambient` でCLIが自分で取得する認証情報は検出できない。
- `read_only: true` は管理者の宣言であり、nayaは真偽を検証しない。実際の権限はIAMなど外部側で絞る。
- スクリプトの中で引数がどう扱われるかは、nayaには検証できない。
- 抽出式の意味が正しいことは検証できない。
- 自分でプロセスグループを離れたプロセスやSSH先で動き続けるコマンドの終了、Linuxでnaya自身が強制終了された場合の後始末は保証しない。Windowsでは、タスクスケジューラ、サービス、WMIなどを通じて起動したプロセスの終了を保証しない。抽出処理のメモリ使用量も厳密には制限しない。

### 抽出式の既知の制限

抽出式は設定の一部として信頼する。次の2点は、抽出に使うgojqの内部で起こるため、nayaからは防げない。

- `sort` や巨大な数の乗算のような単独の計算は、途中で止められない。期限が来れば504を返すが、計算は終わるまで背後で続き、その間は並行枠を1つ使い続ける。
- 数百万段のネストを作り、それを `tojson` などで処理する式は、スタックを使い切ってnaya自体を終了させる。結果のネストが10000段を超えるだけなら `EXTRACTION_FAILED` になる。

### 数値と要求の既知の制限

- 整数は、抽出式で加減乗算や比較をしても桁を保つ。割り切れない除算と `floor` などの数学関数では倍精度に丸められる。小数は、そのまま通せば桁を保つが、計算や比較では倍精度に丸められる。
- 1000文字を超える数値、または指数の絶対値が400を超える数値を含む応答は、その値を抽出しない場合も `EXTRACTION_FAILED` になる。
- 応答を読まない接続は、最大10秒間、並行枠を1つ占有する。
- クエリの `+` は空白として扱う。`+` そのものは `%2B` と書く。

## Non-goals

- AIエージェントそのものの実装
- ワークフローエンジン
- 汎用リバースプロキシ
- 任意のシェルコマンドの実行
- 独自のプログラミング言語
- データベースによる状態管理
- GUIによる設定管理
- 外部プロセスの完全なサンドボックス化
- 同じユーザーで動くプロセスからの認証情報の隔離

MCPへの対応は将来的なアダプターとして検討するが、初期実装の必須要件とはしない。

## Project status

SPEC v0.2のMVPを実装済みである。Windowsでは、GitHub Actionsの `windows-latest`（Windows Server 2025）で全テストを実行している。Windows 11とWindows Server 2022では未確認である。設定例のAWS CLI操作は、AWS CLI v2.44.11とローカルの模擬サーバーで、一覧あり、0件、アクセス拒否の3通りを確認した（2026-12-31）。実際のAWSではまだ確認していない。

- [SPEC.md](SPEC.md) — 技術仕様
- [ACCEPTANCE.md](ACCEPTANCE.md) — 受け入れ条件
- [REVIEW.md](REVIEW.md) — v0.1に対する設計レビュー

## Name

Naya means a shed in Japanese — a small place to keep useful tools ready for use.