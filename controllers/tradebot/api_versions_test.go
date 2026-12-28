package tradebot

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	freqtradev1beta1 "github.com/ark-sys/freqtrade-operator/api/v1beta1"
)

// v1alpha1 and v1beta1 of a kind are two watches with a cache each, and
// nothing says which one hears of a change first. This file covers what
// follows from that for a controller that uses both.

// kindSet collects this operator's own kinds, by version.
type kindSet struct {
	scheme *runtime.Scheme
	mu     sync.Mutex
	kinds  map[schema.GroupVersionKind]bool
}

func (s *kindSet) add(obj runtime.Object) {
	gvk, err := apiutil.GVKForObject(obj, s.scheme)
	if err != nil || gvk.Group != freqtradev1beta1.GroupVersion.Group {
		return
	}
	gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kinds[gvk] = true
}

func (s *kindSet) has(gvk schema.GroupVersionKind) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kinds[gvk]
}

// watchRecorder is a cache that only notes what a controller watches.
type watchRecorder struct {
	informertest.FakeInformers
	watched *kindSet
}

func (c *watchRecorder) GetInformer(
	_ context.Context, obj client.Object, _ ...cache.InformerGetOption,
) (cache.Informer, error) {
	c.watched.add(obj)
	return controllertest.NewFakeInformer(controllertest.Synced), nil
}

// TestReconcile_ReadsTheVersionItWatches fails when Reconcile reads a kind in
// a version the controller doesn't watch: the event then says nothing about
// what the read returns.
func TestReconcile_ReadsTheVersionItWatches(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	scheme := newWorkloadStatusScheme(t)
	read := &kindSet{scheme: scheme, kinds: map[schema.GroupVersionKind]bool{}}
	watched := &kindSet{scheme: scheme, kinds: map[schema.GroupVersionKind]bool{}}

	tradeBot := newTestTradeBot("my-bot", "my-strategy", "my-config", "trade")
	tradeBot.Finalizers = []string{BotFinalizer}
	beta := betaMirrorOf(tradeBot)
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: tradeBot.Name, Namespace: tradeBot.Namespace}}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(tradeBot, beta, sts, newTestStrategy("my-strategy"), newTestTradeBotConfig("my-config")).
		WithStatusSubresource(beta).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption) error {
				read.add(obj)
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				read.add(list)
				return c.List(ctx, list, opts...)
			},
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return nil
			},
		}).Build()
	// Reads through the APIReader aren't recorded: they go past the cache, so
	// they need no watch.
	apiServer := fake.NewClientBuilder().WithScheme(scheme).WithObjects(beta.DeepCopy()).Build()
	r := &Reconciler{Client: c, APIReader: apiServer, Scheme: scheme}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tradeBot)}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mgr, err := ctrl.NewManager(&rest.Config{}, ctrl.Options{
		Scheme:         scheme,
		Metrics:        metricsserver.Options{BindAddress: "0"},
		Controller:     config.Controller{SkipNameValidation: ptr.To(true)},
		MapperProvider: func(*rest.Config, *http.Client) (meta.RESTMapper, error) { return c.RESTMapper(), nil },
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return &watchRecorder{watched: watched}, nil
		},
	})
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("failed to set up controller: %v", err)
	}
	go func() { _ = mgr.Start(ctx) }()

	for gvk := range read.kinds {
		if gvk == freqtradev1beta1.GroupVersion.WithKind("TradeBot") {
			continue // see reconcileStateAndComputeRequeue
		}
		// The controller starts its watches in the background.
		if err := wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
			return watched.has(gvk), nil
		}); err != nil {
			t.Errorf("Reconcile reads %s, but the controller doesn't watch that version", gvk)
		}
	}
}

// watchGate sits between the API server and the informers of the suite's
// manager, so a spec can make one of them late.
type watchGate struct {
	mu   sync.Mutex
	held map[reflect.Type]chan struct{}
}

var testWatchGate = &watchGate{held: map[reflect.Type]chan struct{}{}}

// newInformer is for cache.Options.NewInformer.
func (g *watchGate) newInformer(
	lw toolscache.ListerWatcher, obj runtime.Object, resync time.Duration, indexers toolscache.Indexers,
) toolscache.SharedIndexInformer {
	upstream := toolscache.ToListerWatcherWithContext(lw)
	pass := func(event watch.Event) (watch.Event, bool) {
		g.mu.Lock()
		held := g.held[reflect.TypeOf(obj)]
		g.mu.Unlock()
		if held != nil {
			<-held
		}
		return event, true
	}
	return toolscache.NewSharedIndexInformer(&toolscache.ListWatch{
		ListWithContextFunc: upstream.ListWithContext,
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			w, err := upstream.WatchWithContext(ctx, options)
			if err != nil {
				return nil, err
			}
			return watch.Filter(w, pass), nil
		},
	}, obj, resync, indexers)
}

// hold keeps events for obj's kind and version from their informer until
// release is called, at the latest when the spec ends.
func (g *watchGate) hold(obj client.Object) (release func()) {
	held := make(chan struct{})
	g.mu.Lock()
	g.held[reflect.TypeOf(obj)] = held
	g.mu.Unlock()
	release = sync.OnceFunc(func() {
		g.mu.Lock()
		delete(g.held, reflect.TypeOf(obj))
		g.mu.Unlock()
		close(held)
	})
	DeferCleanup(release)
	return release
}

// On a bot that is Running, because nothing requeues that one.
var _ = Describe("when the v1beta1 cache is behind the v1alpha1 one", func() {
	const (
		// Leaves a v1alpha1 event the time to arrive and be reconciled.
		lag            = 2 * time.Second
		eventuallyPoll = 250 * time.Millisecond
	)

	createRunningBot := func(ctx context.Context, name string) types.NamespacedName {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, newTestStrategy(name))).To(Succeed())
		Expect(k8sClient.Create(ctx, newTestTradeBotConfig(name))).To(Succeed())
		tradeBot := newTestTradeBot(name, name, name, "trade")
		Expect(k8sClient.Create(ctx, tradeBot)).To(Succeed())
		DeferCleanup(k8sClient.Delete, tradeBot)
		key := client.ObjectKeyFromObject(tradeBot)

		// envtest has no StatefulSet controller to report this.
		Eventually(func(g Gomega) {
			var sts appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
			sts.Status.Replicas, sts.Status.ReadyReplicas = 1, 1
			g.Expect(k8sClient.Status().Update(ctx, &sts)).To(Succeed())
		}).WithPolling(eventuallyPoll).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, tradeBot)).To(Succeed())
			g.Expect(tradeBot.Status.Phase).To(Equal("Running"))
		}).WithPolling(eventuallyPoll).Should(Succeed())
		return key
	}

	It("picks up a new FreqUI, and later its deletion", func(ctx SpecContext) {
		key := createRunningBot(ctx, "lag-frequi")
		frequi := &freqtradev1beta1.FreqUI{
			ObjectMeta: metav1.ObjectMeta{Name: "lag-ui", Namespace: key.Namespace},
			Spec:       freqtradev1beta1.FreqUISpec{TradeBotRefs: []corev1.LocalObjectReference{{Name: key.Name}}},
		}
		allowsFreqUI := func(g Gomega) bool {
			var netpol networkingv1.NetworkPolicy
			g.Expect(k8sClient.Get(ctx, key, &netpol)).To(Succeed())
			g.Expect(netpol.Spec.Ingress).To(HaveLen(1))
			for _, peer := range netpol.Spec.Ingress[0].From {
				if peer.PodSelector != nil && peer.PodSelector.MatchLabels["app"] == frequi.Name {
					return true
				}
			}
			return false
		}

		release := testWatchGate.hold(&freqtradev1beta1.FreqUI{})
		Expect(k8sClient.Create(ctx, frequi)).To(Succeed())
		Consistently(allowsFreqUI).WithTimeout(lag).WithPolling(eventuallyPoll).Should(BeFalse())
		release()
		Eventually(allowsFreqUI).WithPolling(eventuallyPoll).Should(BeTrue())

		release = testWatchGate.hold(&freqtradev1beta1.FreqUI{})
		Expect(k8sClient.Delete(ctx, frequi)).To(Succeed())
		Consistently(allowsFreqUI).WithTimeout(lag).WithPolling(eventuallyPoll).Should(BeTrue())
		release()
		Eventually(allowsFreqUI).WithPolling(eventuallyPoll).Should(BeFalse())
	})

	// The controller watches v1alpha1 TradeBots and reads spec.state from
	// v1beta1, see reconcileStateAndComputeRequeue for why that is enough.
	It("acts on a changed spec.state", func(ctx SpecContext) {
		key := createRunningBot(ctx, "lag-state")
		var tradeBot freqtradev1beta1.TradeBot
		stateReconciled := func(g Gomega) string {
			g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			cond := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionStateReconciled)
			g.Expect(cond).NotTo(BeNil())
			return cond.Reason
		}

		// The poller doesn't run here. Report a bot it found running, and let
		// a reconcile see that.
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			meta.SetStatusCondition(&tradeBot.Status.Conditions, metav1.Condition{
				Type: freqtradev1alpha1.ConditionBotReachable, Status: metav1.ConditionTrue,
				Reason: freqtradev1alpha1.ReasonAsExpected,
			})
			tradeBot.Status.Bot = &freqtradev1beta1.BotStatus{State: "running"}
			g.Expect(k8sClient.Status().Update(ctx, &tradeBot)).To(Succeed())
			tradeBot.Annotations = map[string]string{"example.com/reconcile": "now"}
			g.Expect(k8sClient.Update(ctx, &tradeBot)).To(Succeed())
		}).Should(Succeed())
		Eventually(stateReconciled).WithPolling(eventuallyPoll).Should(Equal(freqtradev1alpha1.ReasonAsExpected))

		release := testWatchGate.hold(&freqtradev1beta1.TradeBot{})
		tradeBot.Spec.State = freqtradev1beta1.TradeBotStateStopped
		Expect(k8sClient.Update(ctx, &tradeBot)).To(Succeed())
		Consistently(stateReconciled).WithTimeout(lag).WithPolling(eventuallyPoll).
			Should(Equal(freqtradev1alpha1.ReasonAsExpected))
		release()
		// No bot answers in envtest, so the call fails. That it was made is
		// what counts.
		Eventually(stateReconciled).WithPolling(eventuallyPoll).
			Should(Equal(freqtradev1alpha1.ReasonStateChangeFailed))
	})
})

// TestReconcile_LooksAgainWhenTheV1beta1CacheIsBehind: the finalizer is removed
// from the v1beta1 copy. While that cache doesn't have the TradeBot, giving up
// would leave it in Terminating for good.
func TestReconcile_LooksAgainWhenTheV1beta1CacheIsBehind(t *testing.T) {
	tradeBot := &freqtradev1alpha1.TradeBot{ObjectMeta: metav1.ObjectMeta{
		Name: "my-bot", Namespace: "trading",
		DeletionTimestamp: &metav1.Time{Time: time.Now()}, Finalizers: []string{BotFinalizer},
	}}
	scheme := newWorkloadStatusScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tradeBot).Build()
	r := &Reconciler{Client: c, APIReader: c, Scheme: scheme}

	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tradeBot)})
	if err != nil || result.RequeueAfter == 0 {
		t.Errorf("expected another look later, got %+v err=%v", result, err)
	}
}
