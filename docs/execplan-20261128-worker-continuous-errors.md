# Workerの継続エラー処理を改善する（webhook失敗で監視を消さない／恒久エラーで終了する）

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This repository includes `.agent/PLANS.md`, and this document must be maintained in accordance with that file.

## Purpose / Big Picture

Worker（`cmd/worker` が起動し `internal/worker/worker.go` が実装する、1つの配信を監視するPod内プロセス）には、エラーが続いたときの扱いに問題があった。第一に、Webhook送信が約7秒（1+2+4秒のバックオフ）で全て失敗すると監視ジョブを丸ごと削除していたため、受信側の短い障害で監視が消えた。第二に、待機モードは動画が削除・非公開になっても `IsStreamLive` の失敗を無限に繰り返し、Podが枠（slot）を占有し続けた。第三に、監視開始時の `GetManifestURL` は1回失敗しただけでerror遷移した。第四に、セグメントエラー通知を一度送ると配信終了の再判定をしなかった。

この変更後は、Webhookが失敗しても監視は継続し、未送信イベントはバックグラウンドで順序を保って再送される。待機中・監視開始時の取得失敗は指数バックオフで再試行され、恒久エラー（動画削除/非公開）の連続、または一定時間成功なしが続くと `monitor.error` を送ってerror遷移し、枠を解放する。`go test -race ./internal/worker ./internal/ytdlp` で各分岐のテストが通ることで確認できる。

## Progress

- [x] (2026-11-28 09:40Z) 方針決定（PM判断: webhook失敗では監視を削除せず、長めの指数バックオフ再送で監視継続）。
- [x] (2026-11-28 09:40Z) `internal/ytdlp` に恒久エラー判定（`ErrPermanent` / `IsPermanentError`）を追加。`GetManifestURL` でも恒久エラー時はstreamlinkにフォールバックしない。
- [x] (2026-11-28 09:40Z) `internal/worker/outbox.go` に順序保証付き再送キューを追加し、`sendWebhook` から端末削除処理を除去。
- [x] (2026-11-28 09:40Z) `internal/worker/failures.go` に連続失敗トラッカーと初回マニフェスト取得リトライを追加。waitingModeに適用。
- [x] (2026-11-28 09:40Z) セグメントエラー後の定期的な配信状態再判定、`transitionToError` での `monitor.error` 送信を追加。
- [x] (2026-11-28 09:40Z) テスト（`continuous_error_test.go`, ytdlpテスト）と `docs/requirements.md` の更新。
- [x] (2026-11-28 09:50Z) PRレビュー指摘（manifest恒久エラー伝播、segmentアラート欠落、outbox期限チェック、docs欠落）を反映。

## Surprises & Discoveries

- Observation: `GetManifestURL` はyt-dlpのstderrを捨ててstreamlinkへフォールバックしていたため、恒久エラー印が失われた。
  Evidence: レビュー指摘。stderrを判定して `ErrPermanent` を返し、フォールバックを行わないよう修正した。

- Observation: セグメントエラー通知の送信済みフラグと配信状態チェック済みの記録を同一フラグで扱うと、通知前の状態チェック失敗で通知が欠落する。
  Evidence: レビュー指摘。`segmentAlertSent` を分離し、通知前の失敗は30秒後に再試行する。

## Decision Log

- Decision: Webhook送信失敗で監視を削除しない。最初の送信は同期で行い（`Sender.Send` が4回試行）、失敗したイベントはWorker内のoutboxで30秒から最大5分の指数バックオフで再送する。1イベントの寿命は1時間で、超過分はエラーログに記録して破棄する。
  Rationale: 受信側の短い障害で監視が失われるのを避けるため。正常時は従来どおり同期送信なので既存の挙動とテストは変わらない。
  Date/Author: 2026-11-28 / Claude（PM判断をユーザー委任に基づき確定）

- Decision: outboxに未送信イベントがある間は後続イベントも後ろに積む。キュー上限は200件。終了時は最大20秒で各イベントに最後の送信を1回試みる。
  Rationale: 受信側でイベント順序（開始→アラート→回復）を保つため。
  Date/Author: 2026-11-28 / Claude

- Decision: 恒久エラー（動画削除/非公開など）が3回連続、または失敗が30分続いたらerror遷移し `monitor.error`（`reason`付き）を送る。一時エラーは5秒から最大2分のバックオフ。
  Rationale: 一度の誤判定で終了しないよう3回連続を要求しつつ、枠の永続占有を防ぐため。
  Date/Author: 2026-11-28 / Claude

- Decision: 内部の terminate API は残すが、Workerからはwebhook失敗では呼ばない。旧計画 `docs/execplan-20260203-webhook-dash-shutdown.md` のWebhook失敗時削除の部分はこの計画で置き換える。
  Rationale: 要件変更（`docs/requirements.md` 4.4）に合わせるため。
  Date/Author: 2026-11-28 / Claude

## Outcomes & Retrospective

実装・テスト・ドキュメント更新が完了した。実クラスタでの結合確認は未実施。Webhook受信先を落としたまま監視が続き、復旧後に未送信イベントが順序どおり届くことが確認項目。
