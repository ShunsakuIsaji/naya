# naya

**Define your tools. Expose them as APIs.**

A lightweight, contract-first tool gateway for humans and AI agents.

naya（納屋）は、既存のHTTP APIやCLIツールを、宣言的に定義されたAPIとして公開する軽量なゲートウェイである。

## Motivation

AIエージェントが実世界のシステムを調査・操作するためには、さまざまな外部ツールへのアクセスが必要になる。

しかし、エージェントに直接CLIや認証情報を渡す方式には、以下の課題がある。

- 実行内容がエージェントの判断に依存する
- 入出力の形式が統一されない
- 認証情報の管理が分散する
- 実行可能な操作の範囲を制御しにくい
- 実行結果の解釈が曖昧になる

nayaは、ツールの実行とエージェントの意思決定を分離する。

## Design principles

- **Contract-first** — コマンドではなくAPI契約を起点とする。
- **Declarative** — ツールの定義をYAMLで管理する。
- **Deterministic execution** — 実行方法は設定によって決定され、LLMに依存しない。
- **Explicit boundaries** — 入力、実行範囲、出力を明示的に制約する。
- **Secret isolation** — 外部サービスの認証情報を利用者から分離する。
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
       +-- Input validation
       +-- Operation resolution
       +-- Secret injection
       +-- Execution
       |     +-- HTTP executor
       |     +-- CLI executor
       +-- Response extraction
       +-- Output validation
       |
       v
 Structured response
```

## Use cases

- AWS CLIを利用したS3やDynamoDBのデータ取得
- SSH経由でのリモートデバイスの状態確認
- Bearer認証を必要とする外部APIへのアクセス
- IoT機器の障害調査
- 既存の運用スクリプトのAPI化

## Intended usage

```bash
naya validate -c naya.yaml
naya serve -c naya.yaml
```

## Non-goals

- AIエージェントそのものの実装
- ワークフローエンジン
- 汎用リバースプロキシ
- 任意のシェルコマンドの実行
- 独自のプログラミング言語
- データベースによる状態管理
- GUIによる設定管理
- 外部プロセスの完全なサンドボックス化

MCPへの対応は将来的なアダプターとして検討するが、初期実装の必須要件とはしない。

## Project status

Design phase.

The specification is subject to review before implementation.

## Name

Naya means a shed in Japanese — a small place to keep useful tools ready for use.