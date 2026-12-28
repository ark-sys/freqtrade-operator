package tradebot

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	freqtradev1alpha1 "github.com/ark-sys/freqtrade-operator/api/v1alpha1"
	"github.com/ark-sys/freqtrade-operator/controllers/shared"
	"github.com/ark-sys/freqtrade-operator/controllers/tradebot/resources"
)

// envtest runs no garbage collector, so nothing here can delete a TradeBot
// and see whether its PVC survives. What decides that is whether the PVC
// references the TradeBot while it's being deleted, and that's what these
// specs check. test/e2e/preserve_data_test.go does the real thing.
var _ = Describe("freqtrade.io/preserve-data", func() {
	ctx := context.Background()

	AfterEach(func() {
		_ = k8sClient.DeleteAllOf(ctx, &freqtradev1alpha1.TradeBot{}, client.InNamespace(testNamespace))
	})

	// createReadyBot returns once the bot reports Running, because the
	// reconciler then stops looking again every 15s: what happens after that
	// is triggered by the change the spec makes, or by one last requeue.
	createReadyBot := func(name string, mutate ...func(*freqtradev1alpha1.TradeBot)) *freqtradev1alpha1.TradeBot {
		GinkgoHelper()
		strategy := newTestStrategy(name)
		config := newTestTradeBotConfig(name)
		if err := k8sClient.Create(ctx, strategy); !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		if err := k8sClient.Create(ctx, config); !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		tradeBot := newTestTradeBot(name, strategy.Name, config.Name, "trade")
		for _, m := range mutate {
			m(tradeBot)
		}
		Expect(k8sClient.Create(ctx, tradeBot)).To(Succeed())

		Eventually(func(g Gomega) {
			var sts appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tradeBot), &sts)).To(Succeed())
			sts.Status.Replicas, sts.Status.ReadyReplicas = 1, 1
			g.Expect(k8sClient.Status().Update(ctx, &sts)).To(Succeed())
		}).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tradeBot), tradeBot)).To(Succeed())
			g.Expect(tradeBot.Status.Phase).To(Equal("Running"))
		}).Should(Succeed())
		return tradeBot
	}

	preserveData := func(tradeBot *freqtradev1alpha1.TradeBot) {
		tradeBot.Annotations = map[string]string{preserveDataAnnotation: "true"}
	}

	getPVC := func(g Gomega, tradeBot *freqtradev1alpha1.TradeBot) *corev1.PersistentVolumeClaim {
		var pvc corev1.PersistentVolumeClaim
		key := types.NamespacedName{Name: resources.UserDataPVCName(tradeBot.Name), Namespace: testNamespace}
		g.Expect(k8sClient.Get(ctx, key, &pvc)).To(Succeed())
		return &pvc
	}
	expectOwned := func(g Gomega, tradeBot *freqtradev1alpha1.TradeBot) {
		refs := getPVC(g, tradeBot).OwnerReferences
		g.Expect(refs).To(HaveLen(1))
		g.Expect(refs[0].UID).To(Equal(tradeBot.UID))
	}

	// annotate patches rather than updates, so it can't race the reconciler's own writes.
	annotate := func(tradeBot *freqtradev1alpha1.TradeBot, jsonValue string) {
		GinkgoHelper()
		patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%s}}}`, preserveDataAnnotation, jsonValue)
		Expect(k8sClient.Patch(ctx, tradeBot, client.RawPatch(types.MergePatchType, []byte(patch)))).To(Succeed())
	}

	waitUntilGone := func(tradeBot *freqtradev1alpha1.TradeBot) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			// Stands in for the StatefulSet controller, which envtest doesn't run.
			var sts appsv1.StatefulSet
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(tradeBot), &sts); err == nil {
				sts.Status.Replicas, sts.Status.ReadyReplicas = 0, 0
				_ = k8sClient.Status().Update(ctx, &sts)
			}
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(tradeBot), &freqtradev1alpha1.TradeBot{})
			g.Expect(errors.IsNotFound(err)).To(BeTrue())
		}, "30s").Should(Succeed())
	}

	// createBreakableConfig creates the TradeBotConfig createReadyBot uses, and
	// returns what makes it impossible to render: deleting the Secret it needs.
	createBreakableConfig := func(name string) (breakIt func()) {
		GinkgoHelper()
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-exchange", Namespace: testNamespace},
			StringData: map[string]string{"key": "k", "secret": "s"},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		config := newTestTradeBotConfig(name)
		config.Spec.Exchange.SecretRef = secret.Name
		Expect(k8sClient.Create(ctx, config)).To(Succeed())
		return func() {
			GinkgoHelper()
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
		}
	}
	expectConfigError := func(tradeBot *freqtradev1alpha1.TradeBot) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			var got freqtradev1alpha1.TradeBot
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tradeBot), &got)).To(Succeed())
			g.Expect(got.Status.Phase).To(Equal("ConfigError"))
		}).Should(Succeed())
	}

	It("creates the PVC without an owner reference", func() {
		tradeBot := createReadyBot("preserve-new", preserveData)
		Expect(getPVC(Default, tradeBot).OwnerReferences).To(BeEmpty())
	})

	It("drops the owner reference when the annotation is added and sets it again when it goes, "+
		"without touching the StatefulSet", func() {
		tradeBot := createReadyBot("preserve-toggle")
		expectOwned(Default, tradeBot)

		var before appsv1.StatefulSet
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tradeBot), &before)).To(Succeed())
		// The generation only moves when the spec does, so an unchanged one
		// means nothing here can have restarted the bot.
		expectStatefulSetUntouched := func() {
			GinkgoHelper()
			var after appsv1.StatefulSet
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tradeBot), &after)).To(Succeed())
			Expect(after.Generation).To(Equal(before.Generation))
			Expect(after.Spec.Template).To(Equal(before.Spec.Template))
		}

		annotate(tradeBot, `"true"`)
		Eventually(func(g Gomega) { g.Expect(getPVC(g, tradeBot).OwnerReferences).To(BeEmpty()) }).Should(Succeed())
		expectStatefulSetUntouched()

		annotate(tradeBot, `null`)
		Eventually(func(g Gomega) { expectOwned(g, tradeBot) }).Should(Succeed())
		expectStatefulSetUntouched()

		annotate(tradeBot, `"false"`)
		Consistently(func(g Gomega) { expectOwned(g, tradeBot) }, "1s").Should(Succeed())
	})

	// Owns() would miss this one: it only sees a PVC that has the reference.
	It("still reverts changes to a PVC it doesn't own", func() {
		tradeBot := createReadyBot("preserve-watch", preserveData, func(tradeBot *freqtradev1alpha1.TradeBot) {
			tradeBot.Spec.App = &freqtradev1alpha1.TBAppConfig{
				PVCSpec: &freqtradev1alpha1.PVCSpec{Labels: map[string]string{"backup": "daily"}},
			}
		})
		pvc := getPVC(Default, tradeBot)
		Expect(pvc.OwnerReferences).To(BeEmpty())
		Expect(pvc.Labels).To(HaveKeyWithValue("backup", "daily"))

		// Three times, because a requeue left over from before the bot was ready
		// can revert the first change on its own.
		for range 3 {
			Eventually(func(g Gomega) {
				pvc := getPVC(g, tradeBot)
				pvc.Labels["backup"] = "never"
				g.Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
			}).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(getPVC(g, tradeBot).Labels).To(HaveKeyWithValue("backup", "daily"))
			}).Should(Succeed())
		}
	})

	It("drops the owner reference an operator up to v0.1.2 set", func() {
		tradeBot := createReadyBot("preserve-upgrade", preserveData)

		// Exactly what v0.1.2 did, annotation or not.
		pvc := resources.BuildUserDataPVC(*tradeBot)
		Expect(shared.Apply(ctx, k8sClient, tradeBot, &pvc)).To(Succeed())
		Expect(pvc.OwnerReferences).To(HaveLen(1), "sanity check: the PVC must have the reference to begin with")

		Eventually(func(g Gomega) { g.Expect(getPVC(g, tradeBot).OwnerReferences).To(BeEmpty()) }).Should(Succeed())
	})

	// The counterpart without the annotation is "adopts a preserved PVC when a
	// TradeBot of the same name is re-created" (tradebot_controller_test.go).
	It("picks up a preserved PVC without owning it when the new TradeBot is annotated too", func() {
		first := createReadyBot("preserve-reuse", preserveData)
		preserved := getPVC(Default, first)

		Expect(k8sClient.Delete(ctx, first)).To(Succeed())
		waitUntilGone(first)

		second := createReadyBot("preserve-reuse", preserveData)
		Expect(second.UID).NotTo(Equal(first.UID))
		pvc := getPVC(Default, second)
		Expect(pvc.UID).To(Equal(preserved.UID))
		Expect(pvc.OwnerReferences).To(BeEmpty())
	})

	// A reference that is missing for no reason the operator can see was most
	// likely removed by somebody who wants to save the data. Setting it again
	// would hand the PVC to the garbage collector. A bot that works gets to
	// applyUserDataPVC, which does set it, so these two don't.
	Describe("never sets the owner reference again", func() {
		removeReference := func(tradeBot *freqtradev1alpha1.TradeBot) {
			GinkgoHelper()
			patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"ownerReferences":null}}`))
			Expect(k8sClient.Patch(ctx, getPVC(Default, tradeBot), patch)).To(Succeed())
		}
		expectUnowned := func(g Gomega, tradeBot *freqtradev1alpha1.TradeBot) {
			g.Expect(getPVC(g, tradeBot).OwnerReferences).To(BeEmpty())
		}

		It("for a TradeBot that is being deleted", func() {
			byHand := createReadyBot("preserve-hand-deleted")
			byAnnotation := createReadyBot("preserve-gone-deleted", preserveData)
			expectOwned(Default, byHand)

			// Both stay until waitUntilGone reports their StatefulSets as scaled down.
			Expect(k8sClient.Delete(ctx, byHand)).To(Succeed())
			Expect(k8sClient.Delete(ctx, byAnnotation)).To(Succeed())
			removeReference(byHand)
			annotate(byAnnotation, `null`)

			for _, tradeBot := range []*freqtradev1alpha1.TradeBot{byHand, byAnnotation} {
				waitUntilGone(tradeBot)
				expectUnowned(Default, tradeBot)
			}
		})

		It("for a TradeBot whose config can't be rendered", func() {
			breakConfig := createBreakableConfig("preserve-broken")
			tradeBot := createReadyBot("preserve-broken")
			breakConfig()
			annotate(tradeBot, `"false"`)
			expectConfigError(tradeBot)
			expectOwned(Default, tradeBot)

			removeReference(tradeBot)
			Consistently(func(g Gomega) { expectUnowned(g, tradeBot) }, "2s").Should(Succeed())

			annotate(tradeBot, `"true"`)
			annotate(tradeBot, `null`)
			Consistently(func(g Gomega) { expectUnowned(g, tradeBot) }, "2s").Should(Succeed())
			Expect(k8sClient.Delete(ctx, tradeBot)).To(Succeed())
			waitUntilGone(tradeBot)
			expectUnowned(Default, tradeBot)
		})
	})

	It("drops the owner reference even if the config can't be rendered", func() {
		breakConfig := createBreakableConfig("preserve-late")
		tradeBot := createReadyBot("preserve-late")
		breakConfig()
		annotate(tradeBot, `"false"`)
		expectConfigError(tradeBot)
		expectOwned(Default, tradeBot)

		annotate(tradeBot, `"true"`)
		Eventually(func(g Gomega) { g.Expect(getPVC(g, tradeBot).OwnerReferences).To(BeEmpty()) }).Should(Succeed())
	})
})

// These two are why shared.ReleasePVC exists next to shared.ApplyUnowned. The
// PVC's name isn't one the reconciler looks at, so only the spec writes to it.
var _ = Describe("server-side apply and ownerReferences", func() {
	ctx := context.Background()

	newPVC := func(name string) *corev1.PersistentVolumeClaim {
		pvc := resources.BuildUserDataPVC(*newTestTradeBot(name, "", "", ""))
		pvc.Name = name
		return &pvc
	}

	It("removes a reference this operator applied once it stops mentioning it", func() {
		owner := newTestStrategy("ssa-unowned")
		Expect(k8sClient.Create(ctx, owner)).To(Succeed())

		owned := newPVC("ssa-unowned")
		Expect(shared.Apply(ctx, k8sClient, owner, owned)).To(Succeed())
		Expect(owned.OwnerReferences).To(HaveLen(1))

		unowned := newPVC("ssa-unowned")
		Expect(shared.ApplyUnowned(ctx, k8sClient, unowned)).To(Succeed())
		Expect(unowned.UID).To(Equal(owned.UID))
		Expect(unowned.OwnerReferences).To(BeEmpty())
	})

	It("keeps one another field manager set too, until ReleasePVC deletes it", func() {
		owner := newTestStrategy("ssa-shared-ref")
		Expect(k8sClient.Create(ctx, owner)).To(Succeed())

		created := newPVC("ssa-shared-ref")
		Expect(ctrl.SetControllerReference(owner, created, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, created, client.FieldOwner("someone-else"))).To(Succeed())

		Expect(shared.Apply(ctx, k8sClient, owner, newPVC("ssa-shared-ref"))).To(Succeed())
		unowned := newPVC("ssa-shared-ref")
		Expect(shared.ApplyUnowned(ctx, k8sClient, unowned)).To(Succeed())
		Expect(unowned.OwnerReferences).To(HaveLen(1))

		Expect(shared.ReleasePVC(ctx, k8sClient, owner, unowned.Name)).To(Succeed())
		var released corev1.PersistentVolumeClaim
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unowned), &released)).To(Succeed())
		Expect(released.OwnerReferences).To(BeEmpty())
	})
})
