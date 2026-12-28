package tradebot

import (
	"context"
	"fmt"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	"github.com/ark-sys/freqtrade-operator/controllers/shared"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/resources"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// preserveDataAnnotation set to "true" keeps a TradeBot's user-data PVC
	// when the TradeBot is deleted. The PVC then has no owner reference, see
	// shared.ReleasePVC for why.
	preserveDataAnnotation = "freqtrade.io/preserve-data"
	// preservedFromAnnotation is on a PVC that was kept that way.
	preservedFromAnnotation = "freqtrade.io/preserved-from"
)

func preservesData(tradeBot *freqtradev1alpha1.TradeBot) bool {
	return tradeBot.Annotations[preserveDataAnnotation] == "true"
}

// releaseKeptPVC drops the owner reference that a PVC to keep may still have:
// from before the annotation was added, from an operator up to v0.1.2, which
// only removed it on deletion, or from a reconcile that was under way when the
// TradeBot was orphaned. Reconcile calls this before anything that can fail,
// and the finalizer calls it too, so that a bot with a broken config or a
// missing Strategy doesn't lose its data either.
//
// There is no counterpart that sets the reference, on purpose. Owning a PVC
// gets its data deleted, and from the outside a reference the annotation took
// away looks the same as one somebody removed by hand to save the data. Only
// applyUserDataPVC sets it, for a bot that is about to run on the PVC. At worst
// a PVC is left behind that nobody wants, and that can be deleted later.
func (r *Reconciler) releaseKeptPVC(ctx context.Context, tradeBot *freqtradev1alpha1.TradeBot) error {
	keep := preservesData(tradeBot)
	if !keep && !tradeBot.DeletionTimestamp.IsZero() {
		var err error
		if keep, err = r.isBeingOrphaned(ctx, tradeBot); err != nil {
			return fmt.Errorf("failed to find out how the TradeBot is being deleted: %w", err)
		}
	}
	if !keep {
		return nil
	}
	if err := shared.ReleasePVC(ctx, r.Client, tradeBot, resources.UserDataPVCName(tradeBot.Name)); err != nil {
		return fmt.Errorf("failed to drop the owner reference of the PVC to keep: %w", err)
	}
	return nil
}

// isBeingOrphaned reports whether a TradeBot that is being deleted is to leave
// its dependents behind (--cascade=orphan).
//
// The garbage collector removes the TradeBot's references from them, and then
// its own finalizer from the TradeBot. After that, the TradeBot looks the same
// as under a background deletion. What still tells the two apart is a dependent
// that has lost its reference, not one that is gone: a foreground deletion
// starts with them. The strategy ConfigMap serves for that, because
// Reconcile applies it before the PVC: a reconcile that was under way can have
// set the PVC's reference again only after the ConfigMap's. It is read live,
// because a cached one can be older than the TradeBot.
func (r *Reconciler) isBeingOrphaned(ctx context.Context, tradeBot *freqtradev1alpha1.TradeBot) (bool, error) {
	if controllerutil.ContainsFinalizer(tradeBot, metav1.FinalizerOrphanDependents) {
		return true, nil
	}
	var configMap corev1.ConfigMap
	key := types.NamespacedName{Name: resources.StrategyConfigMapName(tradeBot.Name), Namespace: tradeBot.Namespace}
	if err := r.APIReader.Get(ctx, key, &configMap); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return !metav1.IsControlledBy(&configMap, tradeBot), nil
}
