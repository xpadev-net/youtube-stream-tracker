YouTube Stream Tracker
======================

軽量な YouTube ライブ監視サービスのリポジトリです。主な目的はライブ配信の映像/音声の健全性を監視し、問題発生時にWebhookで通知することです。

- コンポーネント: API Gateway（REST API）, Worker（ストリーム監視プロセス）, `StreamMonitor` Kubernetes CRD（状態の永続化。Postgres 等の外部 DB はありません）, Webhook 配信
- 言語: Go
- コンテナ: Docker / docker-compose / Helm マニフェストを含む
- 主なユースケース: モニタの登録 → Kubernetes 上に Worker Pod が立ち上がりストリームを監視 → 異常を検知したら Webhook 送信

主なファイル
- `cmd/gateway/main.go` - API Gateway のエントリポイント（HTTP サーバ、`StreamMonitor` ストア、Kubernetes リコンシリエータ）
- `cmd/worker/main.go` - Worker のエントリポイント（個別監視ジョブ）
- `internal/worker/worker.go` - Worker の主要ロジック（待機→監視→解析→Webhook 送信）
- `internal/api/handlers.go` - Gateway の HTTP ハンドラ（モニタ作成、取得、停止、内部ステータス更新）
- `internal/config/config.go` - 環境変数からの設定読み込み（必須項目を含む）
- `internal/webhook/webhook.go` - Webhook の署名/送信と再試行ロジック
- `internal/model/model.go` - モニタのドメインモデルとデフォルト設定
- `helm/stream-monitor/crds/streammonitor-crd.yaml` - `StreamMonitor` カスタムリソース定義
- `internal/k8s/store/store.go` - `StreamMonitor` を読み書きする informer ベースのストア
- `docker-compose.yaml`, `Dockerfile.*`, `helm/` - デプロイやローカル起動に関する定義

クイックスタート（ローカル、Docker Compose）
1. 前提条件: Gateway は起動時に Kubernetes API サーバへ接続し、`StreamMonitor` カスタムリソースを list/watch します。あらかじめ到達可能な Kubernetes クラスタ（`kind` 等でも可）を用意し、`kubectl apply -f helm/stream-monitor/crds/streammonitor-crd.yaml` で CRD を導入し、Gateway プロセスから `~/.kube/config`（`KUBECONFIG` 環境変数でパス変更可）または `IN_CLUSTER=true` でクラスタ内 ServiceAccount を使って認証できるようにしてください。CRD が未導入のクラスタでは `GET /readyz` が失敗し続けます。
2. 環境変数を用意します（最低限）:
   - Gateway: `API_KEY`、`INTERNAL_API_KEY`、`WEBHOOK_SIGNING_KEY`、`NAMESPACE`（`StreamMonitor` を作成する namespace。既定は `default`）
   - Worker（個別起動時）: `MONITOR_ID`、`STREAM_URL`、`CALLBACK_URL`、`INTERNAL_API_KEY`、`WEBHOOK_URL`、`WEBHOOK_SIGNING_KEY`
3. docker-compose を利用する場合:
   - `docker-compose up --build` で Gateway / Worker を立ち上げます（compose ファイルを確認してください）。データベースはありません。手順 1 の Kubernetes クラスタ・CRD・kubeconfig は別途用意する必要があります。
4. Gateway が起動したらヘルスチェック:
   - `GET /healthz` と `GET /readyz` を確認します（`/readyz` は `StreamMonitor` の informer キャッシュが同期済みであることを確認します）。

API（外部）
- Base: `/api/v1` （`API_KEY` による認可が必要）
- POST `/api/v1/monitors` - モニタ作成
  - Body 例:
    ```json
    {
      "stream_url": "https://www.youtube.com/watch?v=VIDEO_ID",
      "callback_url": "https://example.com/internal-callback",
      "config": { /* 任意 */ },
      "metadata": {"key": "value"}
    }
    ```
  - 予約（スケジュール）監視: `config.scheduled_start_time`（予定開始時刻、RFC3339）が `SCHEDULE_LEAD_TIME`（既定 10 分）より先の場合、Worker Pod は作成されず `status: "scheduled"` で受け付けます。開始時刻の `SCHEDULE_LEAD_TIME` 前になると Gateway が自動的に Pod を作成して `initializing` へ遷移します（追加の API 呼び出しは不要）。開始時刻がリード時間以内なら従来どおり即時に Pod を作成します。
  - `config.scheduled_end_time`（予定終了時刻、RFC3339、任意）: 配信が一度も開始されないまま `scheduled_end_time` ＋ 許容時間（`GATEWAY_RECONCILE_TIMEOUT`、なければ `RECONCILE_TIMEOUT`、既定 30 秒）を過ぎた予約は、Gateway が次回の定期再整合（`RECONCILE_INTERVAL`）で自動的に `stopped` にし、Pod を削除して `monitor.error`（`reason: "reservation_abandoned"`）の Webhook を送信します。配信が既に `monitoring` の監視は `scheduled_end_time` では停止されません（配信終了は従来どおり Worker が検知します）。`PATCH`（`callback_url`/`config`）は `scheduled`（予約中）の監視のみ可能で、稼働中の監視には 409 `MONITOR_NOT_PATCHABLE` を返します（Worker の設定は Pod 作成時に固定されるため）。
- GET `/api/v1/monitors` - モニタ一覧
- GET `/api/v1/monitors/:monitor_id` - 単一取得
- DELETE `/api/v1/monitors/:monitor_id` - 停止

内部 API（Worker → Gateway）
- Base: `/internal/v1` （`X-Internal-API-Key` 必須。worker には `INTERNAL_API_KEY` から導出した monitor 単位のトークン `HMAC-SHA256(INTERNAL_API_KEY, "monitor-token:"+monitor_id)` が Pod の `INTERNAL_API_KEY` 環境変数として渡され、他 monitor 宛ては 401。マスターキーでの内部API呼び出しは既定で拒否します（`ALLOW_LEGACY_INTERNAL_KEY=false`）。**アップグレード時の注意**: monitor 単位トークン導入前に起動した worker Pod がまだ動いている場合は、それらが 401 になるため、一時的に `ALLOW_LEGACY_INTERNAL_KEY=true`（Helm: `gateway.allowLegacyInternalKey=true`）にしてアップグレードし、旧 worker が全て入れ替わったら false に戻してください。ConfigMap 変更時は Helm が Gateway を自動再起動します。旧バージョンからのローリングアップグレード中に新 worker のコールバックが旧 Gateway で 401 になるのを避けたい場合は、まず `LEGACY_WORKER_INTERNAL_KEY=true`（Helm: `gateway.legacyWorkerInternalKey`。`ALLOW_LEGACY_INTERNAL_KEY=true` も同時に必要で、組み合わせが不正な場合は Gateway が起動時にエラーにします）でアップグレードし、全 Gateway が新版になってから false に戻します。マスターキーを渡された worker が全て入れ替わるまで `ALLOW_LEGACY_INTERNAL_KEY` は true のままにします）
- PUT `/internal/v1/monitors/:monitor_id/status` - Worker がステータス/統計を更新するために使用します。更新は現在のフェーズに対する条件付き書き込みで、`completed` / `stopped` / `error` は最終状態として上書きされず、フェーズは後退しません（`initializing` → `waiting` → `monitoring`）。拒否された場合は `409`（`code: PHASE_REJECTED`）を返し、Worker はこれを受けて停止します。
  - CRD の `status.phaseTransitionTime`（フェーズ遷移時刻）が追加されました。既存クラスタでは `helm upgrade` は CRD を更新しないため、`kubectl apply -f helm/stream-monitor/crds/streammonitor-crd.yaml` を実行してください。未更新でも動作は従来どおりで（フィールドは API サーバに破棄され、遷移時刻に基づく保護だけが無効になります）、既存の CR はそのまま使えます。

Webhook 仕様
- 署名: `X-Signature-256: sha256=<hex>` と `X-Timestamp` ヘッダを付与します。検証用ロジックは `internal/webhook/VerifySignature` を参照してください（タイムウィンドウは 5 分）。
- 送信は再試行を含む堅牢な実装で、最終的に失敗した場合は Worker を終了方向に遷移させる動作があります（`internal/webhook` と `internal/worker` を参照）。

主要な設定（抜粋）
- Gateway 側必須環境変数: `API_KEY`, `INTERNAL_API_KEY`, `WEBHOOK_SIGNING_KEY` (`internal/config/config.go` を参照)
- Worker 側必須環境変数: `MONITOR_ID`, `STREAM_URL`, `CALLBACK_URL`（`internal/config/config.go` を参照）
- Gateway の予約関連: `SCHEDULE_LEAD_TIME`（予約を Pod 化するリード時間、Go duration、既定 `10m`、Helm では `monitoring.scheduleLeadTime`）、`RECONCILE_INTERVAL`（定期再整合の間隔、既定 `5m`。`RECONCILE_INTERVAL=0` で定期再整合を無効にすると、期限切れ予約の自動停止は起動時の再整合でのみ行われます。予約の昇格チェックは `RECONCILE_INTERVAL`（0 以下なら 1 分）を `SCHEDULE_LEAD_TIME/2` で頭打ちにし、最小 1 秒とした間隔で動作）、`GATEWAY_RECONCILE_TIMEOUT` / `RECONCILE_TIMEOUT`（`scheduled_end_time` 超過の許容時間を兼ねる）
- 終了済み監視の自動削除: `TERMINAL_RETENTION`（`completed` / `stopped` / `error` の StreamMonitor を `status.phaseTransitionTime` から何時間後に削除するか。Go duration、既定 `168h`＝7日、`0` で無効、Helm では `monitoring.terminalRetention`。Go の duration に `d` 単位はないため日数は時間で指定）。`phaseTransitionTime` が無い（旧バージョンで作られた）終了済み監視は、GC が最初に観測した時刻を `phaseTransitionTime` として記録し、そこから保持期間が経過すると削除されます（旧監視を残したい場合は `0` で自動削除を無効化してください）。削除すると API からも取得できなくなります。実行間隔は保持期間の半分（最大 10 分）です。
- Gateway の HTTP/ネットワーク: `TRUSTED_PROXIES`（`X-Forwarded-For` を信頼するリバースプロキシの IP/CIDR のカンマ区切り。既定は空 = 誰も信頼せず、クライアント IP は TCP 接続元。Ingress 配下では設定しないとレート制限が全クライアントで共有されます。Helm では `gateway.trustedProxies`）、`READ_HEADER_TIMEOUT`（リクエストヘッダ読み取りタイムアウト、既定 `10s`。Slowloris 対策）、`READ_TIMEOUT` / `WRITE_TIMEOUT` / `SHUTDOWN_TIMEOUT`（既定 `30s`）
- 環境変数の検証: 不正な値（`MAX_MONITORS=abc`、単位なしの duration `RECONCILE_INTERVAL=5`、範囲外の値など）は黙って既定値にせず、変数名付きのエラーで起動に失敗します。空文字／未設定は既定値です。Duration は `30s` / `5m` のように単位付き（`0` のみ単位なし可）で指定し、`MAX_MONITORS` と `PORT` は正の値、各 duration は 0 以上（Worker の間隔系は正の値）が必要です。
- 作成時の競合制御: `MAX_MONITORS` の上限チェックと同一 URL の重複チェックは gateway プロセス内の mutex で直列化し、作成後に informer キャッシュへ反映されるまで待ってから解放します。**gateway は単一レプリカ前提**です（複数レプリカでは超過・二重作成が起こり得ます。Lease 等による対応は別途検討）。重複判定は保存済み URL を正規化して比較するため、正規化導入前に余計なクエリ付きで保存された monitor も検出します。worker のステータス報告（phase + stats）は live 取得 1 回の条件付き書込みで、送られたフィールドのみ上書きします。
- FFmpeg/yt-dlp 等の外部実行バイナリは環境変数でパスを指定できます（デフォルトは `ffmpeg`, `ffprobe`, `yt-dlp`, `streamlink`）

開発者向け
- ビルド: `go build ./...` または個々のバイナリを `go build ./cmd/gateway` 等で作成
- テスト: `go test ./...`（パッケージ単位でも可）
- 依存管理: `go.mod` / `go.sum` を使用
- ログ: JSON ログ（`internal/log`）

運用/デプロイ
- Kubernetes 環境での実行を想定しており、`internal/k8s` にリコンシリエータと Pod 作成ロジックがあります。`helm/` ディレクトリには Helm チャートの雛形が含まれています。
- コンテナイメージは `Dockerfile.gateway`, `Dockerfile.worker` などで定義済みです。

## セキュリティ硬化 (Pod / Docker / Helm)

- Worker Pod: `automountServiceAccountToken: false`、`seccompProfile: RuntimeDefault`、非 root (UID 1000)、読み取り専用ルート FS、capabilities 全 drop、`ephemeral-storage` の request/limit を設定します。
- Gateway Deployment: 非 root (UID 65532)、`seccompProfile: RuntimeDefault`、読み取り専用ルート FS、capabilities 全 drop。Gateway / webhook-demo / worker の各 Dockerfile も非 root で動作します。
- Dockerfile: ベースは `alpine:3.22`。worker の yt-dlp / streamlink は `--build-arg YT_DLP_VERSION=... STREAMLINK_VERSION=...` でバージョン固定されています。`.dockerignore` で `.git` / `docs` 等をビルドコンテキストから除外しています。
- RBAC: 実際に使わない `secrets get` と `pods/log` を削除しました。
- `UNSAFE_ALLOW_PRIVATE_OUTBOUND=true`: webhook / 配信 URL のプライベート・ループバック宛て検証を無効化する kind e2e 専用の環境変数です。**本番では使用禁止**で、`ENVIRONMENT=production` の gateway はこの変数が立っていると起動を拒否します。Helm では `gateway.environment`（既定 `production`）が `ENVIRONMENT` になり、`gateway.extraEnv` に `UNSAFE_*` を入れて production のままレンダリングすると `helm` がエラーにします。e2e は `--set gateway.environment=e2e` と `gateway.extraEnv` で明示的に有効化します。
- NetworkPolicy (任意): `networkPolicy.enabled=true` で worker Pod の ingress を全拒否し、egress を DNS / gateway (8080) / 公開インターネット (80, 443。プライベート・リンクローカル帯は除外) に限定します。除外 CIDR は `networkPolicy.extraExceptCidrs`、DNS の場所は `networkPolicy.dnsNamespace` / `dnsPodLabels` で調整できます。NetworkPolicy を強制する CNI が必要です。プロキシ経由で外部へ出す場合はプロキシ宛ての許可を別途追加してください。
