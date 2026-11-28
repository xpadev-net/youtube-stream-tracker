# ステータス更新の原子化と作成時の競合制御 (U6)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

## Purpose / Big Picture

worker は gateway の内部 API (`PUT /internal/v1/monitors/:monitor_id/status`) に phase と統計 (総セグメント数、ブラックアウト数など) を報告する。従来は phase を書いた後に informer キャッシュ (最大 1 イベント遅れ) から統計を読み、全カウンタを書き戻していたため、古いキャッシュでカウンタが巻き戻ることがあった。また `POST /api/v1/monitors` の上限 (`MAX_MONITORS`) と同一 URL の重複チェックもキャッシュ参照だったため、並行リクエストで上限超過や二重作成が起きた。この変更後は、報告は 1 回の live 取得と 1 回の条件付き書込みで原子的に適用され、並行 POST でも上限と重複が守られる。

## Progress

- [x] 2026-11-28 `Store.ReportStatus` / `StatsReport` を追加し、`UpdateMonitorStatus` を置き換え
- [x] 2026-11-28 `Store.Create` に `MaxActive`、mutex、pending 保持、スナップショット判定を追加
- [x] 2026-11-28 競合テスト (`-race`) を追加
- [ ] 複数レプリカ対応 (Lease 等) は対象外。必要になれば別計画で扱う

## Surprises & Discoveries

重複判定のハッシュラベル検索は、正規化導入前に余計なクエリ付きで保存された monitor を拾えない。そのため判定を stream URL の identity (YouTube watch URL なら動画 ID) の比較に変えた。active な monitor は `MAX_MONITORS` で有界なので走査コストは小さい。

## Decision Log

- Decision: 上限・重複チェックと作成を `Store.createMu` (プロセス内 mutex) で直列化する。
  Rationale: CR 名は乱数 ID のため Kubernetes 側では重複を防げない。単一レプリカ前提なら mutex が最小の解。複数レプリカでは超過が起こり得ることを README に明記した。
- Decision: 作成後は informer キャッシュへの反映を最大 5 秒待ってから mutex を解放し、タイムアウトや context キャンセルで反映前に返る場合に備えて `pending` (id と identity、TTL 1 分) を保持してチェックに含める。
  Rationale: キャッシュ遅延でも次の Create が古いスナップショットで通過しないようにするため。キャッシュ反映を確認した時点で pending は削除し、削除済み monitor が置換作成を妨げないようにする。
- Decision: チェックは phase ごとの個別 index 参照ではなく、キャッシュ全体の単一スナップショットで行う。
  Rationale: 参照の合間に scheduled から initializing へ遷移する monitor を取りこぼさないため。
- Decision: stats は送られたフィールドのみ上書きし、phase 判定と同じ object version で書く。書込み失敗は握りつぶさず 500 を返す。
  Rationale: 部分報告で他のカウンタを壊さないため、worker にリトライさせるため。

## Outcomes & Retrospective

並行 Create (上限、同一 URL)、ReportStatus の部分上書きと拒否時の非書込み、旧クエリ付き URL の重複検出をテストし、`go test -race ./...` が通る。残課題は複数レプリカ対応と、終端 CR の保持期間 (U10)。

## Context and Orientation

`internal/k8s/store/store.go` が StreamMonitor カスタムリソースの読み書きを担い、読み取りは informer キャッシュ、書込みは API サーバへ直接行う。`internal/api/handlers.go` の `CreateMonitor` と `UpdateMonitorStatus` が呼び出し元。

## Plan of Work

`ReportStatus` を追加してハンドラを置換し、`Create` に上限・重複・pending を実装し、テストと README を更新する。

## Validation and Acceptance

`go test -race ./internal/k8s/... ./internal/api/...` が通る。特に `TestCreateConcurrentRespectsMaxActive` (12 並行・上限 3 で作成 3 件)、`TestCreateConcurrentSameURLCreatesOnce` (8 並行で作成 1 件)、`TestReportStatus*` を確認する。
