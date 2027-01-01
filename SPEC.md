# naya — Technical Specification

Status: Draft v0.2

設計判断の理由は [REVIEW.md](REVIEW.md) を参照。合否の判定は [ACCEPTANCE.md](ACCEPTANCE.md) による。

## 1. Overview

nayaは、管理者が定義した操作をHTTP APIとして公開する、ステートレスなツール実行ゲートウェイである。

API利用者は操作と入力値を指定できるが、実行方法そのものを変更することはできない。

### 1.1 MVPの前提

- localhostで、AIエージェントと**同じユーザー**として動かす。
- AWS CLIなどは、起動ユーザーの既存クレデンシャルを利用できる。その依存は設定に明示する。
- 読み取り専用の調査を対象とし、公開APIと外部へのHTTPリクエストは `GET` のみとする。

### 1.2 二種類の認証

| 用語 | 方向 | 設定 |
|---|---|---|
| **auth** | 利用者 → naya | `server.auth` |
| **credentials** | naya → 外部APIやCLIの接続先 | 操作ごとの `http.credentials` / `cli.credentials` |

両者は独立している。`server.auth: none` は、利用者がnayaを呼ぶときの認証を省くだけであり、外部への認証には影響しない。

## 2. Runtime

- Implementation language: Go
- Distribution: Single binary
- Configuration: YAML
- Supported OS: Linux、Windows（Windows 11とWindows Server 2022以降のx64）。macOSは開発用途。Windowsだけの規則は§7.4にまとめる
- Persistent database: None
- LLM dependency: None

## 3. Configuration

### 3.1 Example

```yaml
version: "1"

server:
  listen: "127.0.0.1:8080"
  auth: none                    # 利用者 → naya
  max_concurrency: 8

operations:
  - id: get_device
    description: Retrieve device information
    route:
      method: GET
      path: /devices/{device_id}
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
      credentials:              # naya → 外部API
        bearer: {secret_env: DEVICE_API_TOKEN}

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

  - id: list_device_logs
    description: List log objects for a device (first page only)
    route:
      method: GET
      path: /devices/{device_id}/logs
    read_only: true
    timeout: 15s

    input:
      type: object
      required: [device_id]
      additionalProperties: false
      properties:
        device_id:
          type: string
          pattern: "^[a-zA-Z0-9_-]+$"
          maxLength: 64

    cli:
      command: aws
      credentials: ambient      # 起動ユーザーの既存クレデンシャルに依存する
      args:
        - --profile
        - naya-readonly
        - s3api
        - list-objects-v2
        - --no-paginate
        - --bucket
        - example-device-logs
        - --prefix
        - "devices/{{device_id}}/"
        - --output
        - json
      env:
        AWS_REGION: {value: ap-northeast-1}

    response:
      format: json
      extract: |
        {items: (if .KeyCount == 0 then []
                 else (.Contents | map({Key, LastModified})) end),
         truncated: .IsTruncated}

    output:
      type: object
      required: [items, truncated]
      additionalProperties: false
      properties:
        truncated: {type: boolean}
        items:
          type: array
          items:
            type: object
            required: [Key, LastModified]
            additionalProperties: false
            properties:
              Key: {type: string}
              LastModified: {type: string}
```

この例はAWS CLI v2を想定する。v1は `AWS_REGION` を読まないため `AWS_DEFAULT_REGION` を使う。

### 3.2 Server

| 項目 | 必須 | 規則 |
|---|---|---|
| `listen` | いいえ | 既定値は `127.0.0.1:8080`。`ホスト:ポート` の形で、ホストはIPアドレス、`localhost`、空（全アドレス）のいずれか。ポート0は空きポートを使い、実際のアドレスを起動時ログに示す |
| `auth` | **はい** | `none` または `{bearer: {secret_env: NAME}}`。`none` はloopbackでの待ち受けに限る |
| `max_concurrency` | いいえ | 既定値は8。1以上 |

### 3.3 Operation

| 項目 | 必須 | 規則 |
|---|---|---|
| `id` | はい | `^[a-z][a-z0-9_]{0,63}$`。一意 |
| `description` | はい | OpenAPIに公開される。空白だけの値は起動エラー |
| `route` | はい | §5 |
| `read_only` | はい | `true` のみ。管理者の宣言であり、nayaは真偽を検証しない |
| `timeout` | はい | 正の期間。上限は5分 |
| `input` / `output` | はい | §4 |
| `http` / `cli` | どちらか一方 | §7 |
| `response` | はい | §8 |

### 3.4 YAMLの扱い

未定義の項目、重複キー、複数のYAML文書はエラーとする。未知の `version` は拒否する。

- アンカー、エイリアス、文字列以外のキーはエラーとする。`"null"` を型名として書くときは引用符で囲む。
- `operations` は1件以上とする。
- 文字列の項目に、YAMLが文字列以外と解釈する値（数値、真偽値、日付や日時、`null`、値の省略）を書くと起動エラーとする。`"10"` や `"2024-01-01"` のように引用符で囲む。`enum` と `const` でも、日付と日時は引用符で囲む。
- 引用符のない値の型と数値の読み方は、YAMLライブラリ `go.yaml.in/yaml/v3` の解釈に従う。範囲を超えるためにライブラリが文字列とみなす数値も、数値として扱う。
  - `0x1F` は16進、`0o17` と `010`（先頭が0で、8進として読める整数）は8進（`08` は10進の8）、`0b11` は2進の数値、`1_000` は1000と読む。`yes`、`no`、`on`、`off` は文字列とする。
  - 誤読を避けるため、数値はJSONと同じ10進の表記（`10`、`1.5`、`1e3`）で書くことを推奨する。64ビットを超える整数や倍精度を超える数値は、この表記でだけ桁を保って扱う。それ以外の表記では、64ビットを超える整数は丸められるか、起動エラーになる。
  - `maxLength`、`max_bytes`、`max_concurrency` のように整数を取る設定項目には、小数点も指数もない整数を書く。`10.0`、`1e3`、`08` は起動エラーとする。
- 環境変数名（`from_env` と `secret_env` を含む）は `^[a-zA-Z_][a-zA-Z0-9_]*$` に限る。
- ヘッダー名は英数字と `!` `#` `$` `%` `&` `'` `*` `+` `-` `.` `^` `_` `|` `~` に限り（バッククォートは使えない）、大文字と小文字を区別せずに重複を判定する。`http.query` の名前の文字は制限せず、送信時に符号化する。

## 4. Schemas

### 4.1 対応範囲

JSON Schema 2020-12の次の部分集合だけに対応する。**これ以外のキーワードは起動エラーとする。**

`type`, `properties`, `required`, `additionalProperties`, `items`, `enum`, `const`, `pattern`, `minLength`, `maxLength`, `minimum`, `maximum`, `minItems`, `maxItems`, `description`

- `type` は必須。null許容は `type: [string, "null"]` で表す。
- `object` には `additionalProperties` の明示（真偽値）を必須とする。
- `required` の名前は `properties` に存在しなければならない。
- `pattern` はGoの正規表現（RE2）で評価する。ECMA-262でも同じ意味になる構文を推奨する。
- `type` に当てはまらないキーワード（`integer` の `maxLength` など）、`required` の重複、空の `enum`、下限が上限を超える範囲は起動エラーとする。
- `minimum`、`maximum`、`enum`、`const` の数値にも、§8の数値の範囲を適用し、範囲外は起動エラーとする。引用符のない数値を文字列として扱ってはならない。
- `enum` と `const` の値がその項目の他の制約を満たすかは、入力の項目だけで検査し、満たさなければ起動エラーとする（§4.3）。出力では検査しない。

### 4.2 Input

- 最上位は `object` で、`additionalProperties: false` とする。最上位に `enum` と `const` は使えない。
- 項目の型は `string`、`integer`、`boolean` のみ。`integer` は64ビット符号付き整数とし、その範囲を外れる `enum` と `const` の値は起動エラーとする。
- 項目名は `^[a-zA-Z_][a-zA-Z0-9_]*$` とする。
- MVPでは**すべての項目を `required` に含める**。任意の入力は扱わない。
- どこからも参照されない項目は起動エラーとする。参照とは `{{name}}` での使用をいい、`route` のパス変数だけでは参照とみなさない。
- `string` には `enum` または `maxLength` を必須とする。
- CLIの引数またはURLパスに使う `string` には、さらに `enum`、または値全体を制約する `pattern` を必須とする。`pattern` は `^` で始まり `$` で終わり、最上位に `|` を含まないこと。

### 4.3 Effective schema

nayaは、値の展開位置に応じた次の制約を入力スキーマに加え、**実効スキーマ**を作る。

| 展開位置 | 加える制約 |
|---|---|
| すべての `string` | NULと制御文字を禁止 |
| CLI引数の先頭 | `string` は `-` で始まる値を禁止。`integer` は0以上 |
| URLパス | 空文字、`.`、`..`、`/` を含む値を禁止 |
| バッチファイルの引数（§7.4） | `string` は `"` `%` `!` `^` `&` `\|` `<` `>` を含む値と、`\` で終わる値を禁止 |
| PowerShellスクリプトの引数（§7.4） | `string` は `"` を含む値と、`\` で終わる値を禁止。引数の先頭では `–` `—` `―`（U+2013〜U+2015）で始まる値も禁止 |

制御文字はU+0000〜U+001FとU+007F〜U+009Fとする。引数の先頭のプレースホルダーが空文字になりうる場合は、直後のプレースホルダーも先頭とみなす。

- 入力検証とOpenAPI生成は、**同じ実効スキーマ**を使う。
- 実効スキーマに現れない検査によって入力を拒否してはならない。§5の文字列変換に関する規則だけは例外とし、OpenAPIの説明に記載する。
- `enum` の値がこの制約に反する場合は起動エラーとする。`const` の値と、この制約を加えた結果として下限が上限を超える範囲も同じとする。

## 5. Routes and input mapping

公開APIのパスとメソッドは、YAMLの `route` で定義する。

| 項目 | 規則 |
|---|---|
| メソッド | `GET` のみ。登録済みのパスと `/openapi.json` では、`HEAD` を含む他のメソッドは405。未登録のパスはメソッドによらず404 |
| 固定セグメント | 英数字と `.` `_` `~` `-` のみ。`.` と `..`、空のセグメントは起動エラー（`/` だけのパスと末尾の `/` を含む） |
| パス変数 | `{name}` はセグメント全体に限り、`input` の項目名と一致すること。同じ変数は1回だけ使える。値の不正なエンコードと不正なUTF-8は400 |
| 取得元 | パスに `{name}` がある項目はパス、残りはすべてクエリから取得する |
| `integer` | `0` または `-?[1-9][0-9]*`。64ビットを超える値は400 |
| `boolean` | `true` または `false` のみ |
| `string` | 変換しない。空文字は値として扱い、省略と区別する |
| クエリ | 未定義のキー、重複したキー、不正なエンコード、不正なUTF-8は400。パスから取得する項目は未定義のキーとして扱う。区切りは `&` だけで、`;` は値の一部とする。`+` は空白として復号する（`+` 自体は `%2B`） |
| リクエストbody | 付いていれば400 |
| 競合 | 同じパスに一致しうるルートが複数あれば起動エラー（`/devices/{id}` と `/devices/latest` を含む） |
| 予約パス | `/openapi.json`。クエリかbodyが付いていれば400 |

- パスは復号前のセグメントで照合し、値を1回だけ復号する。
- パスの正規化によるリダイレクトは行わない。一致しなければ404とする。
- GETの入力はURLに残るため、秘密や個人情報を入力項目にしない。

## 6. Request lifecycle

1. 接続元の検査（§10.2）
2. `server.auth` による認証
3. 操作の特定
4. 入力の復号と検証
5. 並行枠の確保
6. 値の展開とcredentialsの適用
7. Executorの実行と成否の判定
8. 出力の復号と抽出
9. 出力検証と秘密の照合
10. レスポンスの返却

手順1〜5のいずれかで失敗したリクエストは、Executorを起動してはならない。

## 7. Executors

Executorは、解決済みの要求を1回だけ実行し、上限付きの出力または分類済みの失敗を返す。検証、抽出、期限の管理は共通処理が担う。

### 7.1 Placeholders

`{{name}}` は入力項目を参照する。

- 使用できる場所は、`cli.args`、`http.path`、`http.query` の値だけとする。それ以外では起動エラーとする。
- `http.path` ではセグメント全体に限る。
- 展開は1回だけ行い、結果を再評価しない。
- `integer` は10進数、`boolean` は `true` / `false` に展開する。
- `{{` をそのまま渡す引数は `{literal: "{{.Names}}"}` と書く。それ以外の `{{` は起動エラーとする。この禁止は、キー、`description`、`pattern`、`extract`、`env` の値を含む設定全体に及ぶ。
- `{` の直後にプレースホルダーを続ける形（`{{{name}}}`）は、曖昧なため起動エラーとする。引数にNULは使えない。

### 7.2 HTTP executor

| 項目 | 必須 | 規則 |
|---|---|---|
| `method` | はい | `GET` のみ |
| `base_url` | はい | スキームとホスト（とポート）だけの固定値 |
| `path` | はい | `/` で始まる。固定部分は符号化済みのURLとして書く。`.`、`..`（符号化した形を含む）と途中の空セグメントは起動エラー。末尾の `/` は使える |
| `query` | いいえ | 名前と文字列の対応。値は展開後にエンコードする |
| `headers` | いいえ | 固定の文字列のみ。認証情報は書かず `credentials` を使う |
| `credentials` | **はい** | 下表 |
| `allow_insecure_http` | いいえ | `true` の場合だけ `http://` を許可する |

| `credentials` | 動作 |
|---|---|
| `none` | 認証情報を送らない |
| `{bearer: {secret_env: NAME}}` | `Authorization: Bearer ...` を送る |
| `{header: {name: X-API-Key, secret_env: NAME}}` | 指定したヘッダーで送る |

- 接続先は `base_url` で固定され、入力によって変わらない。
- 成功とみなすのは2xxだけとする。リダイレクトは追跡せず、3xxも失敗とする。
- プロキシ環境変数は使用しない。TLS検証は無効化できない。
- 自動リトライを行わない。HTTPライブラリによる暗黙の再送も防ぐため、HTTP/1.1を使い、接続を再利用しない。
- 応答の圧縮はgzipだけを展開する。それ以外の `Content-Encoding`（`identity` を除く）と壊れたgzipは `EXTRACTION_FAILED` とする。途中で終わるgzipは切断と区別せず、`UPSTREAM_UNREACHABLE` とする。
- `headers` では `Authorization`、`Host`、`Content-Length`、`Transfer-Encoding`、`Connection`、`Accept-Encoding`、`Trailer` を指定できない。`Authorization` 以外は `credentials.header.name` にも使えない。`credentials` と同じ名前のヘッダーを `headers` に書くこともできない。

### 7.3 CLI executor

| 項目 | 必須 | 規則 |
|---|---|---|
| `command` | はい | コマンド名または絶対パス。起動時に絶対パスへ解決して固定する |
| `args` | はい | 引数の配列。個数は入力によって変わらない |
| `credentials` | **はい** | `ambient` または `explicit` |
| `env` | いいえ | `{value: ...}`、`{from_env: NAME}`、`{secret_env: NAME}` のいずれか |

| `credentials` | 意味 | 動作 |
|---|---|---|
| `ambient` | 起動ユーザーの既存クレデンシャルに依存する | nayaの `HOME`、`USER`、`PATH` を渡す。`secret_env` との併用は起動エラー |
| `explicit` | 設定に書いたものだけを使う | `HOME` を存在しないパスにし、`PATH` の既定値を `/usr/bin:/bin` とする |

- 上記と `env` 以外の環境変数は渡さない。`AWS_ACCESS_KEY_ID` や `SSH_AUTH_SOCK` も、`ambient` であっても自動では渡さない。
- `env` で `HOME` は指定できない。`PATH` と `USER` は `env` の値で上書きできる。
- `from_env` の変数が未設定なら起動エラーとする。空文字は設定された値として、そのまま渡す。
- `ambient` で渡す `HOME`、`USER`、`PATH` のうち、nayaの環境にないものは渡さない。
- `command` の名前はnayaの `PATH` で解決する。`/` を含む相対パスは起動エラーとする。絶対パスかどうかは、実行しているOSの規則で判定する。
- `ambient` に依存する操作は、`naya validate` と起動時ログに一覧で示す。
- 起動時ログに、CLI操作ごとの操作IDと、解決した `command` の絶対パスを示す。引数と環境変数の値は示さない。パスに管理対象の秘密の原文が含まれる場合は、パスの代わりに伏せたことを示す。
- `explicit` は既存環境への意図しない依存を防ぐためのもので、隔離ではない。
- シェルを暗黙的に起動しない。標準入力は閉じ、TTYを割り当てず、作業ディレクトリは `/` とする。
- 終了コード0だけを成功とする。
- 出力の完了は、プロセスの終了ではなく標準出力のEOFで判定する。子孫プロセスが標準出力を保持していれば、EOFか `timeout` まで待つ。
- 正常終了の後も、同じプロセスグループに残るプロセスを終了させる。

定義時の注意:

- AWS CLIでは `--profile` を `args` に固定する。`AWS_PROFILE` は、環境に `AWS_ACCESS_KEY_ID` があると優先されない。
- CLIには `file://` や `@file` のように値を特別に解釈するものがある。`enum` か `pattern` で許可する文字を絞る。
- `ssh` は引数を連結してリモートのシェルに渡す。リモートコマンドは固定し、可変部分は `enum` にする。`BatchMode=yes` を指定する。

### 7.4 CLI executor on Windows

Windowsでは、§7.3を次のように読み替える。書いていない規則は§7.3と同じとする。

**起動と終了**

- プロセスグループの代わりにJob Objectを使う。子プロセスは、自分の処理を始める前にJob Objectへ入れる。期限切れ、利用者の切断、上限超過、正常終了の後には、残るプロセスをJob Objectごと終了させる。nayaが強制終了された場合も、残るプロセスは終了する。
- 子プロセスには、nayaのコンソールを共有させず、専用の非表示コンソールを割り当てる。§7.3の「TTYを割り当てず」はこれで満たすものとする。
- 作業ディレクトリは、Windowsがあるドライブのルートとする。
- nayaは、Ctrl+CとCtrl+Breakで、SIGINTと同じ手順で終了する。コンソールを閉じた場合も同じ手順を始めるが、OSが猶予の途中で打ち切ることがある。

**commandの解決**

- `\` を含む相対パスと、`C:tool` のようにドライブだけを指定したパスも起動エラーとする。カレントディレクトリからは探さない。
- 拡張子を省いた名前は `PATHEXT` に従って探す。見つかったものが `.exe` でも `.com` でもなければ起動エラーとし、拡張子まで書くように示す。

**環境変数**

| `credentials` | 渡すもの |
|---|---|
| 共通 | `SystemRoot`、`SystemDrive`、`windir`、`ComSpec`、`PATHEXT`、`TEMP`、`TMP`、`ProgramData`、`ProgramFiles`、`ProgramFiles(x86)` |
| `ambient` | 共通に加えて `HOME`、`USERPROFILE`、`HOMEDRIVE`、`HOMEPATH`、`APPDATA`、`LOCALAPPDATA`、`USERNAME`、`PATH` |
| `explicit` | 共通に加えて、存在しないパスにした `HOME`、`USERPROFILE`、`APPDATA`、`LOCALAPPDATA` と、`PATH`（既定値は `System32` とWindowsのディレクトリ） |

- nayaの環境にないものは渡さない。
- これらに加えて、常に `NoDefaultCurrentDirectoryInExePath=1` を渡す。バッチファイルから呼ぶプログラムを、作業ディレクトリから探さないようにするためである。`env` では指定できない。
- 変数名の大文字と小文字を区別しない。`env` に、大文字と小文字だけが異なる名前を重ねて書くと起動エラーとする。
- `env` で `HOME`、`USERPROFILE`、`HOMEDRIVE`、`HOMEPATH`、`APPDATA`、`LOCALAPPDATA` は指定できない。

**スクリプト**

`command` に拡張子まで書いた場合だけ、次のスクリプトを実行できる。拡張子の大文字と小文字は区別しない。Windows以外では、`command` を解決する時に起動エラーとする。

| 拡張子 | 実行方法 |
|---|---|
| `.cmd`、`.bat` | システムの `cmd.exe`。AutoRunと遅延環境変数の展開を無効にし、各引数を引用符で囲む |
| `.ps1` | システムのWindows PowerShell 5.1を、プロファイルを読まず、対話なしで `-File` により起動する。実行ポリシーは変更しない |

- スクリプトに渡す入力値には§4.3の制約を加える。この制約は、OSによらず `command` の拡張子だけで決める。
- `.cmd` と `.bat` では、固定の引数とファイルのパスに `"` `%` `!` `^` `&` `|` `<` `>` があれば起動エラーとする。`.ps1` では、固定の引数の `"` と、`--%` だけの引数を起動エラーとする。どちらも、`\` で終わる固定の引数は起動エラーとする。
- `.cmd` と `.bat` では、固定の引数とファイルのパスに改行（CR、LF）があれば起動エラーとする。
- 固定の引数の規則は、プレースホルダーを含む引数の固定部分にも適用する。展開した結果が `\` で終わりうる引数と、`.ps1` で `--%` になりうる引数も起動エラーとする。
- `.ps1` では、固定の引数も含め、展開した結果が、ダッシュで始まり最初の `:` が末尾にある形（`-Name:`）になりうる引数を起動エラーとする。次の引数が値として取り込まれるためである。この判定は安全側に倒してよい。
- コマンドラインがOSの上限（バッチファイルでは8191文字）を超える場合は、起動せずに `EXECUTION_FAILED` とする。これは入力の拒否とはみなさない。
- 引数をシステムのコードページに変換して受け取るプログラムでは、全角の `＂` や `－` がASCIIの文字に変わり、引数が分かれることがある。そのようなプログラムを呼ぶ場合は、`pattern` でASCIIに絞る。
- §4.3の制約は、値がnayaからスクリプトまで1つの引数として届き、命令として解釈されないためのものである。スクリプト内での扱いは作成者が責任を持つ。バッチファイルでは必ず `"%~1"` と書く。引用符のない `%~1` や `"%1"` など他の書き方では、空白、`,`、`;`、`=`、括弧のように許可された文字だけでも引数が分かれ、`if` や `for` の中では別の命令が実行されうる。nayaはこれを防がない。
- PowerShell 5.1は、スクリプトからさらに別のプログラムを呼ぶときに空文字の引数を落とす。
- PowerShellスクリプトは、途中でエラーが起きても終了コード0で終わることがある。`$ErrorActionPreference = 'Stop'` を指定し、呼び出したプログラムの `$LASTEXITCODE` を確かめて `exit` で返す。
- 出力はUTF-8に限る。他の文字コードは変換せず、§8のとおり失敗とする。スクリプトでは出力の文字コードをUTF-8に設定する。
- PowerShell 7のスクリプトは、`command: pwsh` と固定の引数 `-NoProfile`、`-File`、スクリプトのパスで呼べる。この場合、§4.3のPowerShell向けの制約は自動では加わらないので、`pattern` で絞る。

## 8. Response processing

| 項目 | 必須 | 規則 |
|---|---|---|
| `format` | はい | `json` または `text`。`text` はUTF-8を検証し、1つの文字列として抽出に渡す |
| `extract` | はい | jq互換式（gojq） |
| `max_bytes` | いいえ | 既定値は1 MiB、上限は16 MiB |
| `on_empty_stdout` | いいえ | `cli` のみ。`null` を指定すると、空の標準出力を `null` として抽出に渡す |

- JSON文書は1つだけとし、数値は精度を失わずに扱う。
- 精度の保証は、復号から返却までの受け渡しに適用する。抽出式の中の計算と小数の定数は、gojqの数値規則に従う。整数の加減乗算と比較は正確だが、小数の計算や比較、割り切れない除算、数学関数は倍精度に丸められる。
- 1000文字を超える数値と、指数の絶対値が400を超える数値は扱わない。抽出しない部分にあっても `EXTRACTION_FAILED` とする。
- 不正なUTF-8と、10000段を超えるネストも `EXTRACTION_FAILED` とする。
- JSONのオブジェクトに同じキーが重複する場合は、最後の値を使う。
- 抽出結果は**ちょうど1個**でなければならない。
- 抽出式から環境変数、追加の入力、外部モジュールを利用できない。
- 抽出結果を `output` で検証し、適合した場合だけ返す。生の出力や部分的な結果は返さない。

### 8.1 空データと失敗の区別

- 空データは、外部が空であることを**積極的に示した**場合だけ返す。
- `.items // []` のように欠落を既定値で補う式は、失敗を0件に見せる。欠落が正常だと分かっている場合に限って使う。
- 一覧を返す操作では、続きがあるかどうかを出力の必須項目にする。
- 出力の文字列にも `maxLength` か `enum` を付けることを推奨する。第三者が書き込める自由記述の項目は、`description` で外部由来と示す。どちらもnayaは強制しない。
- 空の標準出力は既定で失敗とする。`aws dynamodb get-item` のように「該当なし」を空で示すCLIでは `on_empty_stdout: null` を使う。
- HTTPの空の応答本文は、`text` でも常に失敗（`EXTRACTION_FAILED`）とする。

抽出式の意味が正しいことは、nayaには検証できない。

## 9. Error model

成功は200とし、抽出結果をそのまま返す。失敗を2xxで返してはならない。

```json
{"error": {"code": "UPSTREAM_ERROR", "message": "...", "request_id": "...", "details": {"upstream_status": 404}}}
```

| コード | HTTP | 条件 | `details` |
|---|---|---|---|
| `INVALID_INPUT` | 400 | 入力の変換・検証の失敗 | `field`（項目名）と `rule`（違反した規則） |
| `UNAUTHORIZED` | 401 | `server.auth: bearer` での認証失敗 | |
| `FORBIDDEN` | 403 | 接続元の検査による拒否 | |
| `OPERATION_NOT_FOUND` | 404 | 一致するルートがない | |
| `METHOD_NOT_ALLOWED` | 405 | 登録済みのパスへのGET以外の要求 | |
| `INTERNAL_ERROR` | 500 | naya内部の失敗、終了処理による実行の中断 | |
| `UPSTREAM_UNREACHABLE` | 502 | DNS、接続、TLSの失敗、応答の前または途中での切断、HTTPとして解釈できない応答 | |
| `UPSTREAM_ERROR` | 502 | 外部APIが2xx以外を返した | `upstream_status` |
| `EXECUTION_FAILED` | 502 | プロセスの起動失敗、非ゼロ終了 | `exit_code`（あれば） |
| `OUTPUT_LIMIT_EXCEEDED` | 502 | `max_bytes` の超過 | |
| `EXTRACTION_FAILED` | 502 | 復号・抽出の失敗、結果が1個でない、出力が空 | |
| `INVALID_OUTPUT` | 502 | 出力スキーマ違反、秘密の検出 | |
| `OVERLOADED` | 503 | 並行数の上限 | |
| `EXECUTION_TIMEOUT` | 504 | `timeout` の超過 | |

- `message` は固定の文言とする。入力値、外部の応答、stderr、ライブラリのエラー文を含めない。
- HTTPとして解析できない要求（パスの `%zz` のような、`%` の後に16進2桁が続かない符号化を含む）、ヘッダーの上限超過、`100-continue` 以外の `Expect` は、この形式、認証、ログの対象外とし、4xxまたは5xxを返す。いずれもExecutorを起動しない。
- `rule` は、違反したスキーマのキーワードか、`type`（型への変換の失敗）、`encoding`（不正なエンコード）、`duplicate`（重複したキー）、`additionalProperties`（未定義のキー）、`body`（bodyの付加）のいずれかとする。§4.3で加えた禁止規則は `not` とする。
- 未定義のキーの名前は利用者のデータなので返さず、`field` を省く。特定の項目によらない違反でも省く。
- 401には `WWW-Authenticate: Bearer`、405には `Allow: GET` を付ける。
- 期限切れ、切断、終了処理による中断は、それに伴う他の失敗より優先して報告する。

## 10. Security boundaries

### 10.1 脅威モデル

nayaは、同じユーザーで動くエージェントに対する**ガードレール**であり、隔離の境界ではない。

| 保証すること | 保証しないこと |
|---|---|
| naya経由で実行できる操作の限定 | エージェントがCLIや外部APIを直接使うことの防止 |
| 管理対象の秘密を応答、ログ、OpenAPIに載せないこと | エージェントが `~/.aws` や環境変数を自分で読むことの防止 |
| 入出力の形と、失敗の明確な区別 | 設定ファイルの改ざん防止 |

| 主体・入力 | 扱い |
|---|---|
| 設定ファイル、起動環境 | 信頼する |
| APIの入力値 | 信頼しない |
| ブラウザ上の第三者サイト | 信頼しない（§10.2） |
| 同じマシンの他のユーザー | `server.auth: none` では操作を呼び出せる。共用マシンでは `bearer` を使う |
| 外部の応答の内容 | 信頼しない。スキーマを満たしても、内容が安全とは限らず、エージェントへの指示が含まれうる |

分離が必要な場合は、nayaを別のユーザーかコンテナで動かす。操作の実際の権限は、IAMなど外部側の認可で最小限に絞る。

### 10.2 接続元の検査

`server.auth` の値によらず、次を適用する。

- `Origin` ヘッダーを持つ要求と、`Sec-Fetch-Site` が `none` 以外の要求を拒否する。
- loopbackで待ち受ける場合、`Host` が `127.0.0.1`、`localhost`、`[::1]` のいずれかと待ち受けポートの組でなければ拒否する。待ち受けポートが80の場合だけ、ポートの省略を許可する。
- CORSヘッダーを返さない。

`bearer` ではトークンを定数時間で比較し、操作の特定より先に判定する。操作単位の認可は行わない。権限を分ける場合は、設定の異なるnayaを複数起動する。

### 10.3 Secrets

**管理対象の秘密**は、`secret_env` で読み込んだ値とする。`ambient` でCLIが自分で取得する認証情報は、nayaが値を知らないため対象外である。

- 認証情報を設定ファイルに直接書かない。
- 管理対象の秘密は、**原文のまま**では応答、エラー、OpenAPI、ログに現れてはならない。
- 応答に含まれる文字列に原文が見つかれば、伏字にせず `INVALID_OUTPUT` とする。
- 未設定、空、8バイト未満の秘密と、16バイト未満の `server.auth` トークンは起動エラーとする。長さは前後の空白を除いて数える。8バイト未満の値は、起動エラーになるだけで照合の対象にしない。HTTPヘッダーで送る秘密は、制御文字や前後の空白を含む場合も起動エラーとする。
- 前後に空白がある秘密は、空白を除いた値も原文とみなして照合する。
- 生成したOpenAPIに秘密の原文が含まれる場合は起動エラーとする。
- `args`、`headers`、`{value: ...}` に秘密を書かない。`secret_env` はこれらの場所では使えない。

Base64化や分割など、変形された秘密は検出できない。

## 11. Resource limits

| 対象 | 規則 |
|---|---|
| 期限 | `timeout` は、リクエスト受信後から応答の生成までの全体に適用する |
| 並行数 | 上限を超えた要求は待たせず `OVERLOADED` とする |
| 応答の書き込み | 10秒以内。読まない利用者の接続は打ち切る。処理の結果を記録した後なので、ログには成功と残ることがある |
| stdout・外部の応答 | `max_bytes` を超えたらExecutorを止める。HTTPは展開後の大きさで数える |
| stderr | 先頭64 KiBだけを保持し、残りは読み捨てる |
| リクエスト | ヘッダーの読み取りは5秒以内。URLとヘッダーの合計は約32 KiBまで |

- 実行中に同じ接続で届いた後続のデータは、前の実行から残る未処理の分と合わせて32 KiBまで保持する（HTTPライブラリが先に読み取った分は数えない）。超えた場合は破棄し、応答後に接続を閉じる。
- CLIは専用のプロセスグループで起動する。期限切れ、利用者の切断、上限超過ではグループへSIGKILLを送り、孫プロセスがパイプを保持していても1秒以内に待機を打ち切る。
- 並行枠は、応答の最後の部分を書き込むまで保持する。応答を読まない利用者は、書き込みの期限まで枠を占有しうる。
- 抽出式の単独の計算には、途中で止められないものがある。その場合も期限に504を返すが、計算が終わるまで並行枠を保持する。
- SIGTERMとSIGINTで新規の受付を止め、10秒の猶予後に残りの実行を終了する。終了させた要求には `INTERNAL_ERROR` を返す。

次は保証しない: 自分でグループを離れたプロセスの終了、SSH先で動き続けるコマンドの終了、naya自身が強制終了された場合の後始末（Windowsを除く）、Windowsで他のプロセス（WMI、タスクスケジューラなど）に依頼して起動したものの終了、抽出処理のメモリ使用量の厳密な制限、数百万段のネストを作る抽出式によるnaya自身の異常終了。

## 12. OpenAPI

設定ファイルから**OpenAPI 3.1**の定義を生成し、`GET /openapi.json` で公開する。このパスにも§10.2の検査と `server.auth` を適用する。

- 公開するもの: パス、メソッド、操作IDと説明、実効入力スキーマ、出力スキーマ、エラー応答、`server.auth` の方式。
- 公開しないもの: Executorの設定、`credentials`、環境変数の名前と値。
- 各操作には、全操作に共通のエラー応答をHTTPステータス単位で載せる。説明には、そのステータスに対応する§9のコードをすべて示す。登録済みのパスへのGETでは起こらない404と405は載せず、401は `bearer` の場合だけ載せる。

## 13. Startup validation

設定全体を検査し、エラーが1つでもあれば待ち受けを開始しない。本書で「起動エラー」とした条件に加えて、次を検出する。

- 不正なYAML、未定義の項目、未対応のバージョン
- 重複する操作ID、競合するルート
- 未対応または不正なスキーマ
- 未定義のプレースホルダー
- コンパイルできない抽出式
- 必須項目の欠落（`server.auth`、`credentials`、`read_only`、`timeout` を含む）
- 必要な環境変数の欠落、解決できない `command`

エラーには設定内の位置を示し、秘密の値は表示しない。OpenAPIへの秘密の混入のように位置を特定できないエラーでは、原因だけを示す。エラーの文に管理対象の秘密の原文が含まれる場合は、その文を伏せたことだけを示す。ただし、環境変数を読み込む前に見つかる設定の構造の誤りでは照合を行わず、設定に書かれた文字列をそのまま示すことがある。設定ファイルに秘密を書かない。

## 14. Observability

ログはJSON Linesでstderrに出力する。リクエストごとに、Request ID、操作ID、実行時間、成否、エラーコード、終了コードまたは外部のステータス、出力バイト数を記録する。

- Request IDはnayaが生成し、`X-Request-Id` ヘッダーでも返す。
- 入力値、実行引数、外部の応答、stderrは記録しない。
- `--debug` を指定した場合だけ、失敗したCLIのstderrの先頭を記録する。管理対象の秘密を含む場合は記録しない。`ambient` の認証情報は検出できない。
- 利用者の切断による中断は、エラーコード `CANCELED` としてログにのみ記録する。
- nayaの内部で異常（panic）が起きた場合は、Request IDとコード上の位置だけを記録し、異常の内容は記録しない。応答を返した後に起きた場合も同じとする。
- HTTPの処理で起きた接続単位の問題は、内容を含めず固定の文言で記録する。

## 15. CLI interface

```bash
naya validate -c naya.yaml              # 設定の構造だけを検査する
naya validate -c naya.yaml --check-env  # 環境変数とcommandの解決も検査する
naya openapi -c naya.yaml               # OpenAPIを標準出力に出す
naya serve -c naya.yaml [--debug]       # 全検査の後に起動する
```

`openapi` と `--check-env` なしの `validate` は、秘密がない環境でも動作する。終了コードは、成功が0、設定や環境の誤りが1、使い方の誤りが2とする。

## 16. Deferred

- POST、リクエストbody、書き込み操作
- 任意の入力項目、配列・オブジェクトの入力
- 保存済みの出力で抽出と契約を検査する `naya test`
- MCPアダプター
- 複数トークン、操作単位の認可、Unixドメインソケット
- 成功とみなす終了コードやHTTPステータスの指定
- `.env` の読み込み、プロキシ

自動リトライ、汎用ページング、応答のキャッシュ、プラグイン機構、設定のホットリロードは導入しない。
