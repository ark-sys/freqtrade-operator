//go:build e2e

/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"context"
	"os/exec"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	freqtradev1beta1 "github.com/ark-sys/freqtrade-operator/api/v1beta1"
	"github.com/ark-sys/freqtrade-operator/test/utils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// preserveDataContext deletes TradeBots and a Backtest in the foreground, the one way of deleting
// that starts with everything they own: a finalizer that only then gives up the PVC is too late.
// It has to run here, because envtest has no garbage collector - controllers/tradebot and
// controllers/backtest only check the owner references it would act on. Nothing here needs a bot to
// become Ready or a Backtest to run, so an unreachable exchange doesn't matter.
func preserveDataContext() {
	Context("Data kept across a foreground deletion", Ordered, func() {
		const (
			keptBot      = "e2e-preserve-kept-bot"
			droppedBot   = "e2e-preserve-dropped-bot"
			keptBacktest = "e2e-preserve-backtest"
			strategy     = "e2e-preserve-strategy"
			config       = "e2e-preserve-config"
			exchangeSA   = "e2e-preserve-exchange-creds"
		)
		ctx := context.Background()

		getPVC := func(g Gomega, name string) *corev1.PersistentVolumeClaim {
			var pvc corev1.PersistentVolumeClaim
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: tradingNamespace}, &pvc)).To(Succeed())
			return &pvc
		}
		// deleteInForeground waits for the PVC first, and returns its UID.
		deleteInForeground := func(obj client.Object, pvcName string) types.UID {
			GinkgoHelper()
			var pvcUID types.UID
			Eventually(func(g Gomega) { pvcUID = getPVC(g, pvcName).UID }, "1m").Should(Succeed())
			Expect(k8sClient.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
			return pvcUID
		}
		waitUntilGone := func(obj client.Object) {
			GinkgoHelper()
			// The operator gives a StatefulSet 2 minutes to scale down.
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%s still exists (err: %v)", obj.GetName(), err)
			}, "4m").Should(Succeed())
		}
		expectKept := func(pvcName string, uid types.UID, preservedFrom string) {
			GinkgoHelper()
			pvc := getPVC(Default, pvcName)
			Expect(pvc.UID).To(Equal(uid), "the PVC was deleted and created again")
			Expect(pvc.DeletionTimestamp).To(BeNil(), "the PVC is being deleted")
			Expect(pvc.OwnerReferences).To(BeEmpty())
			Expect(pvc.Annotations).To(HaveKeyWithValue("freqtrade.io/preserved-from", preservedFrom))
		}

		BeforeAll(func() {
			// Reuses tradingNamespace if another Context already created it (same pattern as
			// backtest_test.go's own BeforeAll).
			cmd := exec.Command("kubectl", "get", "ns", tradingNamespace)
			if _, err := utils.Run(cmd); err != nil {
				cmd = exec.Command("kubectl", "create", "ns", tradingNamespace)
				_, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred(), "Failed to create trading namespace")
				cmd = exec.Command("kubectl", "label", "--overwrite", "ns", tradingNamespace,
					"pod-security.kubernetes.io/enforce=restricted")
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred(), "Failed to label trading namespace")
			}

			By("creating the exchange Secret, Strategy, and TradeBotConfig")
			createRetrying(ctx, newExchangeSecret(exchangeSA))
			createRetrying(ctx, newStrategy(strategy))
			createRetrying(ctx, newDryRunTradeBotConfig(config, exchangeSA))
		})

		It("keeps the PVC of a TradeBot with freqtrade.io/preserve-data, and only that one", func() {
			kept := newTradeBot(keptBot, config, strategy)
			kept.Annotations = map[string]string{"freqtrade.io/preserve-data": "true"}
			createRetrying(ctx, kept)
			dropped := newTradeBot(droppedBot, config, strategy)
			createRetrying(ctx, dropped)

			keptUID := deleteInForeground(kept, keptBot+"-user-data")
			deleteInForeground(dropped, droppedBot+"-user-data")
			waitUntilGone(kept)
			waitUntilGone(dropped)

			// The bot without the annotation is the control: once its PVC is gone, the garbage
			// collector has been through here, and would have taken the other one long ago.
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name: droppedBot + "-user-data", Namespace: tradingNamespace,
				}, &corev1.PersistentVolumeClaim{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the PVC without the annotation still exists (err: %v)", err)
			}, "1m").Should(Succeed())
			expectKept(keptBot+"-user-data", keptUID, keptBot)
		})

		It("keeps the results PVC of a Backtest with retentionPolicy: Retain", func() {
			// The cache PVC doesn't exist, so the Job's pod just stays Pending. The operator creates the
			// results PVC before the Job either way.
			backtest := newBacktest(keptBacktest, tradingNamespace, config, strategy, "e2e-preserve-no-such-cache")
			backtest.Spec.Results = &freqtradev1beta1.ResultsSpec{RetentionPolicy: "Retain"}
			createRetrying(ctx, backtest)

			uid := deleteInForeground(backtest, keptBacktest+"-results")
			waitUntilGone(backtest)
			expectKept(keptBacktest+"-results", uid, keptBacktest)
		})
	})
}
