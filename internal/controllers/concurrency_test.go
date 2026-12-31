package controllers

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/api/v1alpha1"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/internal/index"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/internal/wapifake"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/pkg/infoblox"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/cluster-api-ipam-provider-in-cluster/pkg/ipamutil"
	ipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// overlapGate holds requests until two of them are in flight, or until hookTimeout if the second one never comes.
type overlapGate struct {
	mu       sync.Mutex
	inFlight int
	open     bool
	opened   chan struct{}
}

func newOverlapGate() *overlapGate {
	return &overlapGate{opened: make(chan struct{})}
}

func (g *overlapGate) pass() {
	g.mu.Lock()
	g.inFlight++
	if g.inFlight == 2 && !g.open {
		g.open = true
		close(g.opened)
	}
	g.mu.Unlock()
	select {
	case <-g.opened:
	case <-time.After(hookTimeout):
	}
	g.mu.Lock()
	g.inFlight--
	g.mu.Unlock()
}

func (g *overlapGate) overlapped() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.open
}

// This spec runs the claim and the pool controller with several workers, as --max-concurrent-reconciles does, with
// the real Infoblox client against a fake WAPI server.
var _ = Describe("controllers with several workers", func() {
	const (
		workers     = 4
		hosts       = 5
		networkView = "default"
	)
	pools := map[string]string{"pool-a": "10.0.0.0/24", "pool-b": "10.0.1.0/24"}

	It("should allocate and release the addresses of sibling claims in parallel", func() {
		namespace := createNamespace()
		store := wapifake.NewHostRecords(networkView)
		networkChecks, hostRecordRequests := newOverlapGate(), newOverlapGate()
		var mu sync.Mutex
		var rejected []string
		fake := wapifake.New(GinkgoTB())
		fake.Handle(func(req wapifake.Request) wapifake.Response {
			switch req.Path {
			case "network":
				networkChecks.pass()
				return wapifake.JSON(http.StatusOK, `[{"_ref": "network/abc"}]`)
			case "networkview", "view":
				return wapifake.JSON(http.StatusOK, `[{"_ref": "view/abc"}]`)
			}
			hostRecordRequests.pass()
			// Gives a sibling claim time to interfere between the requests of one allocation or release.
			time.Sleep(10 * time.Millisecond)
			resp := store.Handle(req)
			if resp.Status >= http.StatusBadRequest {
				mu.Lock()
				defer mu.Unlock()
				rejected = append(rejected, fmt.Sprintf("%s %s: %s", req.Method, req.Path, resp.Body))
			}
			return resp
		})

		By("starting the controllers")
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:  scheme.Scheme,
			Cache:   cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
			Metrics: metricsserver.Options{BindAddress: "0"},
			Controller: config.Controller{
				MaxConcurrentReconciles: workers,
				// Another spec registers the same controllers in this process.
				SkipNameValidation: ptr.To(true),
			},
		})
		Expect(err).NotTo(HaveOccurred())
		mgrCtx, stop := context.WithCancel(ctx)
		Expect(index.SetupIndexes(mgrCtx, mgr.GetFieldIndexer())).To(Succeed())
		clients := infoblox.NewClientCache(infoblox.NewClient)
		Expect((&ipamutil.ClaimReconciler{
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
			Adapter: &InfobloxProviderAdapter{
				K8sClient:                        mgr.GetClient(),
				K8sReader:                        mgr.GetAPIReader(),
				OperatorNamespace:                namespace,
				GetInfobloxClientFunc:            clients.Get,
				GetInfobloxClientForInstanceFunc: GetInfobloxClientForInstance,
				NewHostnameResolverFunc:          NewHostnameResolver,
			},
		}).SetupWithManager(mgrCtx, mgr)).To(Succeed())
		Expect((&InfobloxIPPoolReconciler{
			Client:                mgr.GetClient(),
			APIReader:             mgr.GetAPIReader(),
			Scheme:                mgr.GetScheme(),
			OperatorNamespace:     namespace,
			GetInfobloxClientFunc: clients.Get,
		}).SetupWithManager(mgr)).To(Succeed())
		stopped := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(stopped)
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()
		DeferCleanup(func() {
			stop()
			Eventually(stopped).WithTimeout(managerTimeout).Should(BeClosed())
		})

		By("creating the instance and the pools")
		createObj(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: namespace},
			StringData: map[string]string{"username": "user", "password": "pass"},
		})
		instance := &v1alpha1.InfobloxInstance{
			ObjectMeta: metav1.ObjectMeta{Name: namespace + "-instance"},
			Spec: v1alpha1.InfobloxInstanceSpec{
				Host:                 fake.Host(),
				Port:                 fake.Port(),
				WAPIVersion:          "2.12",
				CustomCAPath:         fake.CAFile(GinkgoTB()),
				CredentialsSecretRef: v1alpha1.CredentialsReferece{Name: "credentials"},
			},
		}
		createObj(instance)
		DeferCleanup(func() { Expect(client.IgnoreNotFound(apiClient.Delete(ctx, instance))).To(Succeed()) })
		for name, cidr := range pools {
			createObj(&v1alpha1.InfobloxIPPool{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec: v1alpha1.InfobloxIPPoolSpec{
					InstanceRef: v1alpha1.InstanceReference{Name: instance.Name},
					Subnets:     []v1alpha1.Subnet{{CIDR: cidr}},
					NetworkView: networkView,
					DNSZone:     "example.com",
				},
			})
		}
		for name := range pools {
			Eventually(func(g Gomega) {
				pool := &v1alpha1.InfobloxIPPool{}
				g.Expect(apiClient.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, pool)).To(Succeed())
				g.Expect(pool).To(haveReadyCondition(metav1.ConditionTrue, v1alpha1.ReadyReason))
			}).WithTimeout(managerTimeout).WithPolling(managerPolling).Should(Succeed())
		}
		Expect(networkChecks.overlapped()).To(BeTrue(), "the pools must be reconciled in parallel")

		By("creating one claim per pool for each host")
		for i := range hosts {
			for pool := range pools {
				claim := newClaim(fmt.Sprintf("host-%d-%s", i, pool), namespace, v1alpha1.InfobloxIPPoolKind, pool)
				claim.Annotations = map[string]string{hostnameAnnotation: fmt.Sprintf("host-%d.example.com", i)}
				createObj(&claim)
			}
		}
		addresses := &ipamv1.IPAddressList{}
		Eventually(func(g Gomega) {
			g.Expect(apiClient.List(ctx, addresses, client.InNamespace(namespace))).To(Succeed())
			g.Expect(addresses.Items).To(HaveLen(hosts * len(pools)))
		}).WithTimeout(managerTimeout).WithPolling(managerPolling).Should(Succeed())
		Expect(hostRecordRequests.overlapped()).To(BeTrue(), "the claims must be reconciled in parallel")

		want := map[string][]netip.Addr{}
		for _, address := range addresses.Items {
			host := address.Name[:len("host-0")] + ".example.com"
			want[host] = append(want[host], netip.MustParseAddr(address.Spec.Address))
		}
		records := store.Records()
		Expect(records).To(HaveLen(hosts), "sibling claims share one host record")
		for _, record := range records {
			Expect(record.IPv4Addrs).To(ConsistOf(want[record.Name]), "host record %s", record.Name)
		}

		By("deleting all claims at once")
		Expect(apiClient.DeleteAllOf(ctx, &ipamv1.IPAddressClaim{}, client.InNamespace(namespace))).To(Succeed())
		Eventually(func(g Gomega) {
			claims := &ipamv1.IPAddressClaimList{}
			g.Expect(apiClient.List(ctx, claims, client.InNamespace(namespace))).To(Succeed())
			g.Expect(claims.Items).To(BeEmpty())
		}).WithTimeout(managerTimeout).WithPolling(managerPolling).Should(Succeed())
		Expect(store.Records()).To(BeEmpty(), "every address must be released")

		mu.Lock()
		defer mu.Unlock()
		Expect(rejected).To(BeEmpty(), "with the lock, no claim runs into the changes of its sibling")
	})
})
