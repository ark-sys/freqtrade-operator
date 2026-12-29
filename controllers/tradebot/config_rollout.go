package tradebot

import (
	"context"
	"fmt"
	"strings"
	"time"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	"github.com/ark-sys/freqtrade-operator/controllers/shared"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/resources"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// runningConfig is what the operator knows about the config a bot's pod runs.
// It is kept in resources.RunningConfigAnnotation, because nothing else has it:
// a restarted pod runs the config of that moment, whatever hash it got from the
// pod template, and later the rendered config has moved on.
type runningConfig struct {
	// hash of the config that a pod runs if it read it before until.
	hash string
	// until is when the rendered config first changed after that. Zero means
	// it hasn't.
	until time.Time
}

const runningConfigUntil = " until "

func (c runningConfig) String() string {
	if c.until.IsZero() {
		return c.hash
	}
	return c.hash + runningConfigUntil + c.until.UTC().Format(time.RFC3339)
}

func parseRunningConfig(annotation string) runningConfig {
	hash, until, changed := strings.Cut(annotation, runningConfigUntil)
	if !changed {
		return runningConfig{hash: hash}
	}
	changedAt, err := time.Parse(time.RFC3339, until)
	if err != nil {
		// An empty hash is no config's, so this ends with the next pod.
		return runningConfig{}
	}
	return runningConfig{hash: hash, until: changedAt}
}

// settled reports whether any pod runs rendered, because no other config has
// been there since c was recorded.
func (c runningConfig) settled(rendered string) bool {
	return c.hash == rendered && c.until.IsZero()
}

// observe updates c with the bot's pod and reports whether that pod runs
// another config than rendered, which has been in the Secret and the ConfigMap
// since changedAt. reported is whether ConfigDrift is True already. Not for a c
// that is settled.
//
// All times but the start of a container are the API server's own. They have no
// more than seconds, so a pod created in the second of a change counts as older.
// When it isn't certain what the pod runs, that is drift: taking a bot for up to
// date that isn't would be worse than one restart too many.
func (c runningConfig) observe(
	rendered string, changedAt time.Time, reported bool, tradeBotName string, pod *corev1.Pod,
) (runningConfig, bool) {
	if c.until.IsZero() {
		c.until = changedAt
	}
	from, to, running := resources.ConfigReadWindow(tradeBotName, pod)
	switch {
	case !running:
		// Only a container that runs can show that a drift is over.
		return c, reported || c.hash != rendered
	case from.After(changedAt):
		return runningConfig{hash: rendered}, false
	case to.Before(c.until):
		return c, c.hash != rendered
	default:
		return c, true
	}
}

// configRollout is what a reconcile does about the config the pod runs.
type configRollout struct {
	// templateHash is the pod template's resources.ConfigHashAnnotation. A
	// different one than before restarts the pod.
	templateHash string
	running      runningConfig
	// annotated is whether the StatefulSet carries running as annotation. It
	// goes without as long as the pod template's hash says the same, so an
	// upgrade doesn't write to the StatefulSet of each bot.
	annotated bool
	// drift is whether the pod still needs a restart. Always false under
	// spec.updateStrategy: Auto, which restarts it with this very rollout.
	drift bool
	// restarts is whether this rollout restarts a pod because of its config.
	restarts bool
}

// planConfigRollout finds out whether the bot's pod runs the config rendered
// into its Secret and ConfigMap at changedAt, whose hash is rendered. If it
// doesn't, Auto gets a new hash on the pod template, a template diff Kubernetes
// rolls out on its own. Manual (the default, D2) always keeps the hash that is
// there, so this reconcile can never itself be what triggers a restart.
//
// It already records on the StatefulSet that the config has changed, see
// recordChange. Everything else is up to the caller.
//
// Neither the StatefulSet nor the pod come from the cache. From a StatefulSet
// that is behind, this would write an old hash back, and restart the bot. For
// pods there is no cache, and "get" is all the operator may do with them.
func (r *Reconciler) planConfigRollout(
	ctx context.Context, tradeBot *freqtradev1alpha1.TradeBot, rendered string, changedAt time.Time,
) (configRollout, error) {
	upToDate := configRollout{templateHash: rendered, running: runningConfig{hash: rendered}}

	var sts appsv1.StatefulSet
	key := types.NamespacedName{Name: tradeBot.Name, Namespace: tradeBot.Namespace}
	if err := r.APIReader.Get(ctx, key, &sts); errors.IsNotFound(err) {
		return upToDate, nil
	} else if err != nil {
		return configRollout{}, fmt.Errorf("failed to get StatefulSet: %w", err)
	}
	plan := configRollout{templateHash: sts.Spec.Template.Annotations[resources.ConfigHashAnnotation]}
	var recorded string
	recorded, plan.annotated = sts.Annotations[resources.RunningConfigAnnotation]
	if plan.templateHash == "" {
		upToDate.annotated = plan.annotated
		return upToDate, nil
	}

	reported := meta.FindStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionConfigDrift)
	drifted := reported != nil && reported.Status == metav1.ConditionTrue
	if plan.annotated {
		plan.running = parseRunningConfig(recorded)
	} else {
		recorded = plan.templateHash
		plan.running = runningConfig{hash: recorded}
		// Up to v0.1.3, ConfigDrift stayed True from the first change on, however
		// often the pod restarted. So the template's hash is good until then.
		if drifted {
			plan.running.until = reported.LastTransitionTime.Time
		}
	}
	if plan.running.settled(rendered) {
		return plan, nil
	}

	// Without a pod this stays empty, so nothing runs in it.
	var pod corev1.Pod
	key.Name = resources.PodName(tradeBot.Name)
	if err := r.APIReader.Get(ctx, key, &pod); client.IgnoreNotFound(err) != nil {
		return configRollout{}, fmt.Errorf("failed to get the bot's pod: %w", err)
	}
	plan.running, plan.drift = plan.running.observe(rendered, changedAt, drifted, tradeBot.Name, &pod)
	if plan.running.String() != recorded {
		plan.annotated = true
		if err := r.recordChange(ctx, &sts, plan.running); err != nil {
			return configRollout{}, fmt.Errorf("failed to record the config change on the StatefulSet: %w", err)
		}
	}

	if plan.drift && tradeBot.Spec.UpdateStrategy == "Auto" {
		if plan.templateHash == rendered {
			// The pod restarted under Manual with another config, and now the one
			// of the template is back. Its plain hash would be no template diff.
			upToDate.templateHash = fmt.Sprintf("%s-%d", rendered, changedAt.Unix())
		}
		upToDate.annotated, upToDate.restarts = true, true
		return upToDate, nil
	}
	return plan, nil
}

// recordChange annotates sts with running if the config has changed since. That
// can't wait for the StatefulSet to be applied. The API server may refuse that,
// for a volumeMount without its volume for example, or something else that comes
// first. A pod that is replaced meanwhile gets the new config all the same, and
// once the change is taken back, nothing else would show that.
//
// If the pod runs the current config, this leaves it to the apply. Until then the
// drift is only reported too long. And what this writes can outlive a rollback:
// an operator up to v0.1.3 doesn't mention the annotation, but server-side apply
// only removes what no other write has set. A recorded change stays true then,
// but not that nothing has changed.
func (r *Reconciler) recordChange(ctx context.Context, sts *appsv1.StatefulSet, running runningConfig) error {
	if running.until.IsZero() {
		return nil
	}
	patch := client.MergeFrom(sts.DeepCopy())
	metav1.SetMetaDataAnnotation(&sts.ObjectMeta, resources.RunningConfigAnnotation, running.String())
	return r.Patch(ctx, sts, patch, client.FieldOwner(shared.FieldOwner))
}

// lastChanged returns when this operator last changed something in one of objs,
// which must come from shared.Apply. The API server keeps that time per field
// manager, and an apply that changes nothing leaves it alone.
func lastChanged(objs ...client.Object) time.Time {
	var last time.Time
	for _, obj := range objs {
		// Without an entry, only a pod that starts from now on is known to be newer.
		changedAt := time.Now()
		for _, entry := range obj.GetManagedFields() {
			if entry.Manager == shared.FieldOwner && entry.Operation == metav1.ManagedFieldsOperationApply &&
				entry.Time != nil {
				changedAt = entry.Time.Time
			}
		}
		if changedAt.After(last) {
			last = changedAt
		}
	}
	return last
}
