# OpenAPI 3.1 公式スキーマ

- `schema.json`: OpenAPI Initiativeが公開するOpenAPI 3.1.x文書のJSON Schema。
  `$id` は `https://spec.openapis.org/oas/3.1/schema/2022-10-07`。
- 取得元: PyPIの `openapi-spec-validator` 0.9.0（wheel内の `openapi_spec_validator/resources/schemas/v3.1/schema.json`）。内容は変更していない。
- ライセンス: OpenAPI Specification、取得元のパッケージとも Apache License 2.0。全文は [LICENSE](LICENSE)。

このスキーマはSchema Objectの中身を検証しない。テストでは、各スキーマをJSON Schema 2020-12として別にコンパイルして補う。
