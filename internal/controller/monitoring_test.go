/*
Copyright 2026.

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

package controller

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	shophubv1alpha1 "github.com/nikola031ue/shop-operator/api/v1alpha1"
)

// Spec 006 (operator 0.5.0): every Shop's own dashboard and alert route, and the Wallet log lines.
var _ = Describe("Monitoring (spec 006)", func() {
	var ns string
	BeforeEach(func() { ns = newNamespace() })

	dashboard := func(g Gomega) *corev1.ConfigMap {
		var cm corev1.ConfigMap
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: testShopName + "-dashboard"}, &cm)).To(Succeed())
		return &cm
	}
	alerts := func(g Gomega) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(AlertmanagerConfigGVK)
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: testShopName + "-alerts"}, u)).To(Succeed())
		return u
	}
	webhookOf := func(u *unstructured.Unstructured) string {
		r, _, _ := unstructured.NestedSlice(u.Object, "spec", "receivers")
		return r[0].(map[string]any)["discordConfigs"].([]any)[0].(map[string]any)["apiURL"].(map[string]any)["name"].(string)
	}
	createShop := func() *shophubv1alpha1.Shop {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, newWallet(ns, "w", addrA))).To(Succeed())
		Expect(k8sClient.Create(ctx, newDiscordChannel(ns, "ch"))).To(Succeed())
		markChannelReady(k8sClient, ns, "ch")
		shop := newShop(ns, testShopName, "w", shophubv1alpha1.DatabaseStandard)
		Expect(k8sClient.Create(ctx, shop)).To(Succeed())
		return shop
	}
	// reconcileWith runs one reconcile of the Shop with another configuration, next to the suite's
	// manager, and returns the kinds it applied itself (the manager repairs the objects meanwhile).
	reconcileWith := func(conf Config, kinds DatabaseKinds) (ctrl.Result, []string, error) {
		rec := &recordingClient{Client: k8sClient}
		r := &ShopReconciler{Client: rec, Scheme: k8sClient.Scheme(), Config: conf, DBKinds: kinds, APIReader: k8sClient}
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: testShopName}})
		return res, rec.kinds, err
	}
	all := DatabaseKinds{Postgres: true, Redis: true, Alerts: true}

	It("gives the Shop its own dashboard and alert route, owned by it (FR-002, FR-012, FR-018)", func() {
		createShop()
		Eventually(func(g Gomega) {
			cm := dashboard(g)
			g.Expect(cm.Labels).To(HaveKeyWithValue("grafana_dashboard", "1"))
			g.Expect(cm.Labels).To(HaveKeyWithValue(LabelOwner, testOwner))
			g.Expect(cm.Labels).To(HaveKeyWithValue(LabelManagedBy, ManagedByValue))
			var d map[string]any
			g.Expect(json.Unmarshal([]byte(cm.Data[testShopName+".json"]), &d)).To(Succeed())
			g.Expect(d).To(HaveKeyWithValue("uid", testShopName))
			g.Expect(webhookOf(alerts(g))).To(Equal("ch-discord-webhook"))
		}, reasonTimeout).Should(Succeed())
		// Owned by the Shop: the garbage collector (not run by envtest) removes both with it.
		expectControlledBy(dashboard(Default), getShop(Default, ns, testShopName))
		expectControlledBy(alerts(Default), getShop(Default, ns, testShopName))
	})

	// readyShop waits until the Shop is Ready, so that nothing but a watch can trigger a reconcile
	// (a Shop that isn't Ready is reconciled again every 30 s anyway).
	readyShop := func() {
		GinkgoHelper()
		createShop()
		markCNPGReady(ns, "acme-db")
		markDeploymentAvailable(ns, testShopName)
		Eventually(func(g Gomega) {
			g.Expect(readyOf(getShop(g, ns, testShopName).Status.Conditions)).To(Equal("True/Ready"))
			dashboard(g)
			alerts(g)
		}, reasonTimeout).Should(Succeed())
		time.Sleep(time.Second) // reconciles still queued by these changes
	}
	const soon = "10s"

	It("restores the dashboard after a change, a removed label or a delete by hand", func() {
		readyShop()
		cm := dashboard(Default)
		cm.Data = map[string]string{testShopName + ".json": "{}"}
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(dashboard(g).Data[testShopName+".json"]).To(ContainSubstring(testShopName))
		}, soon).Should(Succeed())

		cm = dashboard(Default)
		delete(cm.Labels, "grafana_dashboard")
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(dashboard(g).Labels).To(HaveKeyWithValue("grafana_dashboard", "1"))
		}, soon).Should(Succeed())

		Expect(k8sClient.Delete(ctx, dashboard(Default))).To(Succeed())
		Eventually(func(g Gomega) { dashboard(g) }, soon).Should(Succeed())
	})

	It("restores the alert route after a change or a delete by hand", func() {
		readyShop()
		u := alerts(Default)
		Expect(unstructured.SetNestedField(u.Object, "5m", "spec", "route", "groupWait")).To(Succeed())
		Expect(k8sClient.Update(ctx, u)).To(Succeed())
		Eventually(func(g Gomega) {
			wait, _, _ := unstructured.NestedString(alerts(g).Object, "spec", "route", "groupWait")
			g.Expect(wait).To(Equal("30s"))
		}, soon).Should(Succeed())

		Expect(k8sClient.Delete(ctx, alerts(Default))).To(Succeed())
		Eventually(func(g Gomega) { alerts(g) }, soon).Should(Succeed())
	})

	It("applies a new template to an existing Shop", func() {
		createShop()
		Eventually(func(g Gomega) { dashboard(g) }, reasonTimeout).Should(Succeed())
		conf := testConfig
		conf.DashboardTemplate = `{"uid":"__SHOP__","title":"Version two of __NAME__"}`
		// What this reconcile applied: the suite's manager puts its own template back right away.
		rec := &recordingClient{Client: k8sClient}
		r := &ShopReconciler{Client: rec, Scheme: k8sClient.Scheme(), Config: conf, DBKinds: all, APIReader: k8sClient}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: testShopName}})
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.json["ConfigMap"]).To(ContainSubstring("Version two of Shop acme"))
	})

	It("a broken template keeps the Shop working and is retried (FR-022)", func() {
		readyShop()
		conf := testConfig
		conf.DashboardTemplate = "not json"
		res, kinds, err := reconcileWith(conf, all)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(time.Minute))
		Expect(readyOf(getShop(Default, ns, testShopName).Status.Conditions)).To(Equal("True/Ready"))
		Expect(kinds).To(ContainElement("AlertmanagerConfig"), "the other object is applied all the same")
		Expect(kinds).NotTo(ContainElement("ConfigMap"))
	})

	It("without the monitoring CRDs and the template the Shop still becomes Ready, with neither object (FR-022)", func() {
		// The suite's manager makes both; this reconcile, as on a cluster without the CRDs, applies neither.
		createShop()
		Eventually(func(g Gomega) { dashboard(g); alerts(g) }, reasonTimeout).Should(Succeed())
		conf := testConfig
		conf.DashboardTemplate = ""
		before := len(logBuf.String())
		res, kinds, err := reconcileWith(conf, DatabaseKinds{Postgres: true, Redis: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(kinds).To(ContainElements("Deployment", "Service", "Ingress", "NetworkPolicy"))
		Expect(kinds).NotTo(ContainElement("ConfigMap"))
		Expect(kinds).NotTo(ContainElement("AlertmanagerConfig"))
		Expect(res.RequeueAfter).NotTo(Equal(time.Minute), "nothing to retry: a missing template is not an error")
		Expect(logBuf.String()[before:]).NotTo(ContainSubstring("dashboard or alert route failed"))
	})

	It("makes no alert route while the channel has no webhook yet", func() {
		rec := &recordingClient{Client: k8sClient}
		r := &ShopReconciler{Client: rec, Scheme: k8sClient.Scheme(), Config: testConfig, DBKinds: all, APIReader: k8sClient}
		shop := newShop(ns, testShopName, "w", shophubv1alpha1.DatabaseStandard)
		Expect(k8sClient.Create(ctx, shop)).To(Succeed())
		Expect(r.applyMonitoring(ctx, shop, childLabels(shop.Labels), "")).To(Succeed())
		Expect(rec.kinds).To(Equal([]string{"ConfigMap"}))
	})

	It("uses the webhook Secret named in the channel's status", func() {
		Expect(k8sClient.Create(ctx, newWallet(ns, "w", addrA))).To(Succeed())
		d := newDiscordChannel(ns, "ch")
		Expect(k8sClient.Create(ctx, d)).To(Succeed())
		d.Status.WebhookSecretName = "another-name"
		setReady(&d.Status.Conditions, &d.Status.ObservedGeneration, d.Generation, true, ReasonReady, "test")
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
		Expect(k8sClient.Create(ctx, newShop(ns, testShopName, "w", shophubv1alpha1.DatabaseStandard))).To(Succeed())
		Eventually(func(g Gomega) { g.Expect(webhookOf(alerts(g))).To(Equal("another-name")) }, reasonTimeout).Should(Succeed())
	})

	Describe("Wallet events (D-3, FR-010)", func() {
		lines := func(event, wallet string) []string {
			var out []string
			for l := range strings.SplitSeq(logBuf.String(), "\n") {
				if strings.Contains(l, event) && strings.Contains(l, `"namespace":"`+ns+`"`) && strings.Contains(l, `"wallet": "`+wallet+`"`) {
					out = append(out, l)
				}
			}
			return out
		}

		It("logs each creation and deletion exactly once, with both names", func() {
			w := newWallet(ns, "acme-w1", addrA)
			Expect(k8sClient.Create(ctx, w)).To(Succeed())
			Eventually(func() []string { return lines("Wallet created", "acme-w1") }, reasonTimeout).Should(HaveLen(1))
			Expect(lines("Wallet created", "acme-w1")[0]).To(And(ContainSubstring(`"shop": "acme"`), ContainSubstring(addrA)))

			// A restarted operator handles the same Wallet again: no second line.
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme: k8sClient.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
				Cache: cache.Options{DefaultNamespaces: map[string]cache.Config{ns: {}}},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(SetupIndexes(ctx, mgr)).To(Succeed())
			mctx, stop := context.WithCancel(ctx)
			DeferCleanup(stop)
			go func() {
				defer GinkgoRecover()
				Expect(mgr.Start(mctx)).To(Succeed())
			}()
			Expect(mgr.GetCache().WaitForCacheSync(mctx)).To(BeTrue())
			r := &WalletReconciler{Config: testConfig, Client: mgr.GetClient(), Scheme: mgr.GetScheme(), APIReader: mgr.GetAPIReader(), Shops: testShops}
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: keyOf(w)})
			Expect(err).NotTo(HaveOccurred())
			Consistently(func() []string { return lines("Wallet created", "acme-w1") }, "2s").Should(HaveLen(1))
			Expect(lines("Wallet deleted", "acme-w1")).To(BeEmpty())

			Expect(k8sClient.Delete(ctx, w)).To(Succeed())
			Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, keyOf(w), &shophubv1alpha1.Wallet{})) }, reasonTimeout).Should(BeTrue())
			Eventually(func() []string { return lines("Wallet deleted", "acme-w1") }, reasonTimeout).Should(HaveLen(1))
			Expect(lines("Wallet deleted", "acme-w1")[0]).To(ContainSubstring(`"shop": "acme"`))
			Consistently(func() []string { return lines("Wallet deleted", "acme-w1") }, "2s").Should(HaveLen(1))
			Expect(lines("Wallet created", "acme-w1")).To(HaveLen(1))
		})

		It("does not log a deletion while the Wallet is still held", func() {
			createShop()
			Eventually(func(g Gomega) {
				g.Expect(getWallet(g, newWallet(ns, "w", "")).Status.UsedBy).To(ContainElement(testShopName))
			}, reasonTimeout).Should(Succeed())
			Expect(k8sClient.Delete(ctx, newWallet(ns, "w", addrA))).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(readyOf(getWallet(g, newWallet(ns, "w", "")).Status.Conditions)).To(Equal("False/" + ReasonInUse))
			}, reasonTimeout).Should(Succeed())
			Expect(lines("Wallet deleted", "w")).To(BeEmpty())
		})

		It("says that the shop is unknown without the label", func() {
			w := &shophubv1alpha1.Wallet{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: ns}, Spec: shophubv1alpha1.WalletSpec{Address: addrB}}
			Expect(k8sClient.Create(ctx, w)).To(Succeed())
			Eventually(func() []string { return lines("Wallet created", "plain") }, reasonTimeout).Should(HaveLen(1))
			Expect(lines("Wallet created", "plain")[0]).To(ContainSubstring(`"shop": "unknown"`))
		})
	})
})

// recordingClient remembers the kinds that were server-side applied.
type recordingClient struct {
	client.Client
	kinds []string
	json  map[string]string
}

func (r *recordingClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if u, ok := obj.(interface{ GetKind() string }); ok {
		r.kinds = append(r.kinds, u.GetKind())
		if r.json == nil {
			r.json = map[string]string{}
		}
		b, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		r.json[u.GetKind()] = string(b)
	}
	return r.Client.Apply(ctx, obj, opts...)
}
