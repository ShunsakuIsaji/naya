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

Go 1.27.5以降が必要である。動作環境はLinuxとWindows（x64）で、macOSは開発用途に限る。公開できるのは読み取り専用の操作とGETだけである。

### 最初の呼び出し

最初の例は、ビルドに使った `go` コマンドをAPIにする。外部サービスも認証情報も使わず、どのOSでも同じ設定で動く。コマンドが2つ並ぶ箇所は、`./naya` の方がLinuxとmacOSのシェル、`.\naya.exe` の方がWindowsのPowerShellである。

1\. リポジトリのルートでビルドする。単一のバイナリができる。

macOSとWindows（x64）では、ビルドの代わりに[Releases](https://github.com/ShunsakuIsaji/naya/releases)のファイルを展開して使える。この例を動かすには、その場合も `go` が必要である。ファイルは `SHA256SUMS` で照合できる。署名していないため、初回はOSが起動を止めることがある。入手元とハッシュを確かめたうえで、macOSでは `xattr -d com.apple.quarantine ./naya`、Windowsでは `Unblock-File .\naya.exe` を実行する。

<!-- run: sh build -->
```bash
go build ./cmd/naya
```

<!-- run: powershell build -->
```powershell
go build ./cmd/naya     # naya.exe ができる
```

2\. 次の内容を、UTF-8で `hello.yaml` として保存する。

<!-- file: hello.yaml -->
```yaml
version: "1"

server:
  listen: "127.0.0.1:8080"
  auth: none

operations:
  - id: get_go_version
    description: Show the installed Go version
    route: {method: GET, path: /go/version}
    read_only: true
    timeout: 30s

    input:                      # 入力なし
      type: object
      additionalProperties: false
      properties: {}

    cli:
      command: go
      credentials: ambient      # goがホームディレクトリの設定を読むため
      args: [env, -json, GOVERSION, GOOS, GOARCH]

    response:
      format: json
      extract: "{version: .GOVERSION, os: .GOOS, arch: .GOARCH}"

    output:
      type: object
      required: [version, os, arch]
      additionalProperties: false
      properties:
        version: {type: string}
        os: {type: string}
        arch: {type: string}
```

3\. 設定を検査する。`validate` は設定の構造だけを見る。`--check-env` を付けると、環境変数があるかと `command` が見つかるかも調べる。

<!-- run: sh validate -->
```bash
./naya validate -c hello.yaml
./naya validate -c hello.yaml --check-env
```

<!-- run: powershell validate -->
```powershell
.\naya.exe validate -c hello.yaml
.\naya.exe validate -c hello.yaml --check-env
```

4\. 起動する。止めるまで動き続ける。

<!-- run: sh serve -->
```bash
./naya serve -c hello.yaml
```

<!-- run: powershell serve -->
```powershell
.\naya.exe serve -c hello.yaml
```

5\. 別のターミナルから呼び出す。`/openapi.json` は、エージェントに渡せるOpenAPI 3.1の定義である。

<!-- run: sh call -->
```bash
curl http://127.0.0.1:8080/go/version
curl http://127.0.0.1:8080/openapi.json
```

<!-- run: powershell call -->
```powershell
Invoke-RestMethod http://127.0.0.1:8080/go/version
Invoke-RestMethod http://127.0.0.1:8080/openapi.json | ConvertTo-Json -Depth 20
```

`curl` では `{"arch":"amd64","os":"linux","version":"go1.27.5"}` のような結果が返る。OpenAPIは、起動せずに `naya openapi -c hello.yaml` でも出力できる。

6\. 終了は、`serve` のターミナルでCtrl+Cを押す（LinuxではSIGTERM、WindowsではCtrl+Breakも使える）。新しい受付を止め、実行中の操作を最大10秒待つ。Windowsでコンソールのウィンドウを閉じると、その途中で打ち切られることがある。設定を変えたら起動し直す。

### CLIを公開する

入力を `{{name}}` で引数に渡し、JSON出力から必要な項目だけを返す例である。シェルは介さない。

<!-- file: cli.yaml -->
```yaml
version: "1"

server:
  listen: "127.0.0.1:8080"
  auth: none

operations:
  - id: get_go_package
    description: Describe a package of the Go standard library
    route: {method: GET, path: /go/package}
    read_only: true
    timeout: 30s

    input:
      type: object
      required: [name]          # すべての入力を必須にする
      additionalProperties: false
      properties:
        name:                   # パスにないので、クエリ ?name=... から取る
          type: string
          pattern: "^[a-z0-9]+(/[a-z0-9]+)*$"
          maxLength: 64

    cli:
      command: go
      credentials: ambient
      args: [list, "-json=ImportPath,Doc", "{{name}}"]

    response:
      format: json
      extract: "{package: .ImportPath, summary: .Doc}"

    output:
      type: object
      required: [package, summary]
      additionalProperties: false
      properties:
        package: {type: string}
        summary: {type: string}
```

<!-- run: sh serve-cli -->
```bash
./naya serve -c cli.yaml
```

<!-- run: sh call-cli -->
```bash
curl "http://127.0.0.1:8080/go/package?name=net/http"
```

<!-- run: powershell serve-cli -->
```powershell
.\naya.exe serve -c cli.yaml
```

<!-- run: powershell call-cli -->
```powershell
Invoke-RestMethod "http://127.0.0.1:8080/go/package?name=net/http"
```

`name=-h` は `pattern` に合わないので、`go` を実行せずに400を返す。

`pattern` を広げるときは、コマンドがその値をどう解釈するかを確かめる。この例で `.` を許すと、`./home/…` のような値で、`go list` がローカルのGoファイルを読むことがある（作業ディレクトリは `/`）。値が決まっているなら `enum` で列挙する。

`go` は `ambient` で動くので、起動ユーザーが `go env -w` で保存した設定も使う。

AWS CLIの例は [examples/naya.yaml](examples/naya.yaml) にある。

### HTTP APIを公開する

`https://api.example.com/devices/dev-1?view=summary` が `{"data": {"id": "dev-1", "status": "online", "owner": "..."}}` を返すとする。次の設定は、トークンを付けて呼び出し、`id` と `status` だけを返す。`base_url` は自分のAPIに置き換える。

<!-- file: http.yaml -->
```yaml
version: "1"

server:
  listen: "127.0.0.1:8080"
  auth: none

operations:
  - id: get_device
    description: Retrieve device information
    route: {method: GET, path: "/devices/{device_id}"}
    read_only: true
    timeout: 10s

    input:
      type: object
      required: [device_id]
      additionalProperties: false
      properties:
        device_id:
          type: string
          pattern: "^[a-zA-Z0-9_-]+$"
          maxLength: 64

    http:
      method: GET
      base_url: https://api.example.com
      path: /devices/{{device_id}}
      query: {view: summary}
      credentials:
        bearer: {secret_env: DEVICE_API_TOKEN}    # 値ではなく環境変数の名前

    response:
      format: json
      extract: ".data | {id, status}"

    output:
      type: object
      required: [id, status]
      additionalProperties: false
      properties:
        id: {type: string}
        status: {type: string}
```

<!-- run: sh serve-http -->
```bash
export DEVICE_API_TOKEN="replace-with-your-token"
./naya serve -c http.yaml
```

<!-- run: sh call-http -->
```bash
curl http://127.0.0.1:8080/devices/dev-1
```

<!-- run: powershell serve-http -->
```powershell
$env:DEVICE_API_TOKEN = "replace-with-your-token"
.\naya.exe serve -c http.yaml
```

<!-- run: powershell call-http -->
```powershell
Invoke-RestMethod http://127.0.0.1:8080/devices/dev-1
```

トークンをコマンドに直接書くと、シェルの履歴に残る。実際のトークンは、bashなら `read -rs DEVICE_API_TOKEN && export DEVICE_API_TOKEN` で入力するか、秘密管理ツールから環境変数に渡す。PowerShellなら `$env:DEVICE_API_TOKEN = [Net.NetworkCredential]::new('', (Read-Host -AsSecureString)).Password` で入力できる。

### 認証の選び方

`credentials` は、nayaから外部への認証である。操作ごとに必ず書く。

| 種類 | 値 | 選ぶとき |
|---|---|---|
| CLI | `ambient` | `aws` のように、起動ユーザーのログイン状態やホームの設定を使う。`secret_env` とは併用できない |
| CLI | `explicit` | 認証が不要か、必要な値を `env` ですべて渡す。ホームの設定に依存させない |
| HTTP | `none` | 認証のいらないAPI |
| HTTP | `bearer` | `Authorization: Bearer ...` で認証するAPI |
| HTTP | `header` | `X-API-Key` など独自のヘッダーで認証するAPI。`header: {name: X-API-Key, secret_env: NAME}` と書く |

`explicit` は隔離ではない。環境変数によらずに認証情報を読むプログラムは防げない。

どちらのCLIの設定でも、他の環境変数は自動では渡らない。必要なものは `env` に `{value: ...}`、`{from_env: NAME}`、`{secret_env: NAME}` で書く。

`server.auth` は逆向きで、利用者からnayaへの認証である。`none` は自分だけが使うマシンのlocalhostで選ぶ。共用マシンやlocalhost以外での待ち受けでは `auth: {bearer: {secret_env: NAYA_TOKEN}}` とし（トークンは16バイト以上）、利用者は `Authorization: Bearer ...` を付けて呼ぶ。

nayaの待ち受けはTLSに対応しない。localhost以外で待ち受けると、トークンと応答が平文で流れる。別のマシンから使うなら、nayaはlocalhostで待ち受けたまま、`ssh -L 8080:127.0.0.1:8080 ユーザー@ホスト` のようなSSHトンネルを使う。localhostでの待ち受けでは `Host` のポートも検査するので、手元のポートも同じ番号にする。

## Windowsのスクリプト

Windows 11とWindows Server 2022以降のx64に対応する。スクリプトの `command` は、`device.cmd` のように**拡張子まで**書く。YAMLのパスは引用符なしか単一引用符で書く（二重引用符の中の `\` はエスケープになる）。

> [!IMPORTANT]
> スクリプト、設定ファイル、`naya.exe` は、**自分と管理者だけが書き込めるフォルダー**に置く。書き換えられると、その内容がnayaのユーザーの権限で実行される。LinuxとmacOSでも同じである。

以下の例は `C:\naya` に置く。`C:\` の直下に作ったフォルダーには、既定では同じマシンの他の利用者も書き込めることがある。ファイルを置く前に、フォルダーを新しく作り、自分、管理者、SYSTEMだけに権限を絞る。

<!-- run: powershell protect -->
```powershell
New-Item -ItemType Directory C:\naya
icacls C:\naya /inheritance:r /grant:r "$(whoami):(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F" "*S-1-5-18:(OI)(CI)F"
icacls C:\naya
```

`*S-1-5-32-544` は管理者（`Administrators`）、`*S-1-5-18` は `SYSTEM` を表す。最後のコマンドの表示が、自分、`Administrators`、`SYSTEM` の3つだけであることを確かめる。`New-Item` が「既に存在する」で失敗したら、そのフォルダーが他の利用者の作ったものでないかを確かめ、別の名前で作り直す。

> [!WARNING]
> バッチファイルでは、引数を必ず **`"%~1"`** と書く（2番目は `"%~2"`）。`%~1`、`%1`、`"%1"` では、nayaが許可した値でも引数が分かれたり、**別の命令が実行されたり**する。nayaはこれを防げない。変数に入れる場合は `set "id=%~1"` とし、使うときも `"%id%"` と引用符で囲む。

良い例。`C:\naya\device.cmd` として保存する。

<!-- file: device.cmd -->
```bat
@echo off
chcp 65001 >nul
if "%~1"=="dev-0" exit /b 3
echo {"id":"%~1","status":"online"}
exit /b 0
```

悪い例。値が `1==1 calc` なら、比較ではなく `calc` の実行になる。

<!-- bad: device-bad.cmd -->
```bat
@echo off
rem BAD: do not use
if %~1==dev-0 exit /b 3
```

PowerShellの例。サービスの状態を返す。`C:\naya\service.ps1` として保存する。

<!-- file: service.ps1 -->
```powershell
param([string]$Name)
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false
$service = Get-Service -Name $Name
[ordered]@{ name = $service.Name; status = "$($service.Status)" } | ConvertTo-Json -Compress
exit 0
```

2つのスクリプトを公開する設定は次のとおり。`.bat` は `.cmd` と同じ扱いで、`.ps1` はWindows PowerShell 5.1で動く。

<!-- file: scripts.yaml -->
```yaml
version: "1"

server:
  listen: "127.0.0.1:8080"
  auth: none

operations:
  - id: get_device
    description: Show the status of a device
    route: {method: GET, path: "/devices/{id}"}
    read_only: true
    timeout: 10s
    input:
      type: object
      required: [id]
      additionalProperties: false
      properties:
        id: {type: string, pattern: "^[a-zA-Z0-9_-]+$", maxLength: 64}
    cli:
      command: C:\naya\device.cmd
      credentials: explicit
      args: ["{{id}}"]
    response: {format: json, extract: "{id, status}"}
    output:
      type: object
      required: [id, status]
      additionalProperties: false
      properties:
        id: {type: string}
        status: {type: string}

  - id: get_service
    description: Show the status of a Windows service
    route: {method: GET, path: "/services/{name}"}
    read_only: true
    timeout: 60s                # PowerShellは起動に時間がかかることがある
    input:
      type: object
      required: [name]
      additionalProperties: false
      properties:
        name: {type: string, pattern: "^[a-zA-Z0-9_]+$", maxLength: 64}
    cli:
      command: C:\naya\service.ps1
      credentials: explicit
      args: [-Name, "{{name}}"]
    response: {format: json, extract: "{name, status}"}
    output:
      type: object
      required: [name, status]
      additionalProperties: false
      properties:
        name: {type: string}
        status: {type: string}
```

起動する前に、Windows PowerShell 5.1の `Get-ExecutionPolicy` で実行ポリシーを確かめる。Windows 11の既定では `.ps1` の実行が禁止されている（`Restricted`）ことがあり、その場合 `get_service` は `EXECUTION_FAILED` になる。変え方は[下の規則](#スクリプトを書くときの規則)を参照。

<!-- run: powershell serve-scripts -->
```powershell
.\naya.exe serve -c scripts.yaml
```

<!-- run: powershell call-scripts -->
```powershell
Invoke-RestMethod http://127.0.0.1:8080/devices/dev-1
Invoke-RestMethod http://127.0.0.1:8080/services/EventLog
```

PowerShell 7で動かす場合は、`pwsh` を `command` にし、スクリプトは引数で渡す。

<details>
<summary>pwsh.yaml と実行例</summary>

<!-- file: pwsh.yaml -->
```yaml
version: "1"

server:
  listen: "127.0.0.1:8080"
  auth: none

operations:
  - id: get_service
    description: Show the status of a Windows service
    route: {method: GET, path: "/services/{name}"}
    read_only: true
    timeout: 60s
    input:
      type: object
      required: [name]
      additionalProperties: false
      properties:
        name: {type: string, pattern: "^[a-zA-Z0-9_]+$", maxLength: 64}
    cli:
      command: pwsh
      credentials: explicit
      args: [-NoProfile, -File, 'C:\naya\service.ps1', -Name, "{{name}}"]
    response: {format: json, extract: "{name, status}"}
    output:
      type: object
      required: [name, status]
      additionalProperties: false
      properties:
        name: {type: string}
        status: {type: string}
```

<!-- run: powershell serve-pwsh -->
```powershell
.\naya.exe serve -c pwsh.yaml
```

<!-- run: powershell call-pwsh -->
```powershell
Invoke-RestMethod http://127.0.0.1:8080/services/EventLog
```

</details>

### スクリプトを書くときの規則

- **終了コード** — 0だけが成功になる。別のプログラムを呼ぶ場合は、その直後に、バッチでは `exit /b %ERRORLEVEL%`、PowerShellでは `exit $LASTEXITCODE` と書く。`%ERRORLEVEL%` は括弧のブロックの中では古い値になるので、ブロックの外に書くか、`exit /b` だけにする。PowerShellでは `$ErrorActionPreference = 'Stop'` も書く。ないと、失敗しても0で終わることがある。
- **出力** — UTF-8に限る。例のように `chcp 65001` か `[Console]::OutputEncoding` で設定する。
- **JSON** — バッチは値をエスケープしない。例のように `pattern` で `"` や `\` を除くか、`format: text` を使う。PowerShellでは `ConvertTo-Json -Compress` を使う。
- **ファイルの文字コード** — Windows PowerShell 5.1は、BOMのないUTF-8をANSIとして読む。`.ps1` に日本語を書くなら、BOM付きUTF-8で保存する。
- **PowerShellの引数** — `-Name` と `"{{name}}"` を別の引数にする。`-Name:` は次の引数を値として取り込むので、固定の引数でも起動エラーになる。`-Name:{{name}}` も、値が空になりうる場合は同じである。
- **ワイルドカード** — `Get-Service -Name` など多くのコマンドレットは、値の `*` `?` `[` を展開する。例の `pattern` はこれらを除いている。
- **実行ポリシー** — nayaは変更も回避もしない。`Get-ExecutionPolicy -List` で確認し、変えるかどうかは組織の方針に従って自分で決める。禁止されていれば `EXECUTION_FAILED` になる。

次の入力値は、`pattern` が許していても400になる。この制約はOpenAPIにも現れる。

| 拡張子 | 拒否する値 |
|---|---|
| `.cmd`、`.bat` | `"` `%` `!` `^` `&` `\|` `<` `>` を含む値、`\` で終わる値 |
| `.ps1` | `"` を含む値、`\` で終わる値、引数の先頭で `–` `—` `―` から始まる値 |
| 共通（CLI全般） | 制御文字を含む値、引数の先頭で `-` から始まる値 |

設定に書く固定の引数にも似た制限があり、違反は起動エラーになる。**`pwsh` では `.ps1` の行の制約が自動では加わらず、`-Name:` や `-Name:{{name}}` も起動エラーにならない**ので、`pattern` で絞る。

### その他の注意

詳しくは [SPEC.md](SPEC.md) §7.4を参照。

- **環境変数** — `SystemRoot` や `TEMP` など動作に必要なものは常に渡す。`explicit` では `USERPROFILE` などを存在しないパスにし、`PATH` を `System32` とWindowsのディレクトリに絞る。
- **プログラムの検索** — `NoDefaultCurrentDirectoryInExePath=1` を常に渡すので、バッチファイルから名前だけで呼ぶプログラムを、`cmd.exe` が作業ディレクトリから自動で探すことはない。ただし、`PATH` に `.` などの相対パスがあれば、そこから探されうる。`PATH` には絶対パスだけを書くか、プログラムを絶対パスで呼ぶ。
- **コンソール** — 非表示の専用コンソールで動き、標準入力は閉じている。入力を待つスクリプトは使えない。
- **コードページ** — 引数をシステムのコードページで受け取るプログラムでは、全角の `＂` や `－` が `"` や `-` に変わり、引数が分かれることがある。`pattern` でASCIIに絞る。
- **空の引数** — PowerShell 5.1は、別のプログラムを呼ぶときに空文字の引数を落とす。
- **長さ** — バッチファイルでは、コマンドライン全体が8191文字を超えると `EXECUTION_FAILED` になる。

## Troubleshooting

失敗は2xx以外で、`{"error": {"code": ..., "message": ..., "request_id": ...}}` の形で返る。コードの全一覧は [SPEC.md](SPEC.md) §9にある。

| 症状 | 主な原因 | 直し方 |
|---|---|---|
| 起動エラー: `command` を解決できない | `PATH` にない。Windowsで拡張子がない | `--check-env` で確かめ、絶対パスか拡張子まで書く |
| 起動エラー: 環境変数がない | `secret_env` や `from_env` の変数が未設定。秘密が短すぎる | `serve` と同じターミナルで設定する。秘密は8バイト以上、`server.auth` のトークンは16バイト以上にする |
| 起動エラー: 待ち受けできない | ポートの競合。前の `serve` が動いたままのことが多い | 前の `serve` をCtrl+Cで止めるか、`listen` のポートを変える |
| 起動エラー: スキーマ、YAML | `maxLength` や `pattern` の不足、未定義の項目、引用符のない `10` など | 表示された位置を直す |
| 400 `INVALID_INPUT` | 入力の不足、`pattern` 違反、未定義のクエリ | `details` の `field` と `rule` を見る。`rule` が `not` なら、上の表などの禁止文字である |
| 401 `UNAUTHORIZED` | `server.auth` のトークンがないか違う | `Authorization: Bearer ...` を付ける |
| 403 `FORBIDDEN` | Webページからの呼び出し、`Host` の不一致（localhostで待ち受ける場合） | `curl` などから、`127.0.0.1` か `localhost` と待ち受けポートで直接呼ぶ |
| 502 `EXECUTION_FAILED` | 終了コードが0でない、起動できない、実行ポリシー | `details.exit_code` を見て、同じコマンドを手で実行する |
| 502 `EXTRACTION_FAILED` | 出力が空、JSONでない、UTF-8でない。抽出結果が1個でない | 実際の出力と `format`、`extract` を比べる |
| 502 `INVALID_OUTPUT` | 抽出結果が `output` に合わない。応答に秘密が含まれる | `output` の型と `required` を見直す |
| 502 `UPSTREAM_ERROR` | 外部APIが2xx以外を返した（リダイレクトを含む） | `details.upstream_status` を見る。401や403なら `credentials` を確かめる |
| 502 `UPSTREAM_UNREACHABLE` | DNS、接続、TLSの失敗 | `base_url` と通信経路を確かめる。プロキシの環境変数は使われない |
| 503 `OVERLOADED` | 同時実行数の上限 | 後で呼び直すか、`max_concurrency` を増やす |
| 504 `EXECUTION_TIMEOUT` | `timeout` の超過、入力待ち | 手で実行して時間を測り、`timeout`（最大5分）を延ばす |

ログはJSON Linesでstderrに出る。応答の `request_id`（`X-Request-Id` ヘッダーと同じ）で該当する行を探す。起動時のログには、待ち受けアドレスと、解決した `command` の絶対パスがある。

CLIの失敗の理由が分からないときは、`naya serve -c ... --debug` で起動すると、失敗したCLIのstderrの先頭もログに残る。`ambient` の認証情報がstderrに出てもnayaは検出できないので、調査のときだけ使い、ログを共有する前に中身を確かめる。

`naya` の終了コードは、成功が0、設定や環境の誤りが1、使い方の誤りが2である。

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