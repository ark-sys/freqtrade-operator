# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versioning follows
[Semantic Versioning](https://semver.org/).

For this project specifically: a **major** bump means an existing CRD's
served version drops support for something it previously accepted (e.g. the
`v1beta1` `TradeBot` no longer accepting Job-mode specs would be major if
`v1alpha1` weren't still served unchanged alongside it), or a CRD/served
version is removed outright. A **minor** bump means a new CRD, a new served
API version, or a new backward-compatible field or capability. A **patch**
bump is a bug or security fix with no API surface change.

Tagging `vX.Y.Z` on `main` is what publishes a release: `.github/workflows/release.yml` pushes
`ghcr.io/ark-sys/freqtrade-operator:vX.Y.Z` **and moves `:latest`**, signs the image, and attaches
`install.yaml`, the CRD tarball and the SBOM to the GitHub Release; `helm-release.yml` publishes the
matching chart. Pushes to `main` without a tag only produce a `vYYYYMMDD-<sha>` dev image and never
move `:latest`. Pin deployments to a release tag. `make changelog-draft` lists commits since the last
tag as a starting point for the next section - a draft aid, not a substitute for reading what changed.

## [Unreleased]

## [0.2.0] - 2026-12-29

### Fixed
- `ConfigDrift` clears once the bot's pod runs the new config. Under `spec.updateStrategy: Manual` it stayed `True` after
  `kubectl rollout restart`, and so did `freqtrade_operator_config_drift`, which looked as if the bot needed another
  restart. The opposite was wrong as well: if you restarted a bot and then went back to its earlier config, the condition
  said `False` while the bot still ran the other one. The condition now follows what the pod runs, whatever restarted it.
  [Config changes and restarts](docs/usage.md#config-changes-and-restarts) has the two cases the operator can't tell.
  Setting `Auto` no longer restarts a bot that already runs the current config.
  To keep track, the operator reads the bot's pod, for which it already had the permission, and once a bot's config
  changes, it writes the annotation `freqtrade.io/running-config` on the bot's `StatefulSet`.
  The upgrade doesn't restart any bot. A `ConfigDrift` that a restart has already cured clears with it. But if you
  restarted a bot and then took the change back before the upgrade, 0.1.3 has left no trace of that, and the condition
  goes on saying `False`. Restart such a bot once to be sure. Going back to 0.1.3 can restart a bot that was restarted
  under `Manual` and set to `Auto` later, because 0.1.3 writes the current hash on its pod template again.
- A bot with `spec.state: Stopped` is also stopped while the operator can't reconcile it, because its `Strategy` or
  `TradeBotConfig` is missing or the config is invalid. It traded on, and `StateReconciled` could still say `True`. As
  before, the first poll that finds it running gets it stopped, and again once per poll until it stays stopped. `Ready`,
  the events and the retries report the problem as they did. If the `TradeBotConfig` or the Secret with the API credentials
  is gone, the operator now talks to a `Stopped` bot with the credentials from the config it last rendered. So `BotReachable`
  and `freqtrade_bot_up` say what that bot does, where they reported it as down. A bot that should be `Running` is still
  reported as down then. Starting still waits for a reconcile that succeeds.
- `StateReconciled` tells the truth about a bot that should be `Running`. When a poll finds it stopped, the condition is
  `False` with the new reason `BotNotRunning`, and `BotUnreachable` when a poll can't reach it. It used to stay `True` in both
  cases until something else about the bot changed. If the operator tried to start the bot and that failed, the condition
  goes on saying so. A new bot also kept `BotUnreachable` after a poll had reached it. With
  `spec.introspection.enabled: false` the condition no longer keeps its last value.
  Nothing about starting changes. A bot that comes back stopped after a pod restart is still not started because of that:
  the operator can't tell it from one that somebody stopped by hand. Set `initial_state: running` in its
  `TradeBotConfig` for that, see [Bot state control](docs/usage.md#bot-state-control).
- A paused bot no longer loses its status. The CRD didn't allow the state `paused`, so the API server refused everything a
  poll had found, and `status.bot`, `BotReachable` and `StateReconciled` stayed at what they were before the pause.
  With `spec.state: Stopped` a paused bot is now stopped. With `Running` it is left paused, and `StateReconciled`
  says `False` with the reason `BotNotRunning`. Any other word freqtrade may report, such as `reload_config`, is stored as
  `unknown` and quoted in `status.bot.lastPollError`. With `Running` the operator leaves such a bot alone, too.
  This needs the new CRDs. `helm upgrade` doesn't install them, see
  [Upgrading the CRDs themselves, via Helm](docs/upgrading.md#upgrading-the-crds-themselves-via-helm). Without them a
  paused bot's status goes on being refused. Don't run 0.1.3 or older with the new CRDs for longer than the upgrade
  takes, and mind that when you roll back: with them it sees that a bot is paused, and starts it at the next reconcile.
- A write to a `TradeBot`'s status as `v1alpha1` no longer sets `spec.state: Stopped` back to `Running`. The API server
  keeps the spec in such a write, but in its `v1alpha1` form, which had lost the state. The operator writes the status as
  `v1beta1`, so this took another client. `v1alpha1` now shows a stopped bot with the annotation
  `freqtrade.io/v1beta1-spec-state: Stopped`. It isn't stored, and `v1beta1` doesn't have it. Other `v1alpha1` writes to a
  stopped bot are still refused.

### Added
- `freqtrade_bot_paused`, a gauge that is `1` for a paused bot. `freqtrade_bot_state` stays `0` for one. The Grafana
  dashboard shows both.
- `kubectl get tradebots` has a `STATE` column with what freqtrade reports, next to `PHASE`, which is about the pod.

## [0.1.3] - 2026-12-28

**Before upgrading, look for `TradeBotConfig`s with `use_order_book: false` on Binance futures.** Their bots
only run today because the operator wrote `true` instead (see below). With `false`, freqtrade refuses to start
there: `Ticker pricing not available for Binance.` In freqtrade 2026.8 that goes for `binance` and `binanceusdm`
with `trading_mode: futures`, and for `modetrade`. Under `spec.updateStrategy: Auto` the upgrade itself takes such
a bot down, under `Manual` the next restart of its pod does. A new `Backtest` with such a config fails as well.

Set `use_order_book: true` in both `entry_pricing` and `exit_pricing` before you upgrade. The bot runs with that
today, so it doesn't restart. Removing the field is not enough, because freqtrade takes a missing one as `false`.
This lists every config that says `false`, with its exchange and trading mode:

```bash
kubectl get tradebotconfigs -A -o json | \
  jq -r '.items[] | select([.spec.entry_pricing, .spec.exit_pricing] | any(.use_order_book == false)) | "\(.metadata.namespace)/\(.metadata.name): \(.spec.exchange.name) \(.spec.bot.trading_mode // "spot")"'
```

### Fixed
- `use_order_book: false` in a `TradeBotConfig`'s `entry_pricing` or `exit_pricing` is rendered as `false`.
  It came out as `true`, so the bot priced its orders off the order book although it was told not to. Only
  configs that set it to `false` change. Under `spec.updateStrategy: Auto` their bots restart once. Under
  `Manual` they report `ConfigDrift` and keep the old pricing until their pod restarts, for whatever reason.
  The condition stays `True` after that restart. It clears when you set `spec.updateStrategy: Auto`, which
  restarts the bot itself. `order_book_top` is still written next to `false`, and freqtrade ignores it then.
- `freqtrade.io/preserve-data: "true"` on a `TradeBot` and `spec.results.retentionPolicy: Retain` on a
  `Backtest` now keep the PVC when the object is deleted in the foreground (`kubectl delete
  --cascade=foreground`, and the way GitOps tools often delete). The PVC had an owner reference until the
  finalizer removed it, but a foreground deletion starts with everything that has one, so the data was
  gone by then. A PVC to keep no longer has an owner reference at all. The upgraded operator removes the
  ones earlier versions set as soon as it starts, without restarting any bot. Removing the annotation sets
  the reference again as soon as the bot's config renders. Delete the bot before that, and the PVC stays
  behind for you to delete, see [Production checklist](docs/operations.md#production-checklist).
- `kubectl delete --cascade=orphan` on a `TradeBot` leaves its PVC, `StatefulSet` and the rest behind. Now and
  then the operator took a bot for a live one while Kubernetes was already detaching them, attached them again,
  and they were deleted with the bot. The operator now checks for a deletion before it applies anything. If it
  is working on the bot at the very moment you delete it, for example because you just changed it, that can still
  happen. Use `freqtrade.io/preserve-data: "true"` for data you need. As with every deletion, the operator scales
  the `StatefulSet` to 0 first, so the bot itself doesn't go on trading.
- A new, changed or deleted `FreqUI` always reaches the `TradeBot`s it references. If the event came a
  moment before the operator's list of `FreqUI`s was up to date, a running bot was reconciled with the old
  list and then left alone. Its `NetworkPolicy` and `CORS_origins` lacked the new `FreqUI`, or kept a
  deleted one, until something else about the bot changed. Restarting the operator puts such a bot right,
  and so does the upgrade. Its config changes with that: under `spec.updateStrategy: Auto` the bot restarts
  once, under `Manual` it reports `ConfigDrift`, and the new `CORS_origins` apply once its pod restarts.
  This fix doesn't restart bots that already have the right list.
- A `TradeBot` that is created with the operator's finalizer already in its manifest and deleted right away no longer
  stays in `Terminating`.
- A bot with `spec.state: Stopped` is stopped again after its pod restarts, as documented. The operator didn't
  notice that the bot was back, so one with `initial_state: running` went on trading, while `StateReconciled` still
  said `True`. Now the first poll that finds it running gets it stopped, and again once per poll until it stays
  stopped. It trades until that poll, see [Bot state control](docs/usage.md#bot-state-control). The upgrade also stops
  the ones that are trading now. The docs said that a stopped bot still closes its open trades. It doesn't, because
  freqtrade leaves them alone until the bot runs again.
  Bots that should be `Running` are treated as before, also when you stopped one by hand: the operator starts it
  again whenever it next reconciles it, for example after a restart of the operator.
- A `TradeBot` with `spec.state: Stopped` can be changed and started again. The webhook refuses `v1alpha1` writes to
  such a bot, because they would set it back to `Running`, but it refused `v1beta1` writes as well. So `Running` was
  denied like any other change, and a bot created as `Stopped` never got a pod, because the operator couldn't add
  its finalizer. After the upgrade such a bot gets its pod. A `v1beta1` change that a GitOps tool has kept retrying
  goes through too, and if it says `Running`, the bot starts trading.

## [0.1.2] - 2026-12-23

**Upgrading restarts every `TradeBot` pod once**, several at the same time, `spec.updateStrategy: Manual`
included: the pod template changes, and `Manual` only holds back config changes. Trades and logs are on
the bot's PVC and survive. See
[Upgrades that restart running bots](docs/upgrading.md#upgrades-that-restart-running-bots). Finished
`Backtest`s are not re-run.

### Security
- The `init-user-data` container of every `TradeBot` and `Backtest` pod runs `busybox:1.38.0` pinned by
  its multi-arch digest instead of `busybox:latest`, so what runs next to the user-data volume no longer
  depends on which build a node has cached.
- golang.org/x/net 0.59.0 -> 0.64.0 for GO-2026-7051 and GO-2026-6617, and the go.opentelemetry.io/otel modules
  1.46.0 -> 1.47.0 for GO-2026-6974. govulncheck reports all three as reachable from the operator's code.

### Fixed
- `init-user-data` sets resource requests (10m CPU, 16Mi) and a memory limit (64Mi). It had none, so a
  `ResourceQuota` or a policy requiring them on every container rejected or flagged each bot's pod. The
  pod's effective request is unchanged: the freqtrade container's own default is larger.

## [0.1.1] - 2026-10-04

### Fixed
- A finished `Backtest` no longer re-runs every `ttlSecondsAfterFinished`: once its Job reaches
  Succeeded or Failed, the Job being reaped by the TTL controller is treated as expected and the
  Job is not recreated. Previously each reap triggered a fresh Job, re-running the whole backtest
  roughly once a day for as long as the `Backtest` existed.
- `config/manager` pins the controller image to `ghcr.io/ark-sys/freqtrade-operator` again. #15
  accidentally committed it as `example.com/freqtrade-operator:v0.0.1` (the e2e image), so a
  kustomize install of `config/default` that overrides `ghcr.io/ark-sys/freqtrade-operator` (e.g. an
  Argo CD `kustomize.images` pin) no longer matched, and the manager image was unpullable.

### Security
- go.opentelemetry.io/otel/exporters/otlp/otlptrace (and otlptracegrpc) 1.44.0 -> 1.45.0 for
  GO-2026-6505, which govulncheck reports as reachable from the manager.

### Changed
- Dependency updates since 0.1.0, no API surface change: controller-runtime 0.21.0 -> 0.25.1,
  prometheus/client_golang 1.24.0 -> 1.24.1, ginkgo 2.32.2, gomega 1.43.0, and CI action bumps.

## [0.1.0] - 2026-09-19

First tagged release.

### Added
- `TradeBot.spec.app.networkPolicy.extraPeers`: an opt-in, off-by-default list of extra
  `NetworkPolicyPeer`s allowed to reach a trade-mode bot's freqtrade API port, on top of the
  operator's own default (same-namespace `FreqUI` pods + the operator namespace) - neither of
  which is reachable from an ingress controller's or a Gateway's data-plane namespace, which is
  what makes the per-bot API subdomains `FreqUI` generates (`Ingress` rules, or `HTTPRoute`s in
  Gateway mode) unreachable from outside the cluster by default on any cluster with an enforcing
  CNI. Deliberately explicit and per-`TradeBot` rather than derived automatically from a
  `FreqUI`'s `spec.gateway.parentRefs` - see [docs/exposure.md](docs/exposure.md).
- `FreqUI.spec.exposure` (`Ingress`/`Gateway`/`None`, default `Ingress`): an explicit exposure-mode
  discriminator, additive to the existing Ingress path - which keeps working unchanged and stays the
  default. `Gateway` mode creates `gateway.networking.k8s.io/v1` `HTTPRoute`s (one per hostname; this
  operator never creates the `Gateway`/`GatewayClass` itself) attached to a `Gateway` you provide;
  `None` creates only the `Deployment`/`Service`, for `kubectl port-forward`-only access with zero
  extra infrastructure - previously an Ingress (with a cluster-local host, at minimum) was always
  created, even when it could never serve anything. A new `ExposureReady` status condition reports
  whether the chosen mode is actually working - see [docs/exposure.md](docs/exposure.md). Gateway API
  is entirely optional at runtime: the operator detects it once at startup and keeps reconciling
  Ingress-mode `FreqUI`s normally on any cluster that doesn't have it installed.
- `Backtest` (`v1beta1`): a dedicated CRD for one-shot backtesting runs, immutable after creation, with typed
  parameters, an `extraArgs` escape hatch gated behind an annotation and a denylist, and results extracted by a
  native sidecar into `status.results` (D1, D6, D8).
- Bot introspection: a leader-only poller reads each trade-mode bot's own freqtrade REST API on a schedule and
  surfaces `status.bot` plus per-bot Prometheus metrics (`freqtrade_bot_up`, `_open_trades`, `_profit_abs`, ...) -
  read-only on its own; see bot state control below for the one capability that isn't (D4, D9).
  Kubernetes Events on every controller, and operator-level Prometheus metrics (`freqtrade_operator_tradebots`,
  `_config_drift`, `_reconcile_errors_total`, `_config_render_duration_seconds`).
- `TradeBot.spec.state` (`v1beta1` only, P4-4): `Running`/`Stopped`, continuously reconciled against the poller's
  own observation of the bot (not applied once) via freqtrade's `/api/v1/start`/`/api/v1/stop` - a bot that crashes
  and comes back up is re-stopped without anyone asking again. Skips the call and reports
  `StateReconciled=False/BotUnreachable` rather than retrying an unreachable bot. Hard scope boundary: start/stop
  only, never anything that opens or closes a position - see [SECURITY.md](SECURITY.md).
- Admission webhooks (validation and defaults) for `TradeBot`, `TradeBotConfig`, `Strategy`, and `Backtest`;
  conversion webhooks converting `TradeBot`, `TradeBotConfig`, `Strategy`, and `FreqUI` transparently between
  `v1alpha1` and `v1beta1`.
- LICENSE (Apache 2.0), SECURITY.md (vulnerability reporting + threat model), CONTRIBUTING.md, and a generated API
  reference (`docs/api-reference.md`, regenerated from the Go types via `make api-docs`).
- Helm chart: `PodDisruptionBudget`, `priorityClassName`, `topologySpreadConstraints`, `values.schema.json`, and a
  `helm test` hook that actually exercises the CRDs and the authenticated metrics endpoint.
- Multi-arch (`linux/amd64`+`linux/arm64`) release images, and an `install.yaml` release asset that actually
  matches what the README's install instructions promise.
- `TradeBotConfig.spec.pairlist_method.methods[].shuffle_frequency`/`.seed` (`ShuffleFilter`) and
  `.minutes`/`.min_profit` (`PerformanceFilter`) - D1: these four pairlist methods (`ShuffleFilter`,
  `PrecisionFilter`, `PerformanceFilter`, `FullTradesFilter`) previously rendered with no method-specific options at
  all, a bare `// TODO` in the config renderer silently dropping anything set for them, the same class of bug as the
  `unknown_fee_rate` fix. Verified against freqtrade's own source that `PrecisionFilter`/`FullTradesFilter` genuinely
  take none.

### Changed
- **`TradeBot` is trade-only as of `v1beta1`** (D1): Job-mode (`backtesting`/`hyperopt`/`plot`) has no `v1beta1`
  representation at all - a `Backtest` is its replacement. `v1alpha1` is still served, unchanged, and converts
  transparently for any existing trade-mode bot; a `v1alpha1` Job-mode `TradeBot` can no longer be created once
  `v1beta1` is the storage version, and must be migrated to a `Backtest` before upgrading (see the README's
  Upgrading section).
- RBAC is now generated from controller-gen markers instead of hand-maintained; status reporting moved from an
  ad-hoc phase/message pair to standard Kubernetes Conditions with `observedGeneration`.
- Reconciliation now uses server-side apply throughout instead of hand-rolled apply functions; predicates were
  simplified and `TradeBotConfig`/`Strategy` changes now trigger the referencing `TradeBot`'s reconciliation via an
  explicit watch instead of periodic re-checks.
- A `TradeBotConfig` edit now only restarts a running bot if `spec.updateStrategy: Auto` is set; the default
  (`Manual`) reports the drift via a `ConfigDrift` condition instead of restarting a bot that may be holding open
  positions out from under itself (D-config-drift).
- **`TradeBotConfig`, `Strategy`, and `FreqUI` graduate to `v1beta1`** (B2/B3), the new storage version; `v1alpha1`
  is still served and converts transparently, but is now marked deprecated (`kubectl` surfaces a deprecation
  warning on every write) on all four graduated CRDs. Two of the three conversions reshape data rather than just
  relabeling the `apiVersion`:
  - `TradeBotConfig`'s plaintext credential fields (`spec.exchange.{key,secret,password,uid,wallet_address,`
    `private_key}`, `spec.apiServer.{password,jwtSecretKey}`, `spec.notification.telegram.token`) have **no
    representation in `v1beta1` at all** - `secretRef` is the only path. A `v1alpha1` write that sets one is
    rejected at conversion unconditionally, including one admitted past `v1alpha1`'s own webhook via the
    `freqtrade.io/allow-plaintext-credentials` annotation: that annotation only ever bypassed `v1alpha1`'s own
    admission check, never the conversion every write round-trips through once `v1beta1` is the storage version
    (see the README's Upgrading section for the migration steps).
  - `FreqUI.spec.tradeBotRefs` becomes `[]corev1.LocalObjectReference` (was `[]string`) in `v1beta1`, matching the
    typed-reference convention used elsewhere.

### Fixed
- `FreqUI.status.url` hardcoded a `http://<name>.<namespace>.svc.cluster.local` address and ignored
  `spec.host` entirely, even in Ingress mode with a real public hostname configured. It now reflects
  `spec.host` (scheme inferred from `spec.tls`), falling back to the cluster-local address only in
  `exposure: None` mode, since nothing actually routes to `spec.host` there. **Behaviour change for
  existing Ingress-mode `FreqUI` users**: `status.url` will change on next reconcile if `spec.host`
  is set.
- Several Phase-0 correctness bugs: nil-pointer dereferences in `configbuilder`, `panic(err)` in resource builders
  (replaced with returned errors), a `TradeBot` that could get stuck reporting a stale error phase forever, a
  finalizer that could block the reconcile worker, and CI running against a staging branch that didn't exist.
  Job mode's immutable-update loop and an orphaned-workload bug that could leave a Job running (and an exchange
  position open) with nothing left in the cluster pointing at it, ahead of Job mode's later removal.
- The manager's metrics endpoint being silently unreachable through the Helm chart due to a port/flag mismatch
  between the chart and `cmd/main.go`.
- Release/install tooling pointing at things that didn't exist or were wrong: README install instructions
  referencing release assets (`crds.yaml`/`operator.yaml`) the release workflow never published; a Helm chart
  image default (`registry.horizonscloud.ovh/...`) that wasn't the image releases actually publish to; a
  hardcoded wrong GitHub org (`freqtrade.github.io` / `ghcr.io/freqtrade`) in the Helm release workflow and every
  Helm chart example/doc file.
- `release.yml` pushed the manager image to Docker Hub (`arksys/freqtrade-operator`) via `DOCKER_USERNAME`/
  `DOCKER_PASSWORD` secrets that were never actually provisioned on the repo, so the release workflow failed
  outright on every run. Switched to GHCR (`ghcr.io/ark-sys/freqtrade-operator`), authenticating with the
  ambient `GITHUB_TOKEN` the same way `helm-release.yml` already did for the chart - no registry secrets to
  provision or rotate.
- `config/default/kustomization.yaml`'s cert-manager CA-injection `replacements` only ever targeted
  `tradebots.freqtrade.io`. B2/B3's conversion webhooks for `TradeBotConfig`/`Strategy`/`FreqUI` never got a
  matching entry, so their CRDs kept the literal unsubstituted `CERTIFICATE_NAMESPACE/CERTIFICATE_NAME`
  placeholder forever and `spec.conversion.webhook.clientConfig.caBundle` never populated - every create/update
  of a `TradeBotConfig` or `Strategy` failed outright with a TLS trust error on any real cluster. `make test`'s
  envtest never exercises CA injection at all, which is why it went uncaught.

### Security
- Plaintext credential fields (`TradeBotConfig` exchange/API-server/Telegram) are rejected by `v1alpha1`'s
  admission webhook unless explicitly opted into via an annotation, and - as of the `v1beta1` graduation above -
  cannot be persisted at all, opt-out annotation or not: `v1beta1` has no field for them, so conversion into the
  storage version rejects them unconditionally. `secretRef` is the only path.
- The rendered `config.json` Secret is labeled for backup-tool exclusion and hardened; TradeBot pods run under a
  restricted Pod Security Standard (no root, no privilege escalation, read-only root filesystem, `RuntimeDefault`
  seccomp) end to end, including the Backtest results-collection sidecar.
- Every trade-mode bot gets a default-deny `NetworkPolicy` on its REST API port; JWT signing keys are generated
  server-side when not supplied and validated for minimum length; CORS origins are derived from referencing
  `FreqUI` resources instead of left wide open.
- The operator can now halt trading (`spec.state`, above) - a new capability, documented in SECURITY.md's threat
  model. `spec.state` has no `v1alpha1` representation, and *any* write through that version - not just a spec
  change, a status-only update too, which is what the reconciler and poller issue on every single pass - silently
  resets it back to `Running` once conversion round-trips the object through the storage version. Both TradeBot
  controllers now write status through `v1beta1` exclusively so their own routine reconciliation can never do this
  to itself, and `v1alpha1`'s admission webhook rejects any write to a `TradeBot` that has ever had `spec.state`
  set to `Stopped`, closing the same hole for a third-party `v1alpha1` writer (an old GitOps pipeline, a stray
  `kubectl edit`) the reconciler-side fix can't reach.
- Four vulnerabilities `govulncheck` flagged as actually reachable from this code, not just present somewhere in
  the dependency graph: a grpc-go HTTP/2 transport/xDS RBAC issue (GO-2026-6061), an `x/text` infinite loop on
  invalid input (GO-2026-5970), an `x/net/idna` Punycode-validation bypass (GO-2026-5026), an HTTP/2
  SETTINGS_MAX_FRAME_SIZE infinite loop (GO-2026-4918, also `x/net`), and a PATH-hijacking arbitrary-code-execution
  issue in the OpenTelemetry Go SDK (GO-2026-4394). Fixed by bumping `google.golang.org/grpc`, `golang.org/x/net`,
  `golang.org/x/text`, and the `go.opentelemetry.io/otel` family past their fixed versions - which in turn raised
  this module's minimum Go version to 1.26 (`x/net`'s fix requires it), so `golangci-lint` also needed bumping to
  a build that supports linting against it.
- Release images are signed with cosign (keyless, via GitHub Actions OIDC) and ship an SPDX SBOM; the manager runs
  as a distroless, non-root image.

### Removed
- Job-mode `TradeBot` support (see Changed above) - the StatefulSet-only code path, its Job resource builder, and
  every reconciler branch that handled it were deleted outright once `Backtest` existed as its replacement, not
  left in place as unreachable code.
- Debug-oriented banner logging, full spec dumps, and stray `fmt.Println` calls from the reconcilers.

[Unreleased]: https://github.com/ark-sys/freqtrade-operator/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/ark-sys/freqtrade-operator/compare/v0.1.3...v0.2.0
[0.1.3]: https://github.com/ark-sys/freqtrade-operator/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/ark-sys/freqtrade-operator/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/ark-sys/freqtrade-operator/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/ark-sys/freqtrade-operator/releases/tag/v0.1.0
