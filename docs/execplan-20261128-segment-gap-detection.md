# 暗転・無音判定で未解析セグメントを取りこぼさない

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This repository includes `.agent/PLANS.md`, and this document must be maintained in accordance with that file.

## Purpose / Big Picture

Workerは配信のHLS/DASHセグメントを解析し、画面が全面黒（暗転）または無音の状態が閾値（既定30秒）以上続いたときにWebhookでアラートを送る。従来はanalysis interval（既定10秒）ごとに「プレイリスト末尾の1セグメントだけ」を解析しつつ、その長さを連続時間として加算していた。セグメントが2〜5秒だと間のセグメントを一度も見ないまま時間だけが積み上がり、検出が実時間の数倍遅れたり、間に正常なセグメントがあっても連続扱いされる誤判定が起きた。この変更後は、前回解析した位置より後ろの未解析セグメントを古い順にすべて解析するため、連続時間は実際に解析できたメディアの合計になる。取りこぼし（プレイリストから流れ去ったセグメントなど）が起きた場合は連続カウントをリセットしてログに残す。`go test -race ./internal/manifest ./internal/worker` で複数セグメント解析とギャップ処理のテストが通ることで確認できる。

## Progress

- [x] (2026-11-28 09:30Z) 原因を特定し、`Parser.GetNewSegments` と `Worker.analyzeNewSegments` の設計を決めた。
- [x] (2026-11-28 09:30Z) manifest側の実装とテスト（複数/ギャップ/上限/MEDIA-SEQUENCE無し/スライド窓）を追加した。
- [x] (2026-11-28 09:30Z) worker側の実装とテスト（1サイクル複数解析、ギャップでリセット、失敗セグメントのスキップ、Webhook失敗で中断）を追加した。
- [x] (2026-11-28 09:35Z) レビュー指摘（URLのみ一致、Webhook失敗時の中断、失敗セグメントでの停滞、スキップ後のエラー状態維持）を反映した。

## Surprises & Discoveries

- Observation: EXT-X-MEDIA-SEQUENCEが無いプレイリストでは、`Sequence` が窓内インデックスになり、窓が進むと同じセグメントの値が変わる。
  Evidence: `[a,b,c]` で `c` を解析後に `[c,d,e]` が来ると `c` のSequenceが2から0になる。そのためセグメントの同一判定はURLのみで行う。

## Decision Log

- Decision: 新規取得APIは `GetNewSegments(ctx, manifestURL, after *Segment, maxSegments int) (*SegmentBatch, error)` とし、`GetLatestSegment` はパーサ側に残す。
  Rationale: 既存テストと呼び出し互換を保ちつつ、workerのインターフェースだけを置き換えられる。
  Date/Author: 2026-11-28 / Claude

- Decision: 1サイクルの上限は10セグメント。超過時は新しい方を残し、古い分を `Skipped` に加算する。
  Rationale: 長時間停止後に大量ダウンロードして解析ループが詰まることを避けるため。
  Date/Author: 2026-11-28 / Claude

- Decision: ギャップ検出時はアラート未発報のカウンタのみリセットし、発報済みの状態は保持する。
  Rationale: 発報済みの暗転/無音がギャップ中に回復したかは不明で、回復通知は次の正常セグメントで出す方が安全なため。
  Date/Author: 2026-11-28 / Claude

- Decision: 同一セグメントが3回連続で失敗したら、位置を進めてギャップ扱いにする。ただしスキップ後に成功解析が来るまでエラーを返し続け、`alert.segment_error` を維持する。
  Rationale: 壊れたセグメント1つで新しいメディアの監視が止まるのを防ぎつつ、取得障害の通知は消さないため。
  Date/Author: 2026-11-28 / Claude

- Decision: DASHは従来どおり最新1セグメントのみを扱う。
  Rationale: DASH実装は簡易版で、タイムライン全体の列挙は別ユニットの範囲。
  Date/Author: 2026-11-28 / Claude

## Outcomes & Retrospective

暗転・無音の連続時間が実際に解析したセグメントのみで計算されるようになった。DASHの全セグメント列挙は未対応で、今後の課題として残る。

## Context and Orientation

`internal/manifest/manifest.go` はマニフェスト（HLSのm3u8またはDASHのMPD）を取得・解析する。`Segment` はURL・長さ・連番を持つ。`internal/worker/worker.go` の `monitoringMode` が analysis interval ごとに `analyzeNewSegments` を呼び、各セグメントをダウンロードして ffmpeg で解析（`analyzer.AnalyzeSegment`）し、`processBlackDetection` / `processSilenceDetection` で連続時間を加算して閾値超過時にWebhookを送る。

## Plan of Work

`internal/manifest/manifest.go` でHLSのメディアプレイリスト取得を `fetchHLSMediaPlaylist` に切り出し、`GetNewSegments` と `selectNewSegments` を追加する。基準セグメントはURL一致で探し、無ければSequence比較にフォールバックする。`internal/worker/worker.go` では `analyzeLatestSegment` を `analyzeNewSegments` に置き換え、バッチを順に `analyzeSegment` へ渡す。ギャップ時は `resetContinuityOnGap`、同一セグメントの連続失敗は `giveUpOnSegment` で扱う。

## Concrete Steps

リポジトリルートで次を実行する。

    go test -race ./internal/manifest ./internal/worker

期待結果は両パッケージが `ok` になること。

## Validation and Acceptance

`TestAnalyzeNewSegments_AnalyzesAllNewSegmentsInOneCycle` は、2秒の黒セグメントが1サイクルで3つ現れたときに閾値6秒で1回だけ `alert.blackout` が送られることを確認する。`TestAnalyzeNewSegments_GapResetsContinuity` は、シーケンス飛びの前後で連続時間が加算されないことを確認する。`TestGetNewSegmentsHLS*` はmanifest側の選択ロジックを確認する。

## Idempotence and Recovery

テストは何度でも実行できる。問題があれば `GetNewSegments` の呼び出しを `GetLatestSegment` ベースへ戻すことで従来動作に戻せる。

## Artifacts and Notes

`go test -race ./...` が全パッケージで `ok` となることをPR #59で確認した。

## Interfaces and Dependencies

`manifest.Parser.GetNewSegments(ctx context.Context, manifestURL string, after *Segment, maxSegments int) (*SegmentBatch, error)` と `manifest.SegmentBatch{Segments []*Segment; Skipped uint64}`。worker側の `ManifestParser` インターフェースは `GetLatestSegment` の代わりに `GetNewSegments` を要求する。
