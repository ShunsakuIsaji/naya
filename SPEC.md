# naya — Technical Specification

Status: Draft v0.1

## 1. Overview

nayaは、信頼された管理者が定義した操作をHTTP APIとして公開する、ステートレスなツール実行ゲートウェイである。

API利用者は操作と入力値を指定できるが、実行方法そのものを変更することはできない。

## 2. Runtime

- Implementation language: Go
- Distribution: Single binary
- Configuration: YAML
- Default bind address: 127.0.0.1
- Persistent database: None
- LLM dependency: None

## 3. Configuration

設定ファイルには以下の情報を定義する。

- サーバー設定
- APIのパスとHTTPメソッド
- 操作の識別子と説明
- 入力スキーマ
- 実行方法
- 実行時の制約
- レスポンス抽出方法
- 出力スキーマ

### 3.1 Example

以下は暫定的な設定例であり、正式な設定スキーマではない。

```yaml
version: "1"

server:
  listen: "127.0.0.1:8080"

operations:
  - id: get_device
    description: Retrieve device information

    route:
      method: GET
      path: /devices/{device_id}

    input:
      type: object
      required:
        - device_id
      additionalProperties: false
      properties:
        device_id:
          type: string
          pattern: "^[a-zA-Z0-9_-]{1,64}$"

    executor:
      type: http
      method: GET
      url: "https://api.example.com/devices/{{device_id}}"

      headers:
        Authorization:
          secret_env: DEVICE_API_TOKEN
          prefix: "Bearer "

      timeout: 10s
      allowed_hosts:
        - api.example.com

    response:
      extract: ".data | {id, status}"
      schema:
        type: object
        required:
          - id
          - status
        additionalProperties: false
        properties:
          id:
            type: string
          status:
            type: string
```

### 3.2 CLI example

```yaml
operations:
  - id: list_device_logs
    description: List log objects for a device

    route:
      method: GET
      path: /devices/{device_id}/logs

    input:
      type: object
      required:
        - device_id
      additionalProperties: false
      properties:
        device_id:
          type: string
          pattern: "^[a-zA-Z0-9_-]{1,64}$"

    executor:
      type: cli
      command: aws
      args:
        - s3api
        - list-objects-v2
        - --bucket
        - example-device-logs
        - --prefix
        - "devices/{{device_id}}/"
        - --output
        - json
        - --no-cli-pager
        - --no-cli-auto-prompt

      inherit_env:
        - AWS_REGION
        - AWS_PROFILE

      timeout: 15s

    response:
      extract: "(.Contents // []) | map({Key, LastModified})"
      schema:
        type: array
        items:
          type: object
          required:
            - Key
            - LastModified
          additionalProperties: false
          properties:
            Key:
              type: string
            LastModified:
              type: string
```

AWSの認証方法と子プロセスへの認証情報の伝達方法は、利用環境に応じて別途明示的に設定する。

## 4. Execution lifecycle

各リクエストは以下の順序で処理する。

1. リクエストの受信
2. 認証・認可
3. 登録済み操作の特定
4. 入力値の抽出
5. 入力スキーマによる検証
6. 実行パラメータの構築
7. 実行制約の確認
8. 認証情報の注入
9. Executorの実行
10. 実行結果の判定
11. レスポンスの抽出
12. 出力スキーマによる検証
13. HTTPレスポンスの返却

検証に失敗したリクエストはExecutorを呼び出してはならない。

## 5. Executors

### 5.1 HTTP executor

HTTP APIへのリクエストを実行する。

設定によって以下を制御する。

- HTTPメソッド
- URL
- ヘッダー
- クエリパラメータ
- リクエストボディ
- 許可された接続先
- タイムアウト
- 最大レスポンスサイズ
- 許容するHTTPステータス

利用者による接続先ホスト、スキーム、認証ヘッダーの任意変更を許可しない。

入力値の展開にはURLの構成要素に応じたエンコードを適用する。

リダイレクトはデフォルトで無効とする。

DNS解決、プロキシ環境変数、TLS検証などを含めた接続先制御については詳細設計で検討する。

### 5.2 CLI executor

設定された実行ファイルを、引数配列を用いて直接実行する。

- シェルを暗黙的に起動しない
- 実行ファイルを利用者が変更できない
- 引数の追加・削除を利用者が行えない
- 入力値は検証済みのプレースホルダーにのみ展開する
- 標準入力は原則として閉じる
- TTYを割り当てない
- 環境変数は明示的に許可されたものだけを渡す
- stdoutとstderrを分離する
- 出力サイズに上限を設ける
- タイムアウトを必須とする
- 非ゼロ終了コードを成功として扱わない

シェルを使用しないことだけでは、CLI固有の引数インジェクションを防止できない。各操作の定義時に引数の意味と制約を確認する必要がある。

Linuxでは、タイムアウトやキャンセル時の子プロセス群の終了を考慮する。

SSHやAWS CLIなどの対話的な動作は、操作定義側で無効化する。

### 5.3 Retry

初期実装では自動リトライを行わない。

## 6. Input and output contracts

入出力の検証にはJSON Schemaを採用する方針とする。

対応するドラフト、キーワード、ライブラリは詳細設計で確定する。

### 6.1 Input

パス、クエリ、リクエストボディから定義済みの入力値を取得する。

未定義の入力や曖昧な入力の扱いは明示的に規定する。

暗黙的な型変換は原則として行わない。ただし、HTTPクエリやパスの文字列からスキーマ上の型への変換規則は別途定義する。

### 6.2 Output

Executorの生の出力をそのまま利用者に返さない。

設定された抽出処理を適用した後、出力スキーマによる検証を行う。

JSONの抽出にはjq互換の処理系（gojq等）を候補とする。

抽出処理にも計算時間とリソースの制約を設ける。

空の配列など、契約上有効な空データは正常な結果として扱う。

## 7. Secret management

認証情報は環境変数を通じて提供する。

.envファイルの読み込みは開発時の利便性のために提供してもよい。

- 認証情報をYAMLに直接記述しない
- API利用者に認証情報を公開しない
- OpenAPI定義に認証情報を含めない
- ログやエラーレスポンスに認証情報を含めない
- 子プロセスに不要な認証情報を渡さない

.envファイルと実行環境の環境変数の優先順位は詳細設計で確定する。

## 8. Error model

エラーは機械的に判別可能なコードを持つ。

想定するエラー分類：

- INVALID_INPUT
- UNAUTHORIZED
- FORBIDDEN
- OPERATION_NOT_FOUND
- EXECUTION_DENIED
- UPSTREAM_UNREACHABLE
- UPSTREAM_ERROR
- EXECUTION_TIMEOUT
- EXECUTION_FAILED
- OUTPUT_LIMIT_EXCEEDED
- EXTRACTION_FAILED
- INVALID_OUTPUT
- INTERNAL_ERROR

エラーには必要最小限の安全な情報のみを含める。

外部サービスのレスポンス本文やstderrを無条件に返してはならない。

エラーコードとHTTPステータスの対応は詳細設計で確定する。

## 9. OpenAPI

設定ファイルからOpenAPI定義を生成する。

OpenAPIには以下を含める。

- APIのパスとメソッド
- 操作の識別子と説明
- 入力パラメータ
- リクエストスキーマ
- レスポンススキーマ
- エラーレスポンス

Executorの内部設定や認証情報は公開しない。

OpenAPIは実際のAPI契約と同一の設定を起点として生成する。

## 10. Startup validation

以下の不正な設定は起動時に検出する。

- 不正なYAML
- 未対応の設定バージョン
- 未定義の設定項目
- 重複する操作ID
- 重複・競合するルート
- 不正な入出力スキーマ
- 未対応のExecutor
- 未定義のプレースホルダー
- 必須の認証情報の欠落
- 不正な抽出式
- 必須の実行制約の欠落

設定が不正な場合、部分的な状態でサービスを起動しない。

## 11. Security boundaries

nayaの設定ファイルと起動環境は信頼された管理者によって管理される。

API利用者は信頼されない入力元として扱う。

nayaは外部プロセスの完全なサンドボックスではない。

CLIや外部APIの権限は、OS、IAM、外部サービス側の認可機構によっても制限する。

ローカルホストでの待ち受けは認証・認可の代替ではない。

初期実装では読み取り専用の運用調査を主なユースケースとする。

## 12. Observability

構造化ログによって以下を記録する。

- Request ID
- Operation ID
- 実行時間
- 成功・失敗
- エラーコード

入力値、実行引数、外部レスポンスの全文はデフォルトで記録しない。

## 13. CLI interface

```bash
naya validate -c naya.yaml
naya serve -c naya.yaml
naya serve -c naya.yaml --env-file .env
```

## 14. Open design questions

実装開始前に以下をレビューする。

- YAMLスキーマの最小構成
- プレースホルダー展開の安全性
- JSON Schemaの対応範囲
- HTTP入力と型変換の規則
- jq互換処理のリソース制御
- CLIの引数インジェクション対策
- 子プロセスのライフサイクル管理
- 認証・認可の最小実装
- HTTP接続先制御の実効性
- 認証情報の漏洩防止
- 同時実行数とリソース制限
- OpenAPIと実際の契約の整合性
- MVPに含める機能の範囲