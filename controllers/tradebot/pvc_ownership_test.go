package tradebot

import (
	"context"
	"strings"
	"testing"
	"time"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	freqtradev1beta1 "github.com/ark-sys/freqtrade-operator/api/v1beta1"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/resources"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type configMapState int

const (
	configMapGone configMapState = iota
	configMapOwned
	configMapOrphaned
)

// TestReleaseKeptPVC starts from a PVC the TradeBot owns together with
// something else, whose reference has to stay in any case.
func TestReleaseKeptPVC(t *testing.T) {
	annotated := map[string]string{preserveDataAnnotation: "true"}
	background := []string{BotFinalizer}
	foreground := []string{BotFinalizer, metav1.FinalizerDeleteDependents}
	orphan := []string{BotFinalizer, metav1.FinalizerOrphanDependents}
	tests := []struct {
		name        string
		annotations map[string]string
		deletedWith []string // finalizers; the TradeBot isn't being deleted without any
		// What the API server has. The cache always has a ConfigMap that is
		// owned by the TradeBot.
		configMap    configMapState
		wantReleased bool
	}{
		{name: "live", configMap: configMapOwned},
		// Nobody but a deletion makes a missing reference mean anything.
		{name: "live, ConfigMap without a reference", configMap: configMapOrphaned},
		{name: "live, annotated", annotations: annotated, configMap: configMapOwned, wantReleased: true},
		{name: "background", deletedWith: background, configMap: configMapOwned},
		{
			name: "background, annotated", annotations: annotated, deletedWith: background,
			configMap: configMapOwned, wantReleased: true,
		},
		{name: "foreground", deletedWith: foreground, configMap: configMapOwned},
		// The garbage collector may have deleted the ConfigMap already.
		{name: "foreground, ConfigMap gone", deletedWith: foreground},
		{name: "orphan", deletedWith: orphan, configMap: configMapOwned, wantReleased: true},
		{
			name: "orphan, the garbage collector is done with it", deletedWith: background,
			configMap: configMapOrphaned, wantReleased: true,
		},
		{name: "no ConfigMap to go by", deletedWith: background},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			tradeBot, pvc := deletedBotWithOwnedPVC(tt.annotations)
			tradeBot.Finalizers = tt.deletedWith
			tradeBot.DeletionTimestamp = nil
			if len(tt.deletedWith) > 0 {
				tradeBot.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}

			scheme := newWorkloadStatusScheme(t)
			orphaned := resources.BuildStrategyConfigMap(*tradeBot, freqtradev1alpha1.Strategy{})
			owned := orphaned.DeepCopy()
			if err := ctrl.SetControllerReference(tradeBot, owned, scheme); err != nil {
				t.Fatal(err)
			}
			live := fake.NewClientBuilder().WithScheme(scheme)
			switch tt.configMap {
			case configMapOwned:
				live.WithObjects(owned)
			case configMapOrphaned:
				live.WithObjects(&orphaned)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pvc, owned).Build()
			r := &Reconciler{Client: c, APIReader: live.Build()}

			if err := r.releaseKeptPVC(ctx, tradeBot); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var got corev1.PersistentVolumeClaim
			if err := c.Get(ctx, client.ObjectKeyFromObject(pvc), &got); err != nil {
				t.Fatalf("failed to get PVC: %v", err)
			}
			want := 2
			if tt.wantReleased {
				want = 1
			}
			if len(got.OwnerReferences) != want || got.OwnerReferences[len(got.OwnerReferences)-1].UID != "other-uid" {
				t.Errorf("expected %d owner references, the last one not the TradeBot's, got %+v", want, got.OwnerReferences)
			}
		})
	}
}

// TestReconcile_ReportsAFailedPVCRelease refuses the patch the way an
// admission policy would. Nothing after that step runs, so the status is the
// only place that can say why.
func TestReconcile_ReportsAFailedPVCRelease(t *testing.T) {
	ctx := context.Background()
	scheme := newWorkloadStatusScheme(t)
	tradeBot, pvc := deletedBotWithOwnedPVC(map[string]string{preserveDataAnnotation: "true"})
	tradeBot.DeletionTimestamp = nil
	tradeBotBeta := betaMirrorOf(tradeBot)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(tradeBot, tradeBotBeta, pvc).WithStatusSubresource(tradeBot, tradeBotBeta).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), obj.GetName(), nil)
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &Reconciler{Client: c, Scheme: scheme}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tradeBot)}); err == nil {
		t.Error("expected the error returned as well, for the backoff")
	}
	var got freqtradev1beta1.TradeBot
	if err := c.Get(ctx, client.ObjectKeyFromObject(tradeBot), &got); err != nil {
		t.Fatalf("failed to get TradeBot: %v", err)
	}
	for _, conditionType := range []string{
		freqtradev1alpha1.ConditionWorkloadReady, freqtradev1alpha1.ConditionReady,
	} {
		cond := meta.FindStatusCondition(got.Status.Conditions, conditionType)
		if cond == nil || cond.Status != metav1.ConditionFalse ||
			cond.Reason != freqtradev1alpha1.ReasonReconcileError || !strings.Contains(cond.Message, "forbidden") {
			t.Errorf("expected %s to report the refused patch, got %+v", conditionType, cond)
		}
	}
	if got.Status.Phase != "ResourceError" {
		t.Errorf("expected Phase ResourceError, got %q", got.Status.Phase)
	}
}
