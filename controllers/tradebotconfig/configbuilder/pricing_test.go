package configbuilder

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestBuildConfig_UseOrderBookRendersTheValueItWasGiven guards against
// use_order_book: false being rendered as true, which made the bot price its
// orders off the order book when it was told not to. It reads the rendered
// config.json rather than BuildPricingConfig's own return value, so that a
// mixed-up entry/exit section fails too.
func TestBuildConfig_UseOrderBookRendersTheValueItWasGiven(t *testing.T) {
	tests := []struct {
		name         string
		useOrderBook *bool
		wantUse      interface{} // nil: the key is absent
		wantTop      interface{}
	}{
		{name: "false", useOrderBook: ptrBool(false), wantUse: false, wantTop: 3.0},
		{name: "true", useOrderBook: ptrBool(true), wantUse: true, wantTop: 3.0},
		{name: "unset", useOrderBook: nil},
	}
	sections := []struct {
		name  string
		other string
		set   func(*v1alpha1.TradeBotConfigSpec, *v1alpha1.PricingSpec)
	}{
		{
			name: "entry_pricing", other: "exit_pricing",
			set: func(s *v1alpha1.TradeBotConfigSpec, p *v1alpha1.PricingSpec) { s.EntryPricing = p },
		},
		{
			name: "exit_pricing", other: "entry_pricing",
			set: func(s *v1alpha1.TradeBotConfigSpec, p *v1alpha1.PricingSpec) { s.ExitPricing = p },
		},
	}

	for _, section := range sections {
		for _, tt := range tests {
			t.Run(section.name+"/"+tt.name, func(t *testing.T) {
				tradeBotConfig := &v1alpha1.TradeBotConfig{
					ObjectMeta: metav1.ObjectMeta{Name: "test-config", Namespace: "default"},
					Spec: v1alpha1.TradeBotConfigSpec{
						Bot:      &v1alpha1.BotConfig{},
						Exchange: &v1alpha1.ExchangeSpec{Name: "binance"},
					},
				}
				section.set(&tradeBotConfig.Spec, &v1alpha1.PricingSpec{
					PriceSide: "same", UseOrderBook: tt.useOrderBook, OrderBookTop: ptrInt(3),
				})

				c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).Build()
				data, err := BuildConfig(context.Background(), c, testBotName, testBotNamespace, tradeBotConfig, nil)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				var parsed map[string]interface{}
				if err := json.Unmarshal([]byte(data["config.json"]), &parsed); err != nil {
					t.Fatalf("config.json is not valid JSON: %v", err)
				}

				got, ok := parsed[section.name].(map[string]interface{})
				if !ok {
					t.Fatalf("expected a %s section, got %v", section.name, parsed[section.name])
				}
				if got["use_order_book"] != tt.wantUse {
					t.Errorf("use_order_book = %v, want %v", got["use_order_book"], tt.wantUse)
				}
				if got["order_book_top"] != tt.wantTop {
					t.Errorf("order_book_top = %v, want %v", got["order_book_top"], tt.wantTop)
				}
				if _, present := parsed[section.other]; present {
					t.Errorf("did not expect a %s section, got %v", section.other, parsed[section.other])
				}
			})
		}
	}
}
