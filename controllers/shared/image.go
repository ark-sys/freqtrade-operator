package shared

// DefaultFreqtradeImage is used when a controller's own DefaultImage field
// is unset (also cmd/main.go's --default-freqtrade-image flag default, so
// both stay in sync from this one definition), and by both
// controllers/tradebot and controllers/backtest (P6-1) - a Backtest run
// needs the identical default a live bot does. Digest-pinned (P3-3) rather
// than a floating tag like the old freqtradeorg/freqtrade:stable, so a pod
// restart can never silently change what version of freqtrade is running.
// Update it deliberately, as its own reviewable change, when freqtrade
// ships a version worth moving to; verified this exact digest starts
// cleanly under the P3-3 restricted SecurityContext (both `trade` and
// `download-data`) before pinning it.
const DefaultFreqtradeImage = "freqtradeorg/freqtrade@sha256:" +
	"7031bca43ed7668ebf421725dd5016acade6ef88b0771db3e08c96e6d19a42db"

// InitUserDataImage is what the init-user-data container runs, in both
// controllers/tradebot and controllers/backtest: a shell and mkdir (plus
// chmod/chown under fixVolumePermissions), nothing else. Pinned by tag and
// digest for the same reason as DefaultFreqtradeImage above: with the old
// busybox:latest, what ran next to the user-data volume depended on which
// build a node happened to have cached. The digest is the multi-arch index,
// not one platform's manifest, so arm64 nodes resolve it too; check a new one
// with `docker buildx imagetools inspect busybox:<tag>`.
//
// A constant rather than a flag like --default-freqtrade-image: nobody picks
// a busybox version the way they pick a freqtrade version, and
// spec.app.pod.initContainers (spec.pod.initContainers on a Backtest) already
// replaces the whole container for anyone who has to run something else.
//
// Changing it changes every TradeBot's pod template, so an operator upgrade
// that carries a new value restarts every bot once - see docs/upgrading.md.
const InitUserDataImage = "busybox:1.38.0@sha256:" +
	"850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5"
