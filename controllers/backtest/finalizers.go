package backtest

import (
	"context"
	"fmt"
	"time"

	freqtradev1beta1 "github.com/ark-sys/freqtrade-operator/api/v1beta1"
	"github.com/ark-sys/freqtrade-operator/controllers/backtest/resources"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// finalizeBacktest handles spec.results.retentionPolicy: Retain by marking
// the results PVC with where it came from, and stripping the Backtest's
// owner reference if it's still there. Normally it isn't: a PVC to retain
// never gets one (applyResultsPVC), and one an older operator set is dropped
// as soon as this one reconciles (releaseRetainedResults). Only a Backtest
// deleted in between still has it here. The same pattern
// controllers/tradebot/finalizers.go uses for freqtrade.io/preserve-data,
// generalized here into the CRD's own typed field rather than an annotation,
// since RetentionPolicy is a first-class, immutable-at-creation spec choice
// for a Backtest (D1), unlike TradeBot's opt-in annotation. Unlike TradeBot's
// finalizer, there is no live workload to scale down first - a Backtest's
// Job either already finished or is safe to let cascade-delete along with
// everything else - so this always completes in one pass.
func (r *Reconciler) finalizeBacktest(ctx context.Context, backtest *freqtradev1beta1.Backtest) error {
	logger := log.FromContext(ctx)

	if !retainsResults(backtest) {
		return nil
	}

	pvcName := resources.ResultsPVCName(backtest.Name)
	var pvc corev1.PersistentVolumeClaim
	key := types.NamespacedName{Name: pvcName, Namespace: backtest.Namespace}
	if err := r.Get(ctx, key, &pvc); err != nil {
		if errors.IsNotFound(err) {
			logger.V(1).Info("Results PVC not found, nothing to preserve", "name", pvcName)
			return nil
		}
		return fmt.Errorf("failed to get results PVC during finalization: %w", err)
	}

	var newOwnerRefs []metav1.OwnerReference
	for _, ownerRef := range pvc.OwnerReferences {
		if ownerRef.UID != backtest.UID {
			newOwnerRefs = append(newOwnerRefs, ownerRef)
		}
	}
	pvc.OwnerReferences = newOwnerRefs

	if pvc.Annotations == nil {
		pvc.Annotations = make(map[string]string)
	}
	pvc.Annotations["freqtrade.io/preserved-from"] = backtest.Name
	pvc.Annotations["freqtrade.io/preserved-at"] = time.Now().Format(time.RFC3339)

	if err := r.Update(ctx, &pvc); err != nil {
		return fmt.Errorf("failed to update results PVC to preserve it: %w", err)
	}
	logger.Info("Preserved results PVC per spec.results.retentionPolicy: Retain", "name", pvcName)
	return nil
}
