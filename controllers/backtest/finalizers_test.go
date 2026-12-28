package backtest

import (
	"context"
	"strings"
	"testing"

	freqtradev1beta1 "github.com/ark-sys/freqtrade-operator/api/v1beta1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newFinalizerTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	if err := freqtradev1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add v1beta1 to scheme: %v", err)
	}
	return scheme
}

func TestFinalizeBacktest_DeletePolicyIsANoOp(t *testing.T) {
	scheme := newFinalizerTestScheme(t)
	backtest := &freqtradev1beta1.Backtest{
		ObjectMeta: metav1.ObjectMeta{Name: "my-run", Namespace: "trading", UID: "abc"},
		// RetentionPolicy unset - defaults to Delete.
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-run-results", Namespace: "trading",
			OwnerReferences: []metav1.OwnerReference{{UID: "abc", Name: "my-run"}},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(backtest, pvc).Build()
	r := &Reconciler{Client: c}

	if err := r.finalizeBacktest(context.Background(), backtest); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var got corev1.PersistentVolumeClaim
	key := types.NamespacedName{Name: "my-run-results", Namespace: "trading"}
	if err := c.Get(context.Background(), key, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.OwnerReferences) != 1 {
		t.Errorf("expected the owner reference to be left alone under RetentionPolicy: Delete, got %+v", got.OwnerReferences)
	}
}

func TestFinalizeBacktest_RetainStripsOwnerReferenceAndAnnotates(t *testing.T) {
	scheme := newFinalizerTestScheme(t)
	backtest := &freqtradev1beta1.Backtest{
		ObjectMeta: metav1.ObjectMeta{Name: "my-run", Namespace: "trading", UID: "abc"},
		Spec: freqtradev1beta1.BacktestSpec{
			RunSpec: freqtradev1beta1.RunSpec{Results: &freqtradev1beta1.ResultsSpec{RetentionPolicy: "Retain"}},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-run-results", Namespace: "trading",
			OwnerReferences: []metav1.OwnerReference{{UID: "abc", Name: "my-run"}, {UID: "other", Name: "someone-else"}},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(backtest, pvc).Build()
	r := &Reconciler{Client: c}

	if err := r.finalizeBacktest(context.Background(), backtest); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var got corev1.PersistentVolumeClaim
	key := types.NamespacedName{Name: "my-run-results", Namespace: "trading"}
	if err := c.Get(context.Background(), key, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].UID != "other" {
		t.Errorf("expected only the Backtest's own owner reference removed, got %+v", got.OwnerReferences)
	}
	if got.Annotations["freqtrade.io/preserved-from"] != "my-run" {
		t.Errorf("expected preserved-from annotation, got %v", got.Annotations)
	}
	if _, ok := got.Annotations["freqtrade.io/preserved-at"]; !ok {
		t.Error("expected preserved-at annotation to be set")
	}
}

func TestFinalizeBacktest_RetainWithMissingPVCIsANoOp(t *testing.T) {
	scheme := newFinalizerTestScheme(t)
	backtest := &freqtradev1beta1.Backtest{
		ObjectMeta: metav1.ObjectMeta{Name: "my-run", Namespace: "trading", UID: "abc"},
		Spec: freqtradev1beta1.BacktestSpec{
			RunSpec: freqtradev1beta1.RunSpec{Results: &freqtradev1beta1.ResultsSpec{RetentionPolicy: "Retain"}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(backtest).Build()
	r := &Reconciler{Client: c}

	if err := r.finalizeBacktest(context.Background(), backtest); err != nil {
		t.Fatalf("expected a missing PVC to be a no-op, got error: %v", err)
	}
}

// TestReconcile_RetainReportsAFailedRelease uses a Backtest that finished long
// ago and whose Job is reaped. Its WorkloadReady condition is all that says so:
// reporting the error there would run the backtest again.
func TestReconcile_RetainReportsAFailedRelease(t *testing.T) {
	ctx := context.Background()
	scheme := newFinalizerTestScheme(t)
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add batchv1 to scheme: %v", err)
	}
	const outcome = "Job failed; check pod logs"
	backtest := &freqtradev1beta1.Backtest{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-run", Namespace: "trading", UID: "abc", Finalizers: []string{BacktestFinalizer},
		},
		Spec: freqtradev1beta1.BacktestSpec{
			RunSpec: freqtradev1beta1.RunSpec{Results: &freqtradev1beta1.ResultsSpec{RetentionPolicy: "Retain"}},
		},
		Status: freqtradev1beta1.BacktestStatus{
			Phase: "Failed", Message: outcome,
			Conditions: []metav1.Condition{{
				Type: freqtradev1beta1.ConditionWorkloadReady, Status: metav1.ConditionFalse,
				Reason: freqtradev1beta1.ReasonWorkloadFailed, Message: outcome,
			}},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "my-run-results", Namespace: "trading",
		OwnerReferences: []metav1.OwnerReference{{UID: "abc", Name: "my-run"}},
	}}
	refuse := true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(backtest, pvc).WithStatusSubresource(backtest).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				if refuse {
					return apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), obj.GetName(), nil)
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &Reconciler{Client: c, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(backtest)}

	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Error("expected the error returned as well, for the backoff")
	}
	var got freqtradev1beta1.Backtest
	if err := c.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatalf("failed to get Backtest: %v", err)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, freqtradev1beta1.ConditionReady)
	if ready == nil || ready.Reason != freqtradev1beta1.ReasonReconcileError ||
		!strings.Contains(got.Status.Message, "forbidden") {
		t.Errorf("expected the status to report the refused patch, got %+v", got.Status)
	}

	refuse = false
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := c.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatalf("failed to get Backtest: %v", err)
	}
	if got.Status.Phase != "Failed" || got.Status.Message != outcome {
		t.Errorf("expected the recorded outcome back, got phase %q and message %q", got.Status.Phase, got.Status.Message)
	}
}
