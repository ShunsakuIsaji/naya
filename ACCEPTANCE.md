# naya — Acceptance Criteria

Status: Draft v0.2

## 1. Purpose

本ドキュメントは、nayaの実装が満たすべき外部仕様と安全性の不変条件を定義する。実装方法ではなく、観測可能な振る舞いを評価する。

- §3〜§10aの項目は**すべて必須条件**である。MVP対象外の項目は§12にまとめる。
- 各項目の末尾に、対応する不変条件を示す。
- 「起動しない」は、終了コードが1で、待ち受けポートが一度も開かないことをいう。
- 「Executorを起動しない」は、テスト用HTTPサーバーの受信数と、ダミー実行ファイルが残す起動記録がともに0であることをいう。

## 2. Invariants

| ID | 不変条件 |
|---|---|
| INV-001 | 登録されていない操作を実行できない |
| INV-002 | 入力検証に失敗した場合、Executorを起動しない |
| INV-003 | 入力によって、実行ファイル、引数の個数と固定部分、HTTPメソッド、接続先、パスの構造が変わらない |
| INV-004 | 成功レスポンスは、定義された出力スキーマを必ず満たす |
| INV-005 | `secret_env` で読み込んだ値が、原文のまま、APIレスポンス、エラー、OpenAPI、ログに現れない |
| INV-006 | 期限切れ、非ゼロ終了、外部APIの失敗、抽出失敗、出力検証失敗を2xxで返さない |
| INV-007 | 契約上有効な空データを失敗とせず、失敗を空データとして返さない |
| INV-008 | 実行時間、出力サイズ、同時実行数の制約が適用される |
| INV-009 | OpenAPIのスキーマと実際のAPIで、入力の受理・拒否が一致する |
| INV-010 | 不正な設定では、一部の操作だけでも公開しない |
| INV-011 | 認証の省略と既存クレデンシャルへの依存は、設定に明示した場合だけ生じる |

## 3. Configuration

- [ ] **CFG-01** SPEC §3.1の設定例が `naya validate` を通る（INV-010）
- [ ] **CFG-02** 不正なYAML、重複キー、複数文書、未知の `version`、未定義の項目のそれぞれで起動しない（INV-010）
- [ ] **CFG-03** 重複する操作IDで起動しない（INV-010）
- [ ] **CFG-04** 同じルートの重複と、`/devices/{id}` と `/devices/latest` の併存で起動しない（INV-010）
- [ ] **CFG-05** スキーマに `requird`、`format`、`$ref` のいずれかがあれば起動しない（INV-002, INV-004）
- [ ] **CFG-06** `additionalProperties` のないobject、`required` に含まれない入力項目、参照されない入力項目のそれぞれで起動しない（INV-002）
- [ ] **CFG-07** CLI引数またはURLパスに使う `string` に、`enum` も全体を制約する `pattern` もなければ起動しない。`[a-z]+` と `^a|b$` は不十分と判定する（INV-003）
- [ ] **CFG-08** 未定義のプレースホルダーと、`command`、`base_url`、`headers`、`env` 内のプレースホルダーで起動しない（INV-003）
- [ ] **CFG-09** コンパイルできない抽出式で起動しない（INV-010）
- [ ] **CFG-10** `server.auth`、`credentials`、`read_only`、`timeout` のそれぞれを省略すると起動しない（INV-008, INV-011）
- [ ] **CFG-11** `auth: none` とloopback以外の待ち受けの組み合わせで起動しない（INV-011）
- [ ] **CFG-12** `credentials: ambient` と `secret_env` の併用で起動しない（INV-011）
- [ ] **CFG-13** `secret_env` の値が未設定、空、短すぎる場合と、`command` を解決できない場合に起動しない（INV-010）
- [ ] **CFG-14** `route.method` または `http.method` がGET以外、または `read_only: false` なら起動しない（INV-003）
- [ ] **CFG-15** `http` と `cli` の両方がある場合と、どちらもない場合に起動しない（INV-010）
- [ ] **CFG-16** 正しい操作と不正な操作が混在する設定で起動しない（INV-010）
- [ ] **CFG-17** 秘密がない環境で、`naya validate` と `naya openapi` は成功し、`naya validate --check-env` は終了コード1となる（INV-010）
- [ ] **CFG-18** `naya validate` の出力と起動時ログに、`ambient` に依存する操作のIDが列挙される（INV-011）

## 4. Access control

- [ ] **ACC-01** `auth: none` では、トークンなしで登録済みの操作を実行できる（INV-011）
- [ ] **ACC-02** `auth: none` でも、`http.credentials: bearer` の操作では外部APIが正しい `Authorization` ヘッダーを受け取る（INV-011）
- [ ] **ACC-03** `auth: bearer` で、トークンなし・誤りの要求が401となり、存在する操作としない操作で `request_id` 以外の応答が一致する（INV-001, INV-002）
- [ ] **ACC-04** 許可しない `Host`、`Origin` 付き、`Sec-Fetch-Site: cross-site` の要求が403となり、Executorを起動しない（INV-002）
- [ ] **ACC-05** 応答に `Access-Control-Allow-Origin` が含まれない（INV-002）
- [ ] **ACC-06** ACC-03とACC-04の規則が `/openapi.json` にも適用される（INV-001）

## 5. Routing and input

- [ ] **INP-01** パスとクエリの有効な入力で、Executorに期待どおりの値が渡る（INV-003）
- [ ] **INP-02** 未登録のパスは404、登録済みパスへの `HEAD` と `POST` は405となり、Executorを起動しない（INV-001）
- [ ] **INP-03** 必須項目の欠落、`pattern`・`enum`・`maxLength`・`minimum` の違反が400となり、Executorを起動しない（INV-002）
- [ ] **INP-04** クエリの未定義キー、重複キー、不正なエンコード、リクエストbodyが400となる（INV-002）
- [ ] **INP-05** `integer` への `010`、`1e3`、`1.0`、空文字、64ビットを超える値と、`boolean` への `TRUE`、`1` が400となる（INV-002）
- [ ] **INP-06** `string` への `010` は、そのままの文字列として渡る（INV-009）
- [ ] **INP-07** `/devices//a` と `/devices/../x` に対してリダイレクトを返さない（INV-001）
- [ ] **INP-08** `INVALID_INPUT` の応答に違反した規則が含まれ、特定の項目の違反では項目名も含まれる。入力値と未定義のキーの名前は含まれない（INV-005）

## 6. HTTP executor

- [ ] **HTP-01** 定義したメソッド、パス、クエリ、ヘッダーの要求が1回だけ届く（INV-003）
- [ ] **HTP-02** クエリの入力 `a b&c=d` を、サーバーが1つの値 `a b&c=d` として受け取り、他のキーが増えない（INV-003）
- [ ] **HTP-03** パスの入力 `.`、`..`、`a%2Fb` が、`enum` や `pattern` で許されていない場合に400となり、`pattern: "^.+$"` の場合も400となる（INV-003）
- [ ] **HTP-04** `credentials` の `bearer` と `header` が指定どおりに送られ、`none` では認証情報が送られない（INV-011）
- [ ] **HTP-05** 3xx、4xx、5xxが `UPSTREAM_ERROR` となり、`upstream_status` が一致する。リダイレクト先への要求は0回である（INV-003, INV-006）
- [ ] **HTP-06** 接続拒否、名前解決の失敗、信頼できない証明書が `UPSTREAM_UNREACHABLE` となる（INV-006）
- [ ] **HTP-07** サーバーが2回目の要求で応答せずに切断しても、2回の呼び出しに対する受信数は2である（INV-008）
- [ ] **HTP-08** `HTTP_PROXY` と `HTTPS_PROXY` を設定しても、プロキシへの接続が0回である（INV-003）
- [ ] **HTP-09** gzipの展開後に `max_bytes` を超える応答が `OUTPUT_LIMIT_EXCEEDED` となる（INV-008）
- [ ] **HTP-10** 応答の途中で止まるサーバーに対し、`timeout` + 1秒以内に504を返す（INV-008）

## 7. CLI executor

- [ ] **CLI-01** ダミー実行ファイルが記録した引数の個数、順序、固定部分が定義と一致する（INV-003）
- [ ] **CLI-02** `;`、`$(...)`、`*`、空白を含む有効な値が、展開されずに1つの引数として渡る（INV-003）
- [ ] **CLI-03** 値が引数の先頭に来る操作で、`pattern` が許していても `-x`、`--`、負の整数が400となり、Executorを起動しない（INV-003）
- [ ] **CLI-04** 入力値に含まれる `{{other}}` が再展開されない（INV-003）
- [ ] **CLI-05** `{literal: "{{.Names}}"}` がそのまま1つの引数として渡る（INV-003）
- [ ] **CLI-06** `ambient` では `HOME`、`USER`、`PATH` と `env` の指定だけが子プロセスに渡り、nayaの環境にある `AWS_ACCESS_KEY_ID` は渡らない（INV-011）
- [ ] **CLI-07** `explicit` では子プロセスの `HOME` が実在せず、`env` にない環境変数は `HOME` と `PATH` だけである（INV-011）
- [ ] **CLI-08** 起動後に `PATH` の先頭へ同名の実行ファイルを置いても、起動時に解決したものが実行される（INV-003）
- [ ] **CLI-09** 標準入力を読むプロセスが、待たずにEOFを受け取る（INV-008）
- [ ] **CLI-10** 正常なJSONを出力しても、終了コードが3なら `EXECUTION_FAILED` となり、`exit_code` が3である（INV-006）
- [ ] **CLI-11** 孫プロセスがstdoutを保持したまま眠る場合も、`timeout` + 1秒以内に504を返し、同じグループのプロセスが残らない（INV-008）
- [ ] **CLI-12** 利用者が切断すると、1秒以内にプロセスグループが終了する（INV-008）
- [ ] **CLI-13** stdoutへ `max_bytes` の100倍を出力するプロセスを打ち切り、`OUTPUT_LIMIT_EXCEEDED` を返す（INV-008）
- [ ] **CLI-14** stderrへ10 MiBを出力するプロセスが、詰まらずに正常終了する（INV-008）

## 8. Response

- [ ] **RES-01** 抽出した項目だけが返り、外部の応答にある他の項目は含まれない（INV-004）
- [ ] **RES-02** 不正なJSON、複数のJSON文書、抽出式の実行時エラー、抽出結果が0個または2個の場合が `EXTRACTION_FAILED` となる（INV-006）
- [ ] **RES-03** 出力スキーマの違反が `INVALID_OUTPUT` となり、部分的な結果を返さない（INV-004, INV-006）
- [ ] **RES-04** SPEC §3.1の `list_device_logs` で、`{"KeyCount":0,"IsTruncated":false}` は空の `items` を返す（INV-007）
- [ ] **RES-05** 同じ操作で、`{}`、`null`、`{"Error":{"Code":"AccessDenied"}}` は失敗となる（INV-007）
- [ ] **RES-06** 空の標準出力は、既定では `EXTRACTION_FAILED`、`on_empty_stdout: null` では `null` として抽出に渡る（INV-007）
- [ ] **RES-07** 整数 `9007199254740993` が変化せずに返る（INV-004）
- [ ] **RES-08** `format: text` で文字列として抽出でき、不正なUTF-8は `EXTRACTION_FAILED` となる（INV-004）
- [ ] **RES-09** 終わらない抽出式を、`timeout` + 1秒以内に打ち切る（INV-008）
- [ ] **RES-10** すべての失敗が、SPEC §9の表にあるコードとHTTPステータスの組で返る（INV-006）

## 9. Secrets and logging

テストごとに一意なダミーの秘密を使い、原文の有無を検査する。

- [ ] **SEC-01** 成功と、SPEC §9の全エラーについて、応答とログに秘密が現れない（INV-005）
- [ ] **SEC-02** 外部APIまたはCLIが、抽出される項目に秘密を反射した場合、`INVALID_OUTPUT` となる（INV-005）
- [ ] **SEC-03** `/openapi.json` に、秘密、環境変数名、`command`、`base_url` が現れない（INV-005）
- [ ] **SEC-04** 接続失敗、抽出失敗、検証失敗の際に、入力値と外部の値が応答と通常ログに現れない（INV-005）
- [ ] **SEC-05** `--debug` でも、管理対象の秘密を含むstderrは記録されない（INV-005）
- [ ] **SEC-06** 処理中のpanicが500となり、秘密を出力せず、後続の要求を処理できる（INV-005, INV-006）
- [ ] **SEC-07** ログの各行がJSONとして解析でき、`request_id` が応答の `X-Request-Id` と一致する（INV-006）

## 10. OpenAPI and lifecycle

- [ ] **API-01** 生成した定義が、公式のOpenAPI 3.1スキーマによる検証を通る（INV-009）
- [ ] **API-02** 登録した全操作だけが、設定どおりのパスとメソッドで現れる（INV-001, INV-009）
- [ ] **API-03** 実行時とは**別の**検証器で実効入力スキーマを評価し、型に合う値を生成して送った結果、受理・拒否がAPIと一致する（INV-009）
- [ ] **API-04** 自動で加えた制約（引数の先頭の `-` の禁止など）が入力スキーマに現れる（INV-009）
- [ ] **API-05** `naya openapi` の出力と `/openapi.json` の内容が一致する（INV-009）
- [ ] **OPS-01** 並行数が上限のとき、次の要求が待たずに503 `OVERLOADED` となり、Executorを起動しない（INV-008）
- [ ] **OPS-02** SIGTERM後は新規の接続を受け付けず、実行中の要求は猶予内なら完了し、終了後に子プロセスが残らない（INV-008）

## 10a. Windows

§3〜§10の全項目は、Windowsでも満たす。プロセスグループとSIGTERMは、SPEC §7.4のJob ObjectとCtrl+Breakに読み替え、CLI-06とCLI-07の環境変数は§7.4の表に従う。

- [ ] **WIN-01** 孫プロセスがさらにプロセスを起動し、stdoutを保持したまま眠る場合も、`timeout` + 1秒以内に504を返し、どのプロセスも残らない（INV-008）
- [ ] **WIN-02** nayaを強制終了すると、実行中の子プロセスと孫プロセスも終了する（INV-008）
- [ ] **WIN-03** Ctrl+Breakで、実行中の要求が猶予内なら完了し、終了コード0で終わる（INV-008）
- [ ] **WIN-04** `.cmd`、`.bat`、`.ps1` に、空白、`;`、`$(...)`、`*`、日本語を含む有効な値が1つの引数として渡る（INV-003）
- [ ] **WIN-05** `.cmd` と `.bat` では `"` `%` `!` `^` `&` `|` `<` `>` を含む値と `\` で終わる値、`.ps1` では `"` を含む値、`\` で終わる値、引数の先頭の `–x` が、`pattern` が許していても400となり、Executorを起動しない（INV-002, INV-003）
- [ ] **WIN-06** WIN-05の制約が、OSによらずOpenAPIの入力スキーマに現れる（INV-009）
- [ ] **WIN-07** 引数を `"%~1"` で参照するバッチファイルでは、`if`、`for`、括弧のブロックの中でも、受理された値が別の命令を実行しない（INV-003）
- [ ] **WIN-08** 拡張子を省いた名前がスクリプトに解決される場合、`..\tool`、`C:tool`、カレントディレクトリにだけある実行ファイルのそれぞれで起動しない（INV-003, INV-010）
- [ ] **WIN-09** SPEC §7.4で禁止する固定の引数と、`env` の `Home`、`Path` と `PATH` の重複のそれぞれで起動しない（INV-003, INV-011）
- [ ] **WIN-10** スクリプトの終了コード3が `exit_code` に現れ、UTF-8でない出力は `EXTRACTION_FAILED` となる（INV-004, INV-006）

Linuxでは、スクリプトの拡張子を持つ `command` が `naya validate --check-env` で終了コード1となることを確認する。

## 11. Test strategy

- Unit tests: 設定、検証、展開、抽出、エラー変換
- Integration tests: HTTP executor、CLI executor
- Contract tests: OpenAPIと実際のAPIの整合性
- End-to-end tests: 設定読み込みからレスポンス返却まで
- Fuzz tests: 下記の性質

外部サービスへの実際の接続を必須としない。HTTPのテストサーバーと、制御可能なダミー実行ファイルを利用する。

次の性質をGoのfuzz testingで検査し、CIでそれぞれ30秒以上実行する。見つかった反例は回帰テストに加える。

- 任意の入力に対し、INV-002とINV-003が成り立つ
- 任意の外部出力に対し、INV-004が成り立つ
- 任意の設定と入力でpanicしない

fuzz testingは安全性の証明ではなく、反例を探すための手段である。

設定例のAWS CLI操作は、公開前にAWS CLI v2と実際のサービスで一度確認し、結果を記録する。

## 12. Later

MVPの合否には影響しない。対応する機能を導入するときに条件を定める。

- POSTとリクエストbody（重複キー、サイズ上限、Content-Type）
- 書き込み操作（結果が不明な場合の表現、冪等性）
- 任意の入力項目
- `naya test`
- MCPアダプター
- macOSの正式対応

## 13. Definition of done

- [ ] §3〜§10aの全項目に対応する自動テストがあり、LinuxとWindowsのCIで通過する
- [ ] §11のfuzz testをCIで実行している
- [ ] READMEとSPECが実装と一致している
- [ ] SPEC §10の保証しない事項が、利用者向けの文書に記載されている
- [ ] Goの単一バイナリとして起動できる
