package v1alpha1

import (
	"encoding/json"
	"fmt"
	"maps"

	"github.com/ark-sys/freqtrade-operator/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/conversion"
)

// StateAnnotation carries spec.state: Stopped through v1alpha1, which has no
// field for it. Any v1alpha1 write goes through that version and back, also one
// to the status subresource: the API server puts the old spec back there, but
// as converted to the version of the request. Without this, a status write
// would set a stopped bot to Running. ConvertFrom adds it and ConvertTo takes it
// out again, so it is never stored.
const StateAnnotation = "freqtrade.io/v1beta1-spec-state"

// ConvertTo converts this v1alpha1 TradeBot to the v1beta1 Hub (P6-5).
// Fails loudly, per the plan's own instruction, rather than silently
// dropping data a v1beta1 TradeBot has no field for: a Job-mode TradeBot
// (freqtrade_command anything but "trade") has no v1beta1 equivalent at
// all - Backtest is that equivalent now (D1, P6-1). Converting one needs
// a real migration (create an equivalent Backtest) before it can become
// a v1beta1 object, not an automatic, lossy one. (TradeBotConfig's own
// conversion - api/v1alpha1/tradebotconfig_conversion.go - is the one
// that similarly rejects plaintext credential fields; TradeBot itself
// never carries any.)
func (t *TradeBot) ConvertTo(dstRaw conversion.Hub) error {
	dst := dstRaw.(*v1beta1.TradeBot)

	cmd := t.Spec.FreqtradeCommand
	if cmd != "" && cmd != "trade" {
		return fmt.Errorf(
			"TradeBot %s/%s has spec.freqtrade_command=%q - v1beta1 TradeBot is trade-only (P6-4); "+
				"one-shot runs (backtesting, hyperopt, ...) have no v1beta1 TradeBot equivalent, use a Backtest instead",
			t.Namespace, t.Name, cmd,
		)
	}

	dst.ObjectMeta = t.ObjectMeta
	dst.Annotations = withoutStateAnnotation(t.Annotations)
	// Nothing validates the result, so no other value may get through.
	if t.Annotations[StateAnnotation] == v1beta1.TradeBotStateStopped {
		dst.Spec.State = v1beta1.TradeBotStateStopped
	}

	dst.Spec.ConfigRef.Name = t.Spec.Config
	dst.Spec.StrategyRef.Name = t.Spec.Strategy
	dst.Spec.UpdateStrategy = t.Spec.UpdateStrategy

	if t.Spec.App != nil {
		var app v1beta1.TBAppConfig
		if err := convertJSON(t.Spec.App, &app); err != nil {
			return fmt.Errorf("converting spec.app: %w", err)
		}
		dst.Spec.App = &app
	}
	if t.Spec.Introspection != nil {
		var introspection v1beta1.IntrospectionSpec
		if err := convertJSON(t.Spec.Introspection, &introspection); err != nil {
			return fmt.Errorf("converting spec.introspection: %w", err)
		}
		dst.Spec.Introspection = &introspection
	}

	dst.Status.Phase = t.Status.Phase
	dst.Status.Message = t.Status.Message
	dst.Status.Conditions = t.Status.Conditions
	dst.Status.ObservedGeneration = t.Status.ObservedGeneration
	dst.Status.AppliedConfigHash = t.Status.AppliedConfigHash
	dst.Status.ResolvedImage = t.Status.ResolvedImage
	if t.Status.Bot != nil {
		var bot v1beta1.BotStatus
		if err := convertJSON(t.Status.Bot, &bot); err != nil {
			return fmt.Errorf("converting status.bot: %w", err)
		}
		dst.Status.Bot = &bot
	}

	return nil
}

// ConvertFrom converts the v1beta1 Hub to this v1alpha1 TradeBot -
// unlike ConvertTo, always succeeds: everything a v1beta1 TradeBot can
// express, a v1alpha1 one already could (trade mode was always its
// default) or carries as StateAnnotation, so there's no lossy or rejected
// direction converting down.
func (t *TradeBot) ConvertFrom(srcRaw conversion.Hub) error {
	src := srcRaw.(*v1beta1.TradeBot)

	t.ObjectMeta = src.ObjectMeta
	t.Annotations = withoutStateAnnotation(src.Annotations)
	// Running needs no annotation, it is the default of the field.
	if src.Spec.State == v1beta1.TradeBotStateStopped {
		t.Annotations = maps.Clone(t.Annotations)
		if t.Annotations == nil {
			t.Annotations = map[string]string{}
		}
		t.Annotations[StateAnnotation] = src.Spec.State
	}

	t.Spec.Config = src.Spec.ConfigRef.Name
	t.Spec.Strategy = src.Spec.StrategyRef.Name
	t.Spec.UpdateStrategy = src.Spec.UpdateStrategy
	// FreqtradeCommand/FreqtradeArguments/Data have no v1beta1 source -
	// left at their zero value, which is exactly "trade" (the default a
	// blank FreqtradeCommand already means).
	//
	// src.Spec.State (P4-4) has no v1alpha1 field either, see StateAnnotation.
	// A v1alpha1 client that replaces the whole object, from a manifest for
	// example, doesn't send the annotation, and that would still set a
	// Stopped bot back to Running. api/v1alpha1/tradebot_webhook.go's
	// validate refuses such writes.

	if src.Spec.App != nil {
		var app TBAppConfig
		if err := convertJSON(src.Spec.App, &app); err != nil {
			return fmt.Errorf("converting spec.app: %w", err)
		}
		t.Spec.App = &app
	}
	if src.Spec.Introspection != nil {
		var introspection IntrospectionSpec
		if err := convertJSON(src.Spec.Introspection, &introspection); err != nil {
			return fmt.Errorf("converting spec.introspection: %w", err)
		}
		t.Spec.Introspection = &introspection
	}

	t.Status.Phase = src.Status.Phase
	t.Status.Message = src.Status.Message
	t.Status.Conditions = src.Status.Conditions
	t.Status.ObservedGeneration = src.Status.ObservedGeneration
	t.Status.AppliedConfigHash = src.Status.AppliedConfigHash
	t.Status.ResolvedImage = src.Status.ResolvedImage
	if src.Status.Bot != nil {
		var bot BotStatus
		if err := convertJSON(src.Status.Bot, &bot); err != nil {
			return fmt.Errorf("converting status.bot: %w", err)
		}
		t.Status.Bot = &bot
	}

	return nil
}

// withoutStateAnnotation returns annotations without StateAnnotation. The map
// belongs to the object being converted, so it is copied if it has to change.
func withoutStateAnnotation(annotations map[string]string) map[string]string {
	if _, ok := annotations[StateAnnotation]; !ok {
		return annotations
	}
	annotations = maps.Clone(annotations)
	delete(annotations, StateAnnotation)
	return annotations
}

// convertJSON round-trips src through JSON to populate dst - used for
// sub-structs that are field-for-field identical between v1alpha1 and
// v1beta1 (TBAppConfig and everything under it, IntrospectionSpec,
// BotStatus): each version needs its own locally-defined Go type (a type
// alias across the two packages isn't available - see
// api/v1beta1/tradebot_types.go's own doc comment on why), but the actual
// conversion is a pure pass-through as long as both copies' json tags
// agree, which is true by construction for every use here and is exactly
// what this file's round-trip fuzz tests verify - a tag mismatch fails a
// fuzz round-trip immediately rather than sitting undetected.
func convertJSON(src, dst any) error {
	data, err := json.Marshal(src)
	if err != nil {
		return fmt.Errorf("marshaling for conversion: %w", err)
	}
	return json.Unmarshal(data, dst)
}
