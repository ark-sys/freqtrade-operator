package tradebot

import (
	"context"
	"strings"
	"testing"
	"time"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/resources"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestFinalizeTradeBot_NeverBlocks covers the P0-5 fix: finalizeTradeBot must
// return quickly and report "not done yet" via its bool result instead of
// blocking this reconcile worker until the StatefulSet actually scales down
// (MaxConcurrentReconciles is 1, so blocking here stalls every other
// TradeBot too).
func TestFinalizeTradeBot_NeverBlocks(t *testing.T) {
	scheme := newWorkloadStatusScheme(t)

	t.Run("no StatefulSet completes immediately", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		r := &Reconciler{Client: c, APIReader: c}
		tradeBot := &freqtradev1alpha1.TradeBot{
			ObjectMeta: metav1.ObjectMeta{
				Name: "my-bot", Namespace: "trading",
				DeletionTimestamp: &metav1.Time{Time: time.Now()},
				Finalizers:        []string{BotFinalizer},
			},
		}

		done, err := r.finalizeTradeBot(context.Background(), tradeBot)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !done {
			t.Error("expected finalization to complete when there's no StatefulSet to scale down")
		}
	})

	t.Run("StatefulSet not yet requested to scale down triggers one update and reports not done", func(t *testing.T) {
		replicas := int32(1)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "my-bot", Namespace: "trading"},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
			Status:     appsv1.StatefulSetStatus{Replicas: 1, ReadyReplicas: 1},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sts).WithStatusSubresource(sts).Build()
		r := &Reconciler{Client: c, APIReader: c}
		tradeBot := &freqtradev1alpha1.TradeBot{
			ObjectMeta: metav1.ObjectMeta{
				Name: "my-bot", Namespace: "trading",
				DeletionTimestamp: &metav1.Time{Time: time.Now()},
			},
		}

		done, err := r.finalizeTradeBot(context.Background(), tradeBot)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if done {
			t.Error("expected finalization to report not-done immediately after requesting scale-down")
		}

		var got appsv1.StatefulSet
		if err := c.Get(context.Background(), types.NamespacedName{Name: "my-bot", Namespace: "trading"}, &got); err != nil {
			t.Fatalf("failed to get StatefulSet: %v", err)
		}
		if got.Spec.Replicas == nil || *got.Spec.Replicas != 0 {
			t.Errorf("expected Spec.Replicas to be requested as 0, got %v", got.Spec.Replicas)
		}
	})

	t.Run("scale-down requested but status not yet caught up reports not done", func(t *testing.T) {
		replicas := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "my-bot", Namespace: "trading"},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
			Status:     appsv1.StatefulSetStatus{Replicas: 1, ReadyReplicas: 1}, // pod hasn't terminated yet
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sts).WithStatusSubresource(sts).Build()
		r := &Reconciler{Client: c, APIReader: c}
		tradeBot := &freqtradev1alpha1.TradeBot{
			ObjectMeta: metav1.ObjectMeta{
				Name: "my-bot", Namespace: "trading",
				DeletionTimestamp: &metav1.Time{Time: time.Now()}, // well within the grace period
			},
		}

		done, err := r.finalizeTradeBot(context.Background(), tradeBot)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if done {
			t.Error("expected finalization to wait while the StatefulSet is still scaling down")
		}
	})

	t.Run("grace period exceeded proceeds anyway and records a Warning event", func(t *testing.T) {
		replicas := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "my-bot", Namespace: "trading"},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
			Status:     appsv1.StatefulSetStatus{Replicas: 1, ReadyReplicas: 1}, // still stuck
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sts).WithStatusSubresource(sts).Build()
		recorder := record.NewFakeRecorder(10)
		r := &Reconciler{Client: c, APIReader: c, FinalizerGracePeriod: time.Minute, Recorder: recorder}
		tradeBot := &freqtradev1alpha1.TradeBot{
			ObjectMeta: metav1.ObjectMeta{
				Name: "my-bot", Namespace: "trading",
				DeletionTimestamp: &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}, // past the 1-minute grace period
			},
		}

		done, err := r.finalizeTradeBot(context.Background(), tradeBot)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !done {
			t.Error("expected finalization to proceed once the grace period is exceeded, even with a stuck StatefulSet")
		}

		select {
		case event := <-recorder.Events:
			if !strings.Contains(event, "Warning") || !strings.Contains(event, "FinalizerGracePeriodExceeded") {
				t.Errorf("expected a Warning FinalizerGracePeriodExceeded event, got %q", event)
			}
		default:
			t.Error("expected a FinalizerGracePeriodExceeded event to be recorded, got none")
		}
	})

	t.Run("StatefulSet already fully scaled down completes", func(t *testing.T) {
		replicas := int32(0)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "my-bot", Namespace: "trading"},
			Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
			Status:     appsv1.StatefulSetStatus{Replicas: 0, ReadyReplicas: 0},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sts).WithStatusSubresource(sts).Build()
		r := &Reconciler{Client: c, APIReader: c}
		tradeBot := &freqtradev1alpha1.TradeBot{
			ObjectMeta: metav1.ObjectMeta{
				Name: "my-bot", Namespace: "trading",
				DeletionTimestamp: &metav1.Time{Time: time.Now()},
			},
		}

		done, err := r.finalizeTradeBot(context.Background(), tradeBot)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !done {
			t.Error("expected finalization to complete once the StatefulSet is fully scaled down")
		}
	})
}

// deletedBotWithOwnedPVC is a TradeBot being deleted while its PVC still has
// the owner reference an operator up to v0.1.2 set, next to someone else's.
func deletedBotWithOwnedPVC(
	annotations map[string]string,
) (*freqtradev1alpha1.TradeBot, *corev1.PersistentVolumeClaim) {
	tradeBot := &freqtradev1alpha1.TradeBot{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-bot", Namespace: "trading", UID: "bot-uid", Annotations: annotations,
			DeletionTimestamp: &metav1.Time{Time: time.Now()}, Finalizers: []string{BotFinalizer},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: resources.UserDataPVCName(tradeBot.Name), Namespace: tradeBot.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "freqtrade.io/v1alpha1", Kind: "TradeBot", Name: tradeBot.Name, UID: tradeBot.UID},
				{APIVersion: "v1", Kind: "ConfigMap", Name: "someone-else", UID: "other-uid"},
			},
		},
	}
	return tradeBot, pvc
}

func TestFinalizeTradeBot_ReleasesPreservedPVCBeforeScalingDown(t *testing.T) {
	ctx := context.Background()
	tradeBot, pvc := deletedBotWithOwnedPVC(map[string]string{preserveDataAnnotation: "true"})
	replicas := int32(1)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: tradeBot.Name, Namespace: tradeBot.Namespace},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
		Status:     appsv1.StatefulSetStatus{Replicas: 1, ReadyReplicas: 1},
	}
	c := fake.NewClientBuilder().WithScheme(newWorkloadStatusScheme(t)).
		WithObjects(pvc, sts).WithStatusSubresource(sts).Build()
	r := &Reconciler{Client: c, APIReader: c}

	done, err := r.finalizeTradeBot(ctx, tradeBot)
	if err != nil || done {
		t.Fatalf("expected the first pass to wait for the scale-down, got done=%v err=%v", done, err)
	}
	var got corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKeyFromObject(pvc), &got); err != nil {
		t.Fatalf("failed to get PVC: %v", err)
	}
	if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].UID != "other-uid" {
		t.Errorf("expected only the TradeBot's own reference gone after the first pass, got %+v", got.OwnerReferences)
	}
	// Marked at the end only: the reconciler watches this PVC, so writing a
	// new timestamp on every pass would have it chase its own updates.
	if _, ok := got.Annotations["freqtrade.io/preserved-at"]; ok {
		t.Errorf("expected no preserved-at before the bot has stopped, got %v", got.Annotations)
	}

	if err := c.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
		t.Fatalf("failed to get StatefulSet: %v", err)
	}
	sts.Status = appsv1.StatefulSetStatus{}
	if err := c.Status().Update(ctx, sts); err != nil {
		t.Fatalf("failed to update StatefulSet status: %v", err)
	}
	done, err = r.finalizeTradeBot(ctx, tradeBot)
	if err != nil || !done {
		t.Fatalf("expected the second pass to complete, got done=%v err=%v", done, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(pvc), &got); err != nil {
		t.Fatalf("failed to get PVC: %v", err)
	}
	if got.Annotations["freqtrade.io/preserved-from"] != tradeBot.Name ||
		got.Annotations["freqtrade.io/preserved-at"] == "" {
		t.Errorf("expected preserved-from and preserved-at, got %v", got.Annotations)
	}
}

func TestFinalizeTradeBot_RetriesWhenThePVCChangedMeanwhile(t *testing.T) {
	ctx := context.Background()
	tradeBot, pvc := deletedBotWithOwnedPVC(map[string]string{preserveDataAnnotation: "true"})
	conflicts := 1
	c := fake.NewClientBuilder().WithScheme(newWorkloadStatusScheme(t)).WithObjects(pvc).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if conflicts > 0 {
					conflicts--
					return apierrors.NewConflict(corev1.Resource("persistentvolumeclaims"), obj.GetName(), nil)
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
	r := &Reconciler{Client: c, APIReader: c}

	if done, err := r.finalizeTradeBot(ctx, tradeBot); err != nil || done {
		t.Fatalf("expected a conflict to be retried on the next pass, got done=%v err=%v", done, err)
	}
	if done, err := r.finalizeTradeBot(ctx, tradeBot); err != nil || !done {
		t.Fatalf("expected the next pass to complete, got done=%v err=%v", done, err)
	}
	var got corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKeyFromObject(pvc), &got); err != nil {
		t.Fatalf("failed to get PVC: %v", err)
	}
	if got.Annotations["freqtrade.io/preserved-from"] != tradeBot.Name {
		t.Errorf("expected preserved-from after the retry, got %v", got.Annotations)
	}
}

func TestFinalizeTradeBot_LeavesPVCAloneWithoutTheAnnotation(t *testing.T) {
	for _, annotations := range []map[string]string{nil, {preserveDataAnnotation: "false"}} {
		tradeBot, pvc := deletedBotWithOwnedPVC(annotations)
		c := fake.NewClientBuilder().WithScheme(newWorkloadStatusScheme(t)).WithObjects(pvc).Build()
		r := &Reconciler{Client: c, APIReader: c}

		if done, err := r.finalizeTradeBot(context.Background(), tradeBot); err != nil || !done {
			t.Fatalf("expected finalization to complete, got done=%v err=%v", done, err)
		}
		var got corev1.PersistentVolumeClaim
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(pvc), &got); err != nil {
			t.Fatalf("failed to get PVC: %v", err)
		}
		if len(got.OwnerReferences) != 2 || len(got.Annotations) != 0 {
			t.Errorf("annotations %v: expected the PVC untouched, got references %+v and annotations %v",
				annotations, got.OwnerReferences, got.Annotations)
		}
	}
}

func TestFinalizerDeadlinePassed(t *testing.T) {
	r := &Reconciler{FinalizerGracePeriod: time.Minute}

	noDeletionTimestamp := &freqtradev1alpha1.TradeBot{}
	if r.finalizerDeadlinePassed(noDeletionTimestamp) {
		t.Error("expected false when DeletionTimestamp is nil")
	}

	withinGracePeriod := &freqtradev1alpha1.TradeBot{
		ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{Time: time.Now()}},
	}
	if r.finalizerDeadlinePassed(withinGracePeriod) {
		t.Error("expected false within the grace period")
	}

	pastGracePeriod := &freqtradev1alpha1.TradeBot{
		ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}},
	}
	if !r.finalizerDeadlinePassed(pastGracePeriod) {
		t.Error("expected true once the grace period has elapsed")
	}
}
