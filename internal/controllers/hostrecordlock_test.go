package controllers

import (
	"context"
	"net/http"
	"net/netip"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/api/v1alpha1"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/internal/wapifake"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/pkg/infoblox"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/cluster-api-ipam-provider-in-cluster/pkg/ipamutil"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// hookTimeout is how long a hook of the fake WAPI server holds a request for a sibling claim. With the lock, the
// sibling cannot get there, and the hook lets the request go after this time.
const hookTimeout = time.Second

// The claims of one Machine share its host record. These specs reconcile two such sibling claims at the same time,
// with the real Infoblox client against a fake WAPI server, and hold a request of one claim in the fake while the
// other one runs.
var _ = Describe("Host record lock", func() {
	const (
		instanceName = "test-instance"
		networkView  = "default"
		hostName     = "machine-1.example.com"
	)

	var (
		namespace  string
		fake       *wapifake.Server
		store      *wapifake.HostRecords
		reconciler *ipamutil.ClaimReconciler
	)

	reconcileClaim := func(name string) error {
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name, Namespace: namespace}})
		return err
	}

	// reconcileInParallel reconciles the claims at the same time and returns their errors.
	reconcileInParallel := func(names ...string) []error {
		errs := make([]error, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Go(func() { errs[i] = reconcileClaim(name) })
		}
		wg.Wait()
		return errs
	}

	// createPool creates a ready pool with one subnet. All pools share the network view and the DNS zone.
	createPool := func(name, cidr string) {
		pool := &v1alpha1.InfobloxIPPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: v1alpha1.InfobloxIPPoolSpec{
				InstanceRef: v1alpha1.InstanceReference{Name: instanceName},
				Subnets:     []v1alpha1.Subnet{{CIDR: cidr}},
				NetworkView: networkView,
				DNSZone:     "example.com",
			},
		}
		ExpectWithOffset(1, apiClient.Create(ctx, pool)).To(Succeed())
		pool.Status.Conditions = []metav1.Condition{{
			Type:               clusterv1.ReadyCondition,
			Status:             metav1.ConditionTrue,
			Reason:             v1alpha1.ReadyReason,
			LastTransitionTime: metav1.Now(),
		}}
		ExpectWithOffset(1, apiClient.Status().Update(ctx, pool)).To(Succeed())
	}

	// createClaim creates a claim of the shared host and runs the reconciliation that only adds the release finalizer.
	createClaim := func(name, poolName string) {
		claim := newClaim(name, namespace, v1alpha1.InfobloxIPPoolKind, poolName)
		claim.Annotations = map[string]string{hostnameAnnotation: hostName}
		ExpectWithOffset(1, apiClient.Create(ctx, &claim)).To(Succeed())
		ExpectWithOffset(1, reconcileClaim(name)).To(Succeed())
	}

	addressOf := func(name string) netip.Addr {
		address := &ipamv1.IPAddress{}
		ExpectWithOffset(1, apiClient.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, address)).To(Succeed())
		return netip.MustParseAddr(address.Spec.Address)
	}

	BeforeEach(func() {
		namespace = createNamespace()
		fake = wapifake.New(GinkgoTB())
		store = wapifake.NewHostRecords(networkView)
		fake.Handle(store.Handle)
		ibc, err := infoblox.NewClient(infoblox.Config{
			HostConfig: infoblox.HostConfig{Host: fake.Host(), Port: fake.Port(), Version: "2.12", CustomCAPath: fake.CAFile(GinkgoTB())},
			AuthConfig: infoblox.AuthConfig{Username: "user", Password: "pass"},
		})
		Expect(err).NotTo(HaveOccurred())
		reconciler = &ipamutil.ClaimReconciler{
			Client: apiClient,
			Scheme: apiClient.Scheme(),
			Adapter: &InfobloxProviderAdapter{
				K8sReader: apiClient,
				GetInfobloxClientForInstanceFunc: func(_ context.Context, _ client.Reader, _, _ string, _ infoblox.GetClientFunc) (infoblox.Client, error) {
					return ibc, nil
				},
			},
		}
		createPool("pool-a", "10.0.0.0/24")
		createPool("pool-b", "10.0.1.0/24")
	})

	// Infoblox rejects the second record of a name in a DNS view (T4).
	It("should let sibling claims create the host record one after the other", func() {
		createClaim("claim-a", "pool-a")
		createClaim("claim-b", "pool-b")
		By("holding each search until both claims searched, so that without the lock both find no record")
		var mu sync.Mutex
		searches := 0
		bothSearched := make(chan struct{})
		fake.Handle(func(req wapifake.Request) wapifake.Response {
			if req.Method == http.MethodGet && req.Path == "record:host" {
				mu.Lock()
				searches++
				if searches == 2 {
					close(bothSearched)
				}
				mu.Unlock()
				select {
				case <-bothSearched:
				case <-time.After(hookTimeout):
				}
			}
			return store.Handle(req)
		})

		errs := reconcileInParallel("claim-a", "claim-b")

		Expect(errs).To(HaveEach(Succeed()))
		records := store.Records()
		Expect(records).To(HaveLen(1))
		Expect(records[0].IPv4Addrs).To(ConsistOf(addressOf("claim-a"), addressOf("claim-b")))
	})

	It("should not delete the host record with the address of a sibling claim", func() {
		createClaim("claim-a", "pool-a")
		Expect(reconcileClaim("claim-a")).To(Succeed())
		createClaim("claim-b", "pool-b")
		claimA := &ipamv1.IPAddressClaim{}
		Expect(apiClient.Get(ctx, client.ObjectKey{Name: "claim-a", Namespace: namespace}, claimA)).To(Succeed())
		Expect(apiClient.Delete(ctx, claimA)).To(Succeed())

		By("holding the DELETE of the release until the sibling claim has allocated")
		deleteReached := make(chan struct{})
		siblingDone := make(chan struct{})
		fake.Handle(func(req wapifake.Request) wapifake.Response {
			if req.Method == http.MethodDelete {
				close(deleteReached)
				select {
				case <-siblingDone:
				case <-time.After(hookTimeout):
				}
			}
			return store.Handle(req)
		})
		releaseErr := make(chan error, 1)
		go func() { releaseErr <- reconcileClaim("claim-a") }()
		Eventually(deleteReached).Should(BeClosed())
		allocateErr := make(chan error, 1)
		go func() {
			defer close(siblingDone)
			allocateErr <- reconcileClaim("claim-b")
		}()

		Eventually(releaseErr).WithTimeout(10 * hookTimeout).Should(Receive(Succeed()))
		Eventually(allocateErr).WithTimeout(10 * hookTimeout).Should(Receive(Succeed()))
		Expect(store.Records()).To(ContainElement(HaveField("IPv4Addrs", ContainElement(addressOf("claim-b")))),
			"the address of claim-b must stay reserved")
	})
})
