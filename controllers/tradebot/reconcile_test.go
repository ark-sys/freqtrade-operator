package tradebot

import (
	"context"
	"testing"
	"time"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	freqtradev1beta1 "github.com/ark-sys/freqtrade-operator/api/v1beta1"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/resources"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestReconcile_MissingReference covers the P0-1/P0-2 acceptance criterion:
// a TradeBot whose Strategy or TradeBotConfig reference doesn't resolve must
// be a reported Error, never a panic that takes the manager down with it.
//
// This exercises Reconcile against a fake client rather than through
// envtest/Ginkgo: since P1-4, the admission webhook rejects such a
// reference synchronously at apply time, so this state is no longer
// reachable via k8sClient.Create in the envtest suite. It still matters -
// the Strategy/TradeBotConfig a TradeBot references can be deleted after
// the TradeBot itself is created, since the webhook only validates the
// TradeBot's own create/update, not deletion of what it points to - and the
// fake client, having no admission chain, is the right place to construct
// that "reference existed, then vanished" state directly.
func TestReconcile_MissingReference(t *testing.T) {
	tests := []struct {
		name     string
		strategy string
		config   string
	}{
		{name: "missing Strategy", strategy: "does-not-exist", config: "some-config"},
		{name: "missing TradeBotConfig", strategy: "some-strategy", config: "does-not-exist"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newWorkloadStatusScheme(t)
			// The finalizer is pre-seeded so Reconcile's first pass goes
			// straight to fetching referenced resources, rather than
			// spending it only on adding the finalizer (see main.go step 3).
			tradeBot := &freqtradev1alpha1.TradeBot{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-bot", Namespace: "trading", Finalizers: []string{BotFinalizer},
				},
				Spec: freqtradev1alpha1.TradeBotSpec{Strategy: tt.strategy, Config: tt.config},
			}
			tradeBotBeta := betaMirrorOf(tradeBot)
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(tradeBot, tradeBotBeta).
				WithStatusSubresource(tradeBot, tradeBotBeta).
				Build()
			r := &Reconciler{Client: c, Scheme: scheme}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-bot", Namespace: "trading"}}
			// Reconcile returns the underlying NotFound error alongside the
			// status update, so controller-runtime's own backoff takes
			// over - that's expected, not a failure of this test.
			_, _ = r.Reconcile(context.Background(), req)

			// patchTradeBotStatus (P4-4) persists through v1beta1 - see
			// betaMirrorOf's doc comment - so that's the version to
			// re-fetch to observe the write.
			var got freqtradev1beta1.TradeBot
			if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
				t.Fatalf("failed to get TradeBot: %v", err)
			}
			if got.Status.Phase != "Error" {
				t.Errorf("expected Phase=Error, got %q (conditions: %+v)", got.Status.Phase, got.Status.Conditions)
			}

			err := c.Get(context.Background(), req.NamespacedName, &appsv1.StatefulSet{})
			if !apierrors.IsNotFound(err) {
				t.Errorf("expected no StatefulSet to be created, got err=%v", err)
			}
		})
	}
}

// TestReconcile_ReleasesPreservedPVCOfABrokenBot: a bot that can't be
// reconciled any further is still one whose data has to survive its deletion.
// Here its Strategy is gone, and the PVC has the owner reference an operator
// up to v0.1.2 set.
func TestReconcile_ReleasesPreservedPVCOfABrokenBot(t *testing.T) {
	scheme := newWorkloadStatusScheme(t)
	tradeBot := &freqtradev1alpha1.TradeBot{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-bot", Namespace: "trading", UID: "bot-uid", Finalizers: []string{BotFinalizer},
			Annotations: map[string]string{preserveDataAnnotation: "true"},
		},
		Spec: freqtradev1alpha1.TradeBotSpec{Strategy: "does-not-exist", Config: "does-not-exist"},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: resources.UserDataPVCName(tradeBot.Name), Namespace: tradeBot.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "freqtrade.io/v1alpha1", Kind: "TradeBot", Name: tradeBot.Name, UID: tradeBot.UID},
			},
		},
	}
	tradeBotBeta := betaMirrorOf(tradeBot)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(tradeBot, tradeBotBeta, pvc).
		WithStatusSubresource(tradeBot, tradeBotBeta).
		Build()
	r := &Reconciler{Client: c, Scheme: scheme}

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tradeBot)}
	if _, err := r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("sanity check: expected the missing references to fail the reconcile")
	}
	var got corev1.PersistentVolumeClaim
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(pvc), &got); err != nil {
		t.Fatalf("failed to get PVC: %v", err)
	}
	if len(got.OwnerReferences) != 0 {
		t.Errorf("expected the owner reference gone, got %+v", got.OwnerReferences)
	}
}

// TestReconcile_LeavesResourcesAloneOnceDeleted covers a cache that is behind.
// Under --cascade=orphan the garbage collector has taken the owner references
// away by then, and setting them again would get everything deleted.
func TestReconcile_LeavesResourcesAloneOnceDeleted(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name        string
		live        func(*freqtradev1beta1.TradeBot) *freqtradev1beta1.TradeBot
		liveErr     error
		wantApplied bool
	}{
		{
			name:        "live",
			live:        func(b *freqtradev1beta1.TradeBot) *freqtradev1beta1.TradeBot { return b },
			wantApplied: true,
		},
		{name: "being deleted", live: func(b *freqtradev1beta1.TradeBot) *freqtradev1beta1.TradeBot {
			b.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			return b
		}},
		{name: "re-created", live: func(b *freqtradev1beta1.TradeBot) *freqtradev1beta1.TradeBot {
			b.UID = "another-uid"
			return b
		}},
		{name: "gone", live: func(*freqtradev1beta1.TradeBot) *freqtradev1beta1.TradeBot { return nil }},
		{
			name:    "unknown",
			live:    func(b *freqtradev1beta1.TradeBot) *freqtradev1beta1.TradeBot { return b },
			liveErr: apierrors.NewTooManyRequests("busy", 1),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newWorkloadStatusScheme(t)
			strategy, config := newTestStrategy("my-bot"), newTestTradeBotConfig("my-bot")
			tradeBot := newTestTradeBot("my-bot", strategy.Name, config.Name, "trade")
			tradeBot.UID, tradeBot.Finalizers = "bot-uid", []string{BotFinalizer}
			tradeBotBeta := betaMirrorOf(tradeBot)
			tradeBotBeta.UID, tradeBotBeta.Finalizers = tradeBot.UID, tradeBot.Finalizers
			orphaned := resources.BuildUserDataPVC(*tradeBot)

			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(tradeBot, tradeBotBeta, strategy, config, &orphaned).
				WithStatusSubresource(tradeBot, tradeBotBeta).
				WithInterceptorFuncs(interceptor.Funcs{
					// The fake client can't server-side apply a NetworkPolicy. It's
					// the last thing applied, and nothing here looks at it.
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
						opts ...client.PatchOption) error {
						if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
							return nil
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			apiServer := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
					opts ...client.GetOption) error {
					if tt.liveErr != nil {
						return tt.liveErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			if live := tt.live(tradeBotBeta.DeepCopy()); live != nil {
				apiServer.WithObjects(live)
			}
			r := &Reconciler{Client: c, APIReader: apiServer.Build(), Scheme: scheme}

			key := client.ObjectKeyFromObject(tradeBot)
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			if (err != nil) != (tt.liveErr != nil) {
				t.Fatalf("got err=%v, want an error: %v", err, tt.liveErr != nil)
			}
			if err == nil && !tt.wantApplied && result.RequeueAfter == 0 {
				t.Error("expected another look later")
			}
			var pvc corev1.PersistentVolumeClaim
			if err := c.Get(ctx, client.ObjectKeyFromObject(&orphaned), &pvc); err != nil {
				t.Fatalf("failed to get PVC: %v", err)
			}
			if owned := metav1.IsControlledBy(&pvc, tradeBot); owned != tt.wantApplied {
				t.Errorf("got PVC owned=%v, want %v", owned, tt.wantApplied)
			}
			if err := c.Get(ctx, key, &appsv1.StatefulSet{}); apierrors.IsNotFound(err) == tt.wantApplied {
				t.Errorf("got err=%v for the StatefulSet, want it applied=%v", err, tt.wantApplied)
			}
		})
	}
}

// TestReconcile_RejectsJobMode covers Reconcile's own defensive guard
// (P6-4/P6-5) against a Job-mode TradeBot (freqtrade_command set to a
// one-shot command) - normal create/update traffic can never actually
// reach this: v1beta1 is the storage version, so the conversion webhook
// already rejects it (see api/v1alpha1/tradebot_conversion.go and
// controllers/tradebot/conversion_test.go). This exercises Reconcile
// against a fake client specifically because a fake client has no
// conversion webhook at all, letting this construct the one state that
// check can't reach: a TradeBot already stored as v1alpha1 bytes from
// before the migration to v1beta1 as storage version.
func TestReconcile_RejectsJobMode(t *testing.T) {
	scheme := newWorkloadStatusScheme(t)
	tradeBot := &freqtradev1alpha1.TradeBot{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-bot", Namespace: "trading", Finalizers: []string{BotFinalizer},
		},
		Spec: freqtradev1alpha1.TradeBotSpec{
			FreqtradeCommand: "backtesting", Strategy: "some-strategy", Config: "some-config",
		},
	}
	tradeBotBeta := betaMirrorOf(tradeBot)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(tradeBot, tradeBotBeta).
		WithStatusSubresource(tradeBot, tradeBotBeta).
		Build()
	r := &Reconciler{Client: c, Scheme: scheme}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-bot", Namespace: "trading"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// patchTradeBotStatus (P4-4) persists through v1beta1 - see
	// betaMirrorOf's doc comment - so that's the version to re-fetch to
	// observe the write.
	var got freqtradev1beta1.TradeBot
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("failed to get TradeBot: %v", err)
	}
	cond := findStatusCondition(got.Status.Conditions, freqtradev1alpha1.ConditionConfigResolved)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != freqtradev1alpha1.ReasonJobModeRemoved {
		t.Fatalf("expected ConfigResolved=False/JobModeRemoved, got %+v", got.Status.Conditions)
	}

	// Confirms this never even attempted resource reconciliation - a
	// missing Strategy/TradeBotConfig (both "some-strategy"/"some-config"
	// here, neither seeded) would otherwise surface as its own,
	// different-reason failure first.
	err := c.Get(context.Background(), req.NamespacedName, &appsv1.StatefulSet{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected no StatefulSet to be created, got err=%v", err)
	}
}
