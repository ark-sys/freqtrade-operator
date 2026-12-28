package v1alpha1

import (
	"context"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/ark-sys/freqtrade-operator/api/v1beta1"
)

// TestTradeBotValidator_StoppedBot: only a write that came in as v1alpha1
// loses spec.state. Without a request, or without a version in it, the
// validator has to assume that.
func TestTradeBotValidator_StoppedBot(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{AddToScheme, v1beta1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	meta := metav1.ObjectMeta{Name: "my-bot", Namespace: "trading"}
	validator := &TradeBotCustomValidator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&Strategy{ObjectMeta: meta}, &TradeBotConfig{ObjectMeta: meta},
		&v1beta1.TradeBot{ObjectMeta: meta, Spec: v1beta1.TradeBotSpec{State: v1beta1.TradeBotStateStopped}},
	).Build()}

	requestAs := func(kind *metav1.GroupVersionKind) context.Context {
		return admission.NewContextWithRequest(context.Background(), admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				// What the object was converted to, always v1alpha1 here.
				Kind:        metav1.GroupVersionKind{Group: GroupVersion.Group, Version: "v1alpha1", Kind: "TradeBot"},
				RequestKind: kind,
			},
		})
	}
	version := func(v string) *metav1.GroupVersionKind {
		return &metav1.GroupVersionKind{Group: GroupVersion.Group, Version: v, Kind: "TradeBot"}
	}
	for _, tt := range []struct {
		name     string
		ctx      context.Context
		strategy string
		wantErr  string
	}{
		{"v1beta1 request", requestAs(version("v1beta1")), "my-bot", ""},
		{"v1beta1 request with a wrong strategy", requestAs(version("v1beta1")), "nonexistent", "not found"},
		{"v1alpha1 request", requestAs(version("v1alpha1")), "my-bot", "spec.state=Stopped"},
		{"request without its original version", requestAs(nil), "my-bot", "spec.state=Stopped"},
		{"no request", context.Background(), "my-bot", "spec.state=Stopped"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tradeBot := &TradeBot{ObjectMeta: meta, Spec: TradeBotSpec{Strategy: tt.strategy, Config: "my-bot"}}
			_, err := validator.ValidateUpdate(tt.ctx, tradeBot, tradeBot)
			if tt.wantErr == "" && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("expected an error with %q, got %v", tt.wantErr, err)
			}
		})
	}
}
