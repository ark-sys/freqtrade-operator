# Usage

For installation, see [installation.md](installation.md). For every field on every CRD, see
[api-reference.md](api-reference.md).

## Credentials

[`examples/live-trading/`](../examples/live-trading/) is a complete, self-contained kustomization - its own namespace,
placeholder credential Secrets, a `Strategy`, a `TradeBotConfig`, and a dry-run `TradeBot` (all `v1beta1`). Fill in
real credentials first (or leave them as placeholders and the bot will simply fail to authenticate, rather than
trade on garbage ones), then:

```bash
kubectl apply -k examples/live-trading/
```

This creates everything in a `freqtrade-example` namespace, including the namespace itself - no separate `kubectl
create namespace` step needed. `FreqUI` is deliberately left out of that kustomization, since how it's reached
depends on `spec.exposure` and your own cluster - see [`examples/live-trading/frequi.yaml`](../examples/live-trading/frequi.yaml)
and [exposure.md](exposure.md) for the three modes. The zero-infrastructure way to try it needs nothing from your
cluster at all:

```bash
kubectl apply -n freqtrade-example -f - <<'EOF'
apiVersion: freqtrade.io/v1beta1
kind: FreqUI
metadata:
  name: frequi
spec:
  exposure: None
EOF
kubectl port-forward -n freqtrade-example svc/frequi 8080:80
```

Then open `http://localhost:8080`. For a real public hostname, apply
[`examples/live-trading/frequi.yaml`](../examples/live-trading/frequi.yaml) instead, adjusted for your cluster -
either its `Ingress`-mode block (needs an ingress controller, DNS, and a cert-manager `ClusterIssuer`) or its
commented-out `Gateway`-mode block (needs a `Gateway` your cluster's owner provides - see
[exposure.md](exposure.md)). Either way:

```bash
kubectl get frequi -n freqtrade-example
```

Credentials are referenced via `TradeBotConfig.spec.exchange.secretRef` (and, the same way,
`spec.apiServer.secretRef` / `spec.notification.telegram.secretRef`) - in `v1beta1` (what the example above uses
and what's shown below), each of these is a typed reference, `secretRef: {name: <secret-name>}`, rather than the
bare-string `secretRef: <secret-name>` that `v1alpha1` still accepts. The operator reads whichever of these keys
the Secret's `data`/`stringData` provides - set only the ones your exchange needs:

| Secret | Expected keys |
|---|---|
| `spec.exchange.secretRef` | `api-key`, `secret`, `password`, `uid`, `account_id`, `wallet_address`, `private_key` |
| `spec.apiServer.secretRef` | `user`, `password`, `jwt_secret_key` |
| `spec.notification.telegram.secretRef` | `token`, `chat-id` |

`spec.exchange.key`/`secret`/`password`/`uid`/`wallet_address`/`private_key`, `spec.apiServer.password`/`jwtSecretKey`, and
`spec.notification.telegram.token` are plaintext equivalents of the fields above. They're deprecated - stored unencrypted
in etcd and readable by anyone who can `get` the `TradeBotConfig` - and the admission webhook rejects setting any of them
unless the `TradeBotConfig` carries the annotation `freqtrade.io/allow-plaintext-credentials: "true"`. Use `secretRef`
instead; `TradeBotConfig`'s `v1beta1` has no plaintext-credential fields at all - see [upgrading.md](upgrading.md).

If `spec.apiServer.enabled: true` and neither source above supplies `jwt_secret_key`, the operator generates a random one
itself and keeps reusing that same value on every later reconcile - freqtrade needs *some* signing key to start its REST
API, and forwarding a short, guessable, or absent one is worse than picking a good one for you. A `jwt_secret_key` you *do*
supply is still rejected if it's under 32 characters, from either source.

See also [`examples/`](../examples/), which has two independent, self-contained sets - `live-trading/` (above) and
[`backtest/`](../examples/backtest/), a self-downloading `Backtest` that needs nothing beyond `kubectl apply -k
examples/backtest/` to actually run. See [`examples/README.md`](../examples/README.md) for what's in each and what to
edit before applying either for real.

## Deploying a TradeBot

`TradeBot` is trade-only (`v1beta1`): it always materializes as a StatefulSet running a live bot bound to its
referenced `TradeBotConfig` and `Strategy`. One-shot runs - what used to be `TradeBot`'s own `backtesting`/`hyperopt`/
`plot` commands under `v1alpha1` - are [Backtest runs](backtesting.md#backtest-runs-v1beta1) now, a dedicated CRD instead of an
overloaded field on a live bot's own spec (see [architecture.md](architecture.md) for the reasoning). A
`v1alpha1` TradeBot with `freqtrade_command` set to anything but `trade` has no `v1beta1` equivalent at all and can
no longer be created (the conversion webhook rejects it, since `v1beta1` is the storage version) - recreate it as a
`Backtest` instead.

### Deploying an AI bot

To enable this mode, the `trade` command must be provided with the `--freqaimodel` flag.

This command materializes the TradeBot resource as a StatefulSet that binds configuration and strategy from referenced resources.
Also, this resource will look for annotation to determine if a GPU is to be used. If a GPU is available, the TradeBot container will be setup with GPU support.

## Config changes and restarts

`config.json` is mounted into the bot's pod from a Secret, and freqtrade reads it once at startup. Editing a `TradeBotConfig`
or `Strategy` always re-renders that Secret immediately - but rewriting the Secret alone does **not** change what an
already-running bot is doing, since nothing tells freqtrade to reload it. Making that take effect means restarting the pod,
and restarting a bot that's holding open positions is a decision this operator will not make for you without being asked.

`TradeBot.spec.updateStrategy` controls which side of that trade-off applies:

- **`Manual` (the default).** A config change is rendered into the Secret and reported, but the running StatefulSet is left
  exactly as it is. The `ConfigDrift` condition turns `True` with a message giving the exact remedy:
  ```
  kubectl rollout restart statefulset/<name> -n <namespace>
  ```
  (or set `spec.updateStrategy: Auto`, and the operator restarts the bot itself, unless its pod already runs the new config).
  `ConfigDrift` clears once a pod that was created after the change runs. It doesn't matter what replaced the old pod:
  this command, `kubectl delete pod`, or the loss of its node.
- **`Auto`.** The operator writes the new config's hash onto the StatefulSet's pod template annotations itself, and
  Kubernetes' own rolling update carries out the restart - no `ConfigDrift` ever appears, since the operator keeps the
  template current on its own. If the old pod isn't ready at that moment, Kubernetes may not replace it, and `ConfigDrift`
  doesn't show that. Delete the pod then.

In two cases `ConfigDrift` can be `True` for a bot that already runs the right config. It stays `True` until the pod is
replaced:

- The container restarted inside the same pod, for example after a crash or a reboot of the node, less than five minutes
  after the change. Kubernetes updates the files in a running pod with a delay, so the bot may have read the old ones, and
  the operator can't tell. A restart later than that clears the condition. If `spec.app.pod` mounts something else at
  `/config` or `/strategy`, only a new pod does.
- You took a change back, and the bot had started less than five minutes before that change. It may have read either.

A config you reload by hand (`/reload_config` in Telegram or the API) doesn't count at all, because the operator doesn't
see it: `ConfigDrift` is about the config the bot started with.

Use `Auto` for bots where a config change should always take effect immediately (e.g. paper-trading/dry-run bots with no
open positions to protect). Use `Manual` - or leave the field unset - for anything live, and restart it on your own schedule
once you've confirmed the change is safe to apply.

`TradeBot.status.appliedConfigHash` always reflects the hash of the config currently rendered into the Secret, whether or
not it has been rolled out to the running pods yet.

## Bot state control

`TradeBot.spec.state` (`v1beta1` only) starts or stops a live bot's trading loop without restarting it:

```yaml
spec:
  state: Stopped   # default: Running
```

This calls freqtrade's own `/api/v1/start`/`/api/v1/stop`, exactly like stopping a bot by hand through the freqtrade UI
or API. A stopped bot opens no new trades, and it doesn't look after open ones either: no exit signal, ROI or stoploss
is acted on until it runs again. Only a stoploss order that is already on the exchange still works.
It's not the same thing as [Bot introspection](monitoring.md#bot-introspection) (which only observes), and not the same as
`TradeBotConfig`'s `spec.advanced.initial_state`, which only sets a bot's state at startup, in `config.json` -
`spec.state` is for changing a **running** bot's state without the restart that avoiding open positions is the
whole point of.

**`Stopped`** is enforced. When a poll finds the bot running or paused, because its pod restarted or somebody started it by
hand, the operator stops it again, once per poll until it stays stopped. Only a poll tells it, so a bot that comes up trading
(`initial_state: running`) trades until the next one. That takes about `spec.introspection.interval` (60s by default),
or up to ten times that if polls failed while the bot was down. A bot you create as `Stopped` is no different. Without
polls (`spec.introspection.enabled: false`) the operator doesn't notice that a bot runs again. The operator also stops a
bot it can't reconcile, because a `Strategy` or `TradeBotConfig` is missing or the config is invalid. Such a bot runs on
with the config it was started with, and `Ready` says what is wrong. Only starting has to wait: a bot that you set back
to `Running` meanwhile starts once the operator can reconcile it again, if the last poll before that reached it. As long
as the `Strategy` or `TradeBotConfig` is missing, the webhook refuses every change to the bot, `state` included, so stop
one that isn't `Stopped` yet by hand.

**`Running`**, the default, doesn't bring a bot back at once. A poll that finds the bot stopped never starts it. It only
sets `StateReconciled` to `False` with the reason `BotNotRunning`. The bot can be stopped because you did that in FreqUI
or Telegram, because freqtrade stopped itself after an error, or because its pod restarted: a bot whose config doesn't
say `initial_state: running` comes back stopped. The operator can't tell these apart. freqtrade doesn't record who
stopped it or when, and if you stop a bot and restart its pod before the next poll, that looks like a crash. A wrong start
trades with your money, so the operator doesn't guess. If a bot has to trade again after a pod restart without you, set
`spec.advanced.initial_state: running` in its `TradeBotConfig`. That is a config change like any other, so
`spec.updateStrategy: Auto` restarts the bot for it.

A bot you stopped by hand doesn't stay stopped either. The operator starts it again whenever it next has another reason to
look at the bot: a change to its spec, annotations, config or strategy, a restart of its pod after a poll has seen it
stopped, or a restart of the operator itself, so also an operator upgrade. Set `state: Stopped` on a bot that has to stay
stopped.

**A paused bot** (`/pause` in Telegram, or `initial_state: paused`) opens no new trades, but still looks after its open
ones. `state` has no value for it. With `Stopped` the operator stops it like a running one. With `Running` it leaves it
paused, also when it reconciles the bot, because somebody chose that. `StateReconciled` is `False` with the reason
`BotNotRunning` then, and the message says that the bot is paused. The same goes for a state that the operator
doesn't know. freqtrade forgets a pause when the pod restarts and starts in its `initial_state` again.

The operator only ever calls start/stop - never anything that opens or closes a position (force-exiting,
force-buying, or force-entering a trade); those stay with you. It also never acts on a bot it can't currently
reach: if `BotReachable` is `False`, `StateReconciled` reports `False`/`BotUnreachable` instead of retrying
blindly. A bot that should be stopped is dealt with as soon as a poll reaches it again.

`spec.state` exists only on `v1beta1` - see [upgrading.md](upgrading.md) if you're still creating
TradeBots as `v1alpha1`. While it is `Stopped`, the bot can only be changed through `v1beta1`: a `v1alpha1` write
has no field for it and could set the bot back to `Running`, so it's refused. Writes to its status are fine in both
versions. Read as `v1alpha1`, a stopped bot has the annotation `freqtrade.io/v1beta1-spec-state: Stopped`. Keep it in a
backup: a bot restored from a `v1alpha1` copy without it starts out as `Running`. In `v1beta1` it doesn't exist.
