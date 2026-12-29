package tradebot

import (
	"context"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	freqtradev1beta1 "github.com/ark-sys/freqtrade-operator/api/v1beta1"
	"github.com/ark-sys/freqtrade-operator/controllers/shared"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/resources"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// configRefField/strategyRefField double as field-index names and the
	// refField EnqueueTradeBotsByConfigRef filters its List by.
	configRefField   = "spec.config"
	strategyRefField = "spec.strategy"
	// defaultMaxConcurrentReconciles applies when MaxConcurrentReconciles is
	// unset - safe above 1 since P0-5 stopped finalizeTradeBot from blocking.
	defaultMaxConcurrentReconciles = 4
)

// indexTradeBotRef indexes one TradeBot spec reference field, so Watches()
// can look up referencing TradeBots directly instead of listing every one.
func indexTradeBotRef(mgr ctrl.Manager, field string, get func(*freqtradev1alpha1.TradeBot) string) error {
	return mgr.GetFieldIndexer().IndexField(context.Background(), &freqtradev1alpha1.TradeBot{}, field,
		func(obj client.Object) []string {
			if v := get(obj.(*freqtradev1alpha1.TradeBot)); v != "" {
				return []string{v}
			}
			return nil
		})
}

// tradeBotForPVC maps a user-data PVC to its TradeBot by name. Owns() can't:
// it goes by the owner reference, which a preserved PVC doesn't have. A PVC
// that only happens to have such a name costs one lookup of a TradeBot that
// doesn't exist.
func tradeBotForPVC(_ context.Context, pvc client.Object) []reconcile.Request {
	name, ok := resources.TradeBotNameForPVC(pvc.GetName())
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: pvc.GetNamespace()}}}
}

// stoppedBotPolled lets a poll result through if spec.state is Stopped and the
// bot was seen in another state, or StateReconciled doesn't say yet what the
// poll found. A restarted pod trades again, and nothing else tells Reconcile.
//
// It lets nothing through for a bot that should be Running. Somebody may have
// stopped that one in FreqUI or Telegram, and a reconcile starts it again.
//
// Only the poller changes LastPollTime, so the reconciler's own status writes
// don't pass, and a bot that won't stop is told again once per poll.
var stoppedBotPolled = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, tradeBot := e.ObjectOld.(*freqtradev1beta1.TradeBot), e.ObjectNew.(*freqtradev1beta1.TradeBot)
		bot, conditions := tradeBot.Status.Bot, tradeBot.Status.Conditions
		if tradeBot.Spec.State != freqtradev1beta1.TradeBotStateStopped || bot == nil ||
			(before.Status.Bot != nil && bot.LastPollTime.Equal(before.Status.Bot.LastPollTime)) {
			return false
		}
		reconciled := meta.FindStatusCondition(conditions, freqtradev1alpha1.ConditionStateReconciled)
		if !meta.IsStatusConditionTrue(conditions, freqtradev1alpha1.ConditionBotReachable) {
			return reconciled == nil || reconciled.Reason != freqtradev1alpha1.ReasonBotUnreachable
		}
		return bot.State != stateStopped || reconciled == nil || reconciled.Status != metav1.ConditionTrue
	},
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := indexTradeBotRef(mgr, configRefField,
		func(t *freqtradev1alpha1.TradeBot) string { return t.Spec.Config }); err != nil {
		return err
	}
	if err := indexTradeBotRef(mgr, strategyRefField,
		func(t *freqtradev1alpha1.TradeBot) string { return t.Spec.Strategy }); err != nil {
		return err
	}

	// Generation only bumps on a spec change for types with a status
	// subresource (all four CRDs here). AnnotationChangedPredicate is ORed
	// in for TradeBot alone: freqtrade.io/preserve-data is an annotation.
	tradeBotChanged := predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})
	specChanged := predicate.GenerationChangedPredicate{}
	// Owned built-ins have no generation of their own; reconciling on any
	// change is fine now that doing so is a no-op when nothing actually
	// changed (server-side apply + PatchStatus, P2-1).
	ownedResourceChanged := predicate.ResourceVersionChangedPredicate{}

	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}

	maxReconciles := defaultMaxConcurrentReconciles
	if r.MaxConcurrentReconciles > 0 {
		maxReconciles = r.MaxConcurrentReconciles
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&freqtradev1alpha1.TradeBot{}, builder.WithPredicates(tradeBotChanged)).
		// v1beta1, because v1alpha1 has no spec.state.
		Watches(&freqtradev1beta1.TradeBot{}, &handler.EnqueueRequestForObject{},
			builder.WithPredicates(stoppedBotPolled)).
		// The version Reconcile lists. Each version has a watch and a cache of
		// its own, so an event for the other one can come before the list has
		// the change, and nothing brings a running bot back for a second look.
		Watches(&freqtradev1beta1.FreqUI{},
			handler.EnqueueRequestsFromMapFunc(shared.EnqueueTradeBotsByFreqUIRef(mgr.GetClient())),
			builder.WithPredicates(specChanged)).
		// Without these two, editing a TradeBotConfig/Strategy never
		// re-renders the referencing config Secret - the bug the old
		// hand-written predicates hid.
		Watches(&freqtradev1alpha1.TradeBotConfig{},
			handler.EnqueueRequestsFromMapFunc(shared.EnqueueTradeBotsByConfigRef(mgr.GetClient(), configRefField)),
			builder.WithPredicates(specChanged)).
		Watches(&freqtradev1alpha1.Strategy{},
			handler.EnqueueRequestsFromMapFunc(shared.EnqueueTradeBotsByConfigRef(mgr.GetClient(), strategyRefField)),
			builder.WithPredicates(specChanged)).
		Owns(&corev1.Secret{}, builder.WithPredicates(ownedResourceChanged)).
		Owns(&corev1.ConfigMap{}, builder.WithPredicates(ownedResourceChanged)).
		Owns(&corev1.Service{}, builder.WithPredicates(ownedResourceChanged)).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(tradeBotForPVC),
			builder.WithPredicates(ownedResourceChanged)).
		Owns(&appsv1.StatefulSet{}, builder.WithPredicates(ownedResourceChanged)).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxReconciles}).
		Complete(r)
}
