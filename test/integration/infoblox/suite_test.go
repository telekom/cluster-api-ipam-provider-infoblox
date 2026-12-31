//go:build integration

package infoblox_test

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/format"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/pkg/infoblox"
)

const defaultView = "capi-ipam-dev"

var (
	ctx = context.Background()

	// testClient is the client under test, only its public API is used.
	testClient infoblox.Client
	// wapi talks to the instance directly to arrange, inspect and clean up fixtures.
	wapi     *wapiClient
	testView string

	v4container netip.Prefix
	v4subnet1   netip.Prefix
	v4subnet2   netip.Prefix

	v6container netip.Prefix
	v6subnet1   netip.Prefix
	v6subnet2   netip.Prefix

	domain string
	// createdNetworkView is the reference of the network view if the suite created it.
	createdNetworkView string
)

func TestInfoblox(t *testing.T) {
	format.MaxLength = 0
	RegisterFailHandler(Fail)
	RunSpecs(t, "Infoblox")
}

var _ = BeforeSuite(func() {
	testView = getInfobloxTestEnvVar("network_view", defaultView)
	v4container = netip.MustParsePrefix(getInfobloxTestEnvVar("v4network", "192.168.200.0/24"))
	v6container = netip.MustParsePrefix(getInfobloxTestEnvVar("v6network", "fdf0:9824:ab5c:6f73:0000:0000:0000:0000/120"))

	config, err := configFromEnv()
	Expect(err).NotTo(HaveOccurred())

	testClient, err = infoblox.NewClient(config)
	Expect(err).NotTo(HaveOccurred())
	Expect(testClient).NotTo(BeNil())

	wapi, err = newWapiClient(config)
	Expect(err).NotTo(HaveOccurred())

	exists, err := testClient.CheckNetworkViewExists(ctx, testView)
	Expect(err).NotTo(HaveOccurred())

	if !exists {
		createdNetworkView, err = wapi.createNetworkView(testView)
		Expect(err).NotTo(HaveOccurred())
	}

	exists, err = testClient.CheckNetworkViewExists(ctx, testView)
	Expect(err).NotTo(HaveOccurred())
	Expect(exists).To(BeTrue())

	ensureNetworkContainer(v4container)
	v4subnet1 = allocateNetwork(v4container, 28).CIDR
	v4subnet2 = allocateNetwork(v4container, 28).CIDR

	ensureNetworkContainer(v6container)
	v6subnet1 = allocateNetwork(v6container, 124).CIDR
	v6subnet2 = allocateNetwork(v6container, 124).CIDR

	domain = strings.ReplaceAll(v4container.Addr().String(), ".", "") + ".capi-ipam.telekom.test"
})

func allocateNetwork(container netip.Prefix, prefixLen int) *ibNetwork {
	network, err := wapi.allocateNetwork(testView, container, prefixLen)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return network
}

func ensureNetworkContainer(cidr netip.Prefix) {
	_, err := wapi.findNetworkContainer(testView, cidr)
	if errors.Is(err, errNotFound) {
		_, err = wapi.createNetworkContainer(testView, cidr)
	}
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
}

var _ = AfterSuite(func() {
	for _, cidr := range []netip.Prefix{v4container, v6container} {
		container, err := wapi.findNetworkContainer(testView, cidr)
		Expect(err).NotTo(HaveOccurred())
		Expect(wapi.deleteObject(container.Ref)).To(Succeed())
	}

	if createdNetworkView != "" {
		Expect(wapi.deleteObject(createdNetworkView)).To(Succeed())
	}
})
