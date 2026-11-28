# 配信解析経路のe2eテスト（偽HLS配信）

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This repository includes `.agent/PLANS.md`, and this document must be maintained in accordance with that file.

## Purpose / Big Picture

kind e2e smoke (#78) はPod/フェーズまでを検証するが、HLS解析（暗転・無音検知、終了検知、webhook配信）は実YouTubeに依存するため検証できなかった。この変更でクラスタ内に偽のライブHLS配信（通常→暗転→無音→通常→ENDLIST）と署名検証付きwebhook受信器を置き、実gateway＋実workerに解析させ、`stream.started` → `alert.blackout` → `alert.blackout_recovered` → `alert.silence` → `alert.silence_recovered` → `stream.ended` が順に届くことをCI（`hls-analysis`ジョブ）で確認する。ローカルでは `test/e2e/hls/fixture_server.py` と実workerバイナリで同じ流れを再現できる。

## Progress

- [x] (2026-11-28 12:10Z) 偽HLSサーバ/受信器を実装し、ローカルのworkerで全イベントの順序を確認した。
- [x] (2026-11-28 12:14Z) `hls.sh`、派生イメージ作成スクリプト、`hls-analysis`ジョブ、`UNSAFE_ALLOW_PRIVATE_OUTBOUND`、helm `gateway.extraEnv` を追加した。
- [ ] kind上のCI通過を確認する。

## Surprises & Discoveries

- Observation: AAC音声の先頭遅延で映像より約0.2秒早く音声が始まり、セグメント長が約2.2秒になって暗転比率が0.9を下回り、暗転と判定されなかった。
  Evidence: `ffprobe` のduration 2.198s、blackdetectの合計1.9s（比率0.86）。`-tune zerolatency -bf 0 -muxdelay 0 -muxpreload 0` で2.008s/1.9s（0.946）になり解決。

## Decision Log

- Decision: yt-dlp/streamlinkはworkerイメージ内の偽スクリプトに差し替え（`YTDLP_PATH`は設定で変更可能なため本番コード変更不要）。
  Rationale: 本番コードの変更を最小にするため。
  Date/Author: 2026-11-28 / Claude

- Decision: プライベートIP検証の無効化は環境変数 `UNSAFE_ALLOW_PRIVATE_OUTBOUND=true`（厳密に`true`のみ）でのみ行い、起動時にWARNを出す。gatewayはhelmの`gateway.extraEnv`（既定は空）、workerは派生イメージのENVで与える。
  Rationale: クラスタ内のwebhook/HLSはすべてプライベートIPでSSRF検証に弾かれる。公開IPは使えないため、e2e専用のスイッチが必要。既定動作は変えない。
  Date/Author: 2026-11-28 / Claude

- Decision: 派生イメージは `docker build` ではなく `docker create/cp/commit` で作る。
  Rationale: setup-buildxのdocker-containerビルダはローカルにloadしたイメージをFROMにできないため。
  Date/Author: 2026-11-28 / Claude

- Decision: HLSテストは別ジョブ（defaultモードのみ）にし、NetworkPolicyモードでは実行しない。
  Rationale: NetworkPolicyはワーカーからプライベートレンジへのegressを塞ぐため、クラスタ内フィクスチャに到達できない。
  Date/Author: 2026-11-28 / Claude

## Outcomes & Retrospective

CI結果確認後に記載する。

## Context and Orientation

`test/e2e/hls.sh`（シナリオ）、`test/e2e/hls/`（フィクスチャ: `fixture_server.py`, `fixture.yaml`, `fake-*.sh`, `build-worker-image.sh`）、`.github/workflows/e2e.yml`（`hls-analysis`ジョブ）、`internal/validation/url.go`（上書きスイッチ）。

## Plan of Work

フィクスチャPod（workerイメージのffmpeg/python3を流用）をデプロイし、helmでgateway/workerを導入、`check_interval_sec=1`・閾値4秒でモニターを作成して、受信器の`/events`をポーリングして検証する。

## Concrete Steps

    test/e2e/hls/build-worker-image.sh   # 派生イメージ作成
    test/e2e/hls.sh                      # kindクラスタ上で実行

## Validation and Acceptance

6種のイベントが順序どおりに届き、payload（stream_url、継続秒数≥4、終了理由endlist_detected）が正しく、モニターが`completed`になること。

## Idempotence and Recovery

名前空間`sm-e2e-hls`を作り直せば再実行できる。失敗時は`e2e-artifacts/`にログ・イベントを残す。

## Artifacts and Notes

`go test ./internal/validation/` に上書きスイッチの単体テストがある。

## Interfaces and Dependencies

環境変数 `UNSAFE_ALLOW_PRIVATE_OUTBOUND`、helm値 `gateway.extraEnv`、`E2E_HLS_URL`（偽yt-dlpが返すマニフェストURL）。
