package shared

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestReleasePVC_KeepsAReferenceTheCacheHasNotSeen covers a cached PVC on
// which ours is the only owner reference, while somebody added another one
// since.
func TestReleasePVC_KeepsAReferenceTheCacheHasNotSeen(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "trading", UID: "owner-uid"}}
	ours := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: owner.Name, UID: owner.UID}
	other := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "someone-else", UID: "other-uid"}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "data", Namespace: owner.Namespace, OwnerReferences: []metav1.OwnerReference{ours, other},
	}}

	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pvc).Build()
	cached := interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			obj.SetOwnerReferences([]metav1.OwnerReference{ours})
			return nil
		},
	})

	if err := ReleasePVC(ctx, cached, owner, pvc.Name); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var got corev1.PersistentVolumeClaim
	if err := live.Get(ctx, client.ObjectKeyFromObject(pvc), &got); err != nil {
		t.Fatalf("failed to get PVC: %v", err)
	}
	if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].UID != other.UID {
		t.Errorf("expected only our own reference gone, got %+v", got.OwnerReferences)
	}
}
