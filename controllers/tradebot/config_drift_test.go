package tradebot

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/resources"
)

// updateStrategyAuto matches TradeBotSpec.UpdateStrategy's "Auto" enum value.
const updateStrategyAuto = "Auto"

// updateStakeAmount re-renders configName's Secret by changing the one
// field these specs care about, without ever touching the TradeBot itself -
// that's the whole point: config drift is about the Secret changing
// underneath an unrestarted workload.
func updateStakeAmount(ctx context.Context, configName, amount string) {
	var latestConfig freqtradev1alpha1.TradeBotConfig
	key := types.NamespacedName{Name: configName, Namespace: testNamespace}
	Expect(k8sClient.Get(ctx, key, &latestConfig)).To(Succeed())
	latestConfig.Spec.Bot.StakeAmount = amount
	Expect(k8sClient.Update(ctx, &latestConfig)).To(Succeed())
}

// setApp returns a function that sets a TradeBot's spec.app.
func setApp(app *freqtradev1alpha1.TBAppConfig) func(context.Context, types.NamespacedName) {
	return func(ctx context.Context, key types.NamespacedName) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			var tradeBot freqtradev1alpha1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			tradeBot.Spec.App = app
			g.Expect(k8sClient.Update(ctx, &tradeBot)).To(Succeed())
		}).Should(Succeed())
	}
}

// setScript returns a function that sets the script of a TradeBot's Strategy,
// which has the same name.
func setScript(script string) func(context.Context, types.NamespacedName) {
	return func(ctx context.Context, key types.NamespacedName) {
		GinkgoHelper()
		var strategy freqtradev1alpha1.Strategy
		Expect(k8sClient.Get(ctx, key, &strategy)).To(Succeed())
		strategy.Spec.Script = script
		Expect(k8sClient.Update(ctx, &strategy)).To(Succeed())
	}
}

// This file covers P2-4: config.json is mounted from a Secret and read once
// at freqtrade startup, so rewriting the Secret alone doesn't change what a
// running bot is doing. spec.updateStrategy: Manual (the default, D2) never
// lets a config change trigger a restart on its own - a bot may be holding
// open positions - and reports the pending restart via ConfigDrift instead;
// Auto applies it by writing the new hash onto the StatefulSet pod
// template, letting Kubernetes' own rolling update carry it out.
var _ = Describe("config drift (P2-4)", func() {
	const eventuallyTimeout = "15s"
	const eventuallyPoll = "250ms"

	newDriftTestConfig := func(name, stakeAmount string) *freqtradev1alpha1.TradeBotConfig {
		return &freqtradev1alpha1.TradeBotConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: freqtradev1alpha1.TradeBotConfigSpec{
				Bot:       &freqtradev1alpha1.BotConfig{DryRun: ptr.To(true), StakeAmount: stakeAmount},
				Exchange:  &freqtradev1alpha1.ExchangeSpec{Name: "binance"},
				APIServer: &freqtradev1alpha1.APIServerConfig{},
			},
		}
	}

	It("Manual: reports ConfigDrift and leaves the pod template untouched when the config changes", func() {
		ctx := context.Background()
		strategy := newTestStrategy("drift-manual-strategy")
		Expect(k8sClient.Create(ctx, strategy)).To(Succeed())
		config := newDriftTestConfig("drift-manual-config", "100")
		Expect(k8sClient.Create(ctx, config)).To(Succeed())

		tradeBot := newTestTradeBot("drift-manual-bot", strategy.Name, config.Name, "trade")
		Expect(k8sClient.Create(ctx, tradeBot)).To(Succeed())
		key := types.NamespacedName{Name: tradeBot.Name, Namespace: testNamespace}

		var firstHash string
		Eventually(func(g Gomega) {
			var sts appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
			firstHash = sts.Spec.Template.Annotations[resources.ConfigHashAnnotation]
			g.Expect(firstHash).NotTo(BeEmpty())
		}, eventuallyTimeout, eventuallyPoll).Should(Succeed())

		updateStakeAmount(ctx, config.Name, "200")

		Eventually(func(g Gomega) {
			var latest freqtradev1alpha1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &latest)).To(Succeed())
			cond := findStatusCondition(latest.Status.Conditions, freqtradev1alpha1.ConditionConfigDrift)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(cond.Reason).To(Equal(freqtradev1alpha1.ReasonPendingRestart))
			g.Expect(latest.Status.AppliedConfigHash).NotTo(Equal(firstHash),
				"the applied hash should track the fresh config even though the workload doesn't yet")
		}, eventuallyTimeout, eventuallyPoll).Should(Succeed())

		var secret corev1.Secret
		secretKey := types.NamespacedName{Name: tradeBot.Name + "-config", Namespace: testNamespace}
		Expect(k8sClient.Get(ctx, secretKey, &secret)).To(Succeed())
		Expect(string(secret.Data["config.json"])).To(ContainSubstring(`"stake_amount": 200`),
			"the Secret must be rewritten with the new config even though the workload isn't restarted yet")

		var sts appsv1.StatefulSet
		Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
		Expect(sts.Spec.Template.Annotations[resources.ConfigHashAnnotation]).To(Equal(firstHash),
			"Manual must never let a config change touch the pod template")
	})

	It("Auto: rolls the pod template forward on its own, with no ConfigDrift", func() {
		ctx := context.Background()
		strategy := newTestStrategy("drift-auto-strategy")
		Expect(k8sClient.Create(ctx, strategy)).To(Succeed())
		config := newDriftTestConfig("drift-auto-config", "100")
		Expect(k8sClient.Create(ctx, config)).To(Succeed())

		tradeBot := newTestTradeBot("drift-auto-bot", strategy.Name, config.Name, "trade")
		tradeBot.Spec.UpdateStrategy = updateStrategyAuto
		Expect(k8sClient.Create(ctx, tradeBot)).To(Succeed())
		key := types.NamespacedName{Name: tradeBot.Name, Namespace: testNamespace}

		var firstHash string
		Eventually(func(g Gomega) {
			var sts appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
			firstHash = sts.Spec.Template.Annotations[resources.ConfigHashAnnotation]
			g.Expect(firstHash).NotTo(BeEmpty())
		}, eventuallyTimeout, eventuallyPoll).Should(Succeed())

		updateStakeAmount(ctx, config.Name, "200")

		Eventually(func(g Gomega) {
			var sts appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
			g.Expect(sts.Spec.Template.Annotations[resources.ConfigHashAnnotation]).NotTo(Equal(firstHash),
				"Auto must apply a real config change to the pod template itself")
		}, eventuallyTimeout, eventuallyPoll).Should(Succeed())

		var latest freqtradev1alpha1.TradeBot
		Expect(k8sClient.Get(ctx, key, &latest)).To(Succeed())
		cond := findStatusCondition(latest.Status.Conditions, freqtradev1alpha1.ConditionConfigDrift)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	})

	It("clears ConfigDrift once switched from Manual to Auto", func() {
		ctx := context.Background()
		strategy := newTestStrategy("drift-clear-strategy")
		Expect(k8sClient.Create(ctx, strategy)).To(Succeed())
		config := newDriftTestConfig("drift-clear-config", "100")
		Expect(k8sClient.Create(ctx, config)).To(Succeed())

		tradeBot := newTestTradeBot("drift-clear-bot", strategy.Name, config.Name, "trade")
		Expect(k8sClient.Create(ctx, tradeBot)).To(Succeed())
		key := types.NamespacedName{Name: tradeBot.Name, Namespace: testNamespace}

		Eventually(func() error {
			return k8sClient.Get(ctx, key, &appsv1.StatefulSet{})
		}, eventuallyTimeout, eventuallyPoll).Should(Succeed())

		updateStakeAmount(ctx, config.Name, "200")

		Eventually(func(g Gomega) {
			var latest freqtradev1alpha1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &latest)).To(Succeed())
			cond := findStatusCondition(latest.Status.Conditions, freqtradev1alpha1.ConditionConfigDrift)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}, eventuallyTimeout, eventuallyPoll).Should(Succeed())

		// This is the remedy the ConfigDrift message itself names: switching
		// to Auto applies the pending config immediately.
		var latest freqtradev1alpha1.TradeBot
		Expect(k8sClient.Get(ctx, key, &latest)).To(Succeed())
		latest.Spec.UpdateStrategy = updateStrategyAuto
		Expect(k8sClient.Update(ctx, &latest)).To(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, &latest)).To(Succeed())
			cond := findStatusCondition(latest.Status.Conditions, freqtradev1alpha1.ConditionConfigDrift)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		}, eventuallyTimeout, eventuallyPoll).Should(Succeed())
	})
})

// What clears ConfigDrift without the operator touching the pod template: the
// pod was replaced or its container restarted, for whatever reason. envtest has
// neither a StatefulSet controller nor a kubelet, so the helpers below do what
// those two would.
var _ = Describe("config drift after a restart", func() {
	const eventuallyPoll = 250 * time.Millisecond
	// Shorter than the 15s after which a bot that isn't ready is looked at
	// again: the pod becoming ready has to be enough.
	const noticed = 10 * time.Second
	// Leaves an event the time to arrive and be reconciled.
	const settled = 2 * time.Second

	getStatefulSet := func(ctx context.Context, key types.NamespacedName) *appsv1.StatefulSet {
		GinkgoHelper()
		var sts appsv1.StatefulSet
		Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
		return &sts
	}
	// startContainer reports a (re)start of the bot's container, and has the
	// StatefulSet go through not ready.
	startContainer := func(ctx context.Context, key types.NamespacedName, startedAt time.Time, restarts int32) {
		GinkgoHelper()
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: key.Name + "-0", Namespace: key.Namespace}, &pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "freqtrade", RestartCount: restarts,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(startedAt)}},
		}}
		Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
		for _, ready := range []int32{0, 1} {
			Eventually(func() error {
				sts := getStatefulSet(ctx, key)
				sts.Status.Replicas, sts.Status.ReadyReplicas = 1, ready
				return k8sClient.Status().Update(ctx, sts)
			}).WithPolling(eventuallyPoll).Should(Succeed())
		}
	}
	// createPod replaces the bot's pod with one from the current template.
	createPod := func(ctx context.Context, key types.NamespacedName) {
		GinkgoHelper()
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-0", Namespace: key.Namespace}}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(Succeed())
		// A deleted bot takes a while to shut down, so its successor is never
		// created in the second of the config change. Timestamps have no more
		// than that.
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
		template := getStatefulSet(ctx, key).Spec.Template
		pod = &corev1.Pod{ObjectMeta: *template.ObjectMeta.DeepCopy(), Spec: template.Spec}
		pod.Name, pod.Namespace = key.Name+"-0", key.Namespace
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	}
	replacePod := func(ctx context.Context, key types.NamespacedName) {
		GinkgoHelper()
		createPod(ctx, key)
		startContainer(ctx, key, time.Now(), 0)
	}
	// originalStakeAmount is the one of a bot from createBotWithPod.
	const originalStakeAmount = ""
	// createBotWithPod returns a bot whose container has been running for an hour.
	createBotWithPod := func(ctx context.Context, name string) types.NamespacedName {
		GinkgoHelper()
		key := createRunningBot(ctx, name)
		createPod(ctx, key)
		startContainer(ctx, key, time.Now().Add(-time.Hour), 0)
		return key
	}
	drift := func(ctx context.Context, key types.NamespacedName) func(Gomega) metav1.ConditionStatus {
		return func(g Gomega) metav1.ConditionStatus {
			var tradeBot freqtradev1alpha1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			condition := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionConfigDrift)
			g.Expect(condition).NotTo(BeNil())
			return condition.Status
		}
	}
	// changeConfig returns once the operator has rendered the change and
	// decided what it means.
	changeConfig := func(ctx context.Context, key types.NamespacedName, stakeAmount string) {
		GinkgoHelper()
		hash := func(g Gomega) string {
			var tradeBot freqtradev1alpha1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			return tradeBot.Status.AppliedConfigHash
		}
		before := hash(Default)
		updateStakeAmount(ctx, key.Name, stakeAmount)
		Eventually(hash).WithPolling(eventuallyPoll).ShouldNot(Equal(before))
	}

	It("clears when the pod is replaced, and comes back with the next change", func(ctx SpecContext) {
		key := createBotWithPod(ctx, "drift-restart")
		generation := getStatefulSet(ctx, key).Generation
		// The upgrade of a running bot starts out like this, too. Another write
		// would only reconcile each of them once more.
		Expect(getStatefulSet(ctx, key).Annotations).NotTo(HaveKey(resources.RunningConfigAnnotation))

		changeConfig(ctx, key, "200")
		Expect(drift(ctx, key)(Default)).To(Equal(metav1.ConditionTrue))
		Expect(getStatefulSet(ctx, key).Generation).To(Equal(generation), "Manual must never touch the pod template")
		replacePod(ctx, key)
		Eventually(drift(ctx, key)).WithTimeout(noticed).WithPolling(eventuallyPoll).Should(Equal(metav1.ConditionFalse))
		Expect(getStatefulSet(ctx, key).Generation).To(Equal(generation), "Manual must never touch the pod template")

		By("restarting it with kubectl rollout restart this time")
		changeConfig(ctx, key, "300")
		Expect(drift(ctx, key)(Default)).To(Equal(metav1.ConditionTrue))
		sts := getStatefulSet(ctx, key)
		patch := client.StrategicMergeFrom(sts.DeepCopy())
		sts.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = "now"
		Expect(k8sClient.Patch(ctx, sts, patch, client.FieldOwner("kubectl-rollout"))).To(Succeed())
		generation++
		replacePod(ctx, key)
		Eventually(drift(ctx, key)).WithTimeout(noticed).WithPolling(eventuallyPoll).Should(Equal(metav1.ConditionFalse))

		By("going back to the config whose hash the pod template still has")
		changeConfig(ctx, key, originalStakeAmount)
		Expect(drift(ctx, key)(Default)).To(Equal(metav1.ConditionTrue))
		Expect(getStatefulSet(ctx, key).Generation).To(Equal(generation), "Manual must never touch the pod template")
	})

	It("clears after an upgrade for a pod that restarted under an operator that didn't notice", func(ctx SpecContext) {
		key := createBotWithPod(ctx, "drift-upgrade")
		changeConfig(ctx, key, "200")
		createPod(ctx, key)
		generation := getStatefulSet(ctx, key).Generation

		// Up to v0.1.3 the StatefulSet had no such annotation. Everything else
		// is as that version leaves it.
		sts := getStatefulSet(ctx, key)
		patch := client.MergeFrom(sts.DeepCopy())
		delete(sts.Annotations, resources.RunningConfigAnnotation)
		Expect(k8sClient.Patch(ctx, sts, patch)).To(Succeed())
		startContainer(ctx, key, time.Now(), 0)

		Eventually(drift(ctx, key)).WithTimeout(noticed).WithPolling(eventuallyPoll).Should(Equal(metav1.ConditionFalse))
		Expect(getStatefulSet(ctx, key).Generation).To(Equal(generation), "an upgrade must not restart the bot")
	})

	It("doesn't trust a container that restarted in the same pod just after the change", func(ctx SpecContext) {
		key := createBotWithPod(ctx, "drift-container")
		changeConfig(ctx, key, "200")

		startContainer(ctx, key, time.Now().Add(time.Minute), 1)
		Consistently(drift(ctx, key)).WithTimeout(settled).WithPolling(eventuallyPoll).Should(Equal(metav1.ConditionTrue))

		By("restarting it once more, after the kubelet has refreshed the files")
		startContainer(ctx, key, time.Now().Add(time.Hour), 2)
		Eventually(drift(ctx, key)).WithTimeout(noticed).WithPolling(eventuallyPoll).Should(Equal(metav1.ConditionFalse))
	})

	It("compares the pod with the latest of two changes", func(ctx SpecContext) {
		key := createBotWithPod(ctx, "drift-between")
		changeConfig(ctx, key, "200")
		createPod(ctx, key)
		time.Sleep(time.Second)
		changeConfig(ctx, key, "300")

		startContainer(ctx, key, time.Now(), 0)
		Consistently(drift(ctx, key)).WithTimeout(settled).WithPolling(eventuallyPoll).Should(Equal(metav1.ConditionTrue))

		replacePod(ctx, key)
		Eventually(drift(ctx, key)).WithTimeout(noticed).WithPolling(eventuallyPoll).Should(Equal(metav1.ConditionFalse))
	})

	It("clears when the change is taken back, unless the pod restarted in between", func(ctx SpecContext) {
		key := createBotWithPod(ctx, "drift-revert")
		changeConfig(ctx, key, "200")
		changeConfig(ctx, key, originalStakeAmount)
		Expect(drift(ctx, key)(Default)).To(Equal(metav1.ConditionFalse))

		changeConfig(ctx, key, "200")
		createPod(ctx, key)
		time.Sleep(time.Second)
		changeConfig(ctx, key, originalStakeAmount)
		startContainer(ctx, key, time.Now(), 0)
		Eventually(drift(ctx, key)).WithTimeout(noticed).WithPolling(eventuallyPoll).Should(Equal(metav1.ConditionTrue))
	})

	// Everything after the Secret can be refused. A pod that is replaced then gets
	// the new config all the same, and must not pass for one with the old config
	// once both changes are taken back.
	DescribeTable("remembers a change that wasn't applied completely", func(
		ctx SpecContext, name string, breakBot, mendBot func(context.Context, types.NamespacedName),
	) {
		key := createBotWithPod(ctx, name)
		ready := func(g Gomega) string {
			var tradeBot freqtradev1alpha1.TradeBot
			g.Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			condition := findStatusCondition(tradeBot.Status.Conditions, freqtradev1alpha1.ConditionReady)
			g.Expect(condition).NotTo(BeNil())
			return condition.Reason
		}
		secret := func(g Gomega) string {
			var secret corev1.Secret
			secretKey := types.NamespacedName{Name: resources.ConfigSecretName(key.Name), Namespace: key.Namespace}
			g.Expect(k8sClient.Get(ctx, secretKey, &secret)).To(Succeed())
			return string(secret.Data["config.json"])
		}
		breakBot(ctx, key)
		Eventually(ready).WithPolling(eventuallyPoll).Should(Equal(freqtradev1alpha1.ReasonReconcileError))
		updateStakeAmount(ctx, key.Name, "200")
		Eventually(secret).WithPolling(eventuallyPoll).Should(ContainSubstring(`"stake_amount": 200`))
		replacePod(ctx, key)

		updateStakeAmount(ctx, key.Name, originalStakeAmount)
		Eventually(secret).WithPolling(eventuallyPoll).ShouldNot(ContainSubstring(`"stake_amount": 200`))
		mendBot(ctx, key)
		Eventually(ready).WithPolling(eventuallyPoll).Should(Equal(freqtradev1alpha1.ReasonWorkloadHealthy))
		Expect(drift(ctx, key)(Default)).To(Equal(metav1.ConditionTrue))
	},
		Entry("because the StatefulSet is invalid", "drift-refused-sts",
			setApp(&freqtradev1alpha1.TBAppConfig{PodSpec: &freqtradev1alpha1.PodSpec{
				VolumeMounts: []corev1.VolumeMount{{Name: "no-such-volume", MountPath: "/data"}},
			}}), setApp(nil)),
		Entry("because the PVC can't be changed", "drift-refused-pvc",
			setApp(&freqtradev1alpha1.TBAppConfig{PVCSpec: &freqtradev1alpha1.PVCSpec{StorageClassName: "other"}}),
			setApp(nil)),
		Entry("because the strategy is too long for a ConfigMap", "drift-refused-strategy",
			setScript(validTestStrategyScript+"\n#"+strings.Repeat("x", 1<<20)), setScript(validTestStrategyScript)),
	)

	It("Auto restarts only a pod that doesn't run the config yet", func(ctx SpecContext) {
		key := createBotWithPod(ctx, "drift-switch")
		changeConfig(ctx, key, "200")
		replacePod(ctx, key)
		Eventually(drift(ctx, key)).WithTimeout(noticed).WithPolling(eventuallyPoll).Should(Equal(metav1.ConditionFalse))
		generation := getStatefulSet(ctx, key).Generation

		var tradeBot freqtradev1alpha1.TradeBot
		Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
		tradeBot.Spec.UpdateStrategy = updateStrategyAuto
		Expect(k8sClient.Update(ctx, &tradeBot)).To(Succeed())
		Consistently(func() int64 { return getStatefulSet(ctx, key).Generation }).
			WithTimeout(settled).WithPolling(eventuallyPoll).Should(Equal(generation))
		restartReported := func(g Gomega) bool {
			var events corev1.EventList
			g.Expect(k8sClient.List(ctx, &events, client.InNamespace(key.Namespace))).To(Succeed())
			return hasEvent(&events, key.Name, "ConfigRestart")
		}
		Expect(restartReported(Default)).To(BeFalse())

		By("going back to the config whose hash the pod template still has")
		changeConfig(ctx, key, originalStakeAmount)
		Expect(getStatefulSet(ctx, key).Generation).To(Equal(generation+1), "the pod runs another config")
		Expect(drift(ctx, key)(Default)).To(Equal(metav1.ConditionFalse))
		Eventually(restartReported).WithPolling(eventuallyPoll).Should(BeTrue())
	})

	It("Auto doesn't undo its own rollout while the cache is behind", func(ctx SpecContext) {
		key := createBotWithPod(ctx, "drift-cache")
		update := func(mutate func(*freqtradev1alpha1.TradeBot)) {
			GinkgoHelper()
			var tradeBot freqtradev1alpha1.TradeBot
			Expect(k8sClient.Get(ctx, key, &tradeBot)).To(Succeed())
			mutate(&tradeBot)
			Expect(k8sClient.Update(ctx, &tradeBot)).To(Succeed())
		}
		update(func(tradeBot *freqtradev1alpha1.TradeBot) { tradeBot.Spec.UpdateStrategy = updateStrategyAuto })

		release := testWatchGate.hold(&appsv1.StatefulSet{})
		changeConfig(ctx, key, "200")
		generation := getStatefulSet(ctx, key).Generation
		replacePod(ctx, key)
		update(func(tradeBot *freqtradev1alpha1.TradeBot) {
			tradeBot.Annotations = map[string]string{"example.com/look": "again"}
		})
		Consistently(func() int64 { return getStatefulSet(ctx, key).Generation }).
			WithTimeout(settled).WithPolling(eventuallyPoll).Should(Equal(generation))
		release()
	})
})
