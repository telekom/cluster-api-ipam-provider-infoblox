//go:build integration

package infoblox_test

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	ibclient "github.com/infobloxopen/infoblox-go-client/v2"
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
	// ibConnector and ibObjMgr talk to the instance directly to arrange and clean up fixtures.
	ibConnector *ibclient.Connector
	ibObjMgr    ibclient.IBObjectManager
	testView    string

	testNetworkIPv4    netip.Prefix
	v4testIBNetwork    *ibclient.NetworkContainer
	v4subnet1IBNetwork *ibclient.Network
	v4subnet2IBNetwork *ibclient.Network
	v4subnet1          netip.Prefix
	v4subnet2          netip.Prefix

	v6testIBNetwork    *ibclient.NetworkContainer
	v6subnet1IBNetwork *ibclient.Network
	v6subnet2IBNetwork *ibclient.Network
	v6subnet1          netip.Prefix
	v6subnet2          netip.Prefix

	networkView *ibclient.NetworkView

	domain            string
	netviewWasCreated bool
)

func TestInfoblox(t *testing.T) {
	format.MaxLength = 0
	RegisterFailHandler(Fail)
	RunSpecs(t, "Infoblox")
}

var _ = BeforeSuite(func() {
	netviewWasCreated = false
	testView = getInfobloxTestEnvVar("network_view", defaultView)
	testNetworkIPv4 = netip.MustParsePrefix(getInfobloxTestEnvVar("v4network", "192.168.200.0/24"))
	testNetworkIPv6 := netip.MustParsePrefix(getInfobloxTestEnvVar("v6network", "fdf0:9824:ab5c:6f73:0000:0000:0000:0000/120"))

	config, err := configFromEnv()
	Expect(err).NotTo(HaveOccurred())

	testClient, err = infoblox.NewClient(config)
	Expect(err).NotTo(HaveOccurred())
	Expect(testClient).NotTo(BeNil())

	ibConnector, err = newIBConnector(config)
	Expect(err).NotTo(HaveOccurred())
	ibObjMgr = ibclient.NewObjectManager(ibConnector, "cluster-api-ipam-provider-infoblox", "")

	exists, err := testClient.CheckNetworkViewExists(ctx, testView)
	Expect(err).NotTo(HaveOccurred())

	if !exists {
		networkView, err = ibObjMgr.CreateNetworkView(testView, "", ibclient.EA{})
		Expect(err).NotTo(HaveOccurred())
		Expect(networkView).NotTo(BeNil())
		netviewWasCreated = true
	} else {
		networkView, err = ibObjMgr.GetNetworkView(testView)
		Expect(err).NotTo(HaveOccurred())
	}

	exists, err = testClient.CheckNetworkViewExists(ctx, testView)
	Expect(err).NotTo(HaveOccurred())
	Expect(exists).To(BeTrue())

	v4testIBNetwork, err = allocateNetworkContainer(testNetworkIPv4.String(), false)
	Expect(err).NotTo(HaveOccurred())
	Expect(v4testIBNetwork).NotTo(BeNil())

	v4subnet1IBNetwork, v4subnet1 = allocateNetwork(v4testIBNetwork.Cidr, 28, false)
	v4subnet2IBNetwork, v4subnet2 = allocateNetwork(v4testIBNetwork.Cidr, 28, false)

	v6testIBNetwork, err = allocateNetworkContainer(testNetworkIPv6.String(), true)
	Expect(err).NotTo(HaveOccurred())
	Expect(v6testIBNetwork).NotTo(BeNil())
	v6subnet1IBNetwork, v6subnet1 = allocateNetwork(v6testIBNetwork.Cidr, 124, true)
	v6subnet2IBNetwork, v6subnet2 = allocateNetwork(v6testIBNetwork.Cidr, 124, true)

	v4testNetworkAddr := strings.Split(v4testIBNetwork.Cidr, "/")[0]
	Expect(v4testNetworkAddr).NotTo(BeEmpty())
	domain = strings.ReplaceAll(strings.ReplaceAll(v4testNetworkAddr, ".", ""), ":", "") + ".capi-ipam.telekom.test"
})

func allocateNetwork(cidr string, prefix uint, isIPv6 bool) (*ibclient.Network, netip.Prefix) {
	ibNetwork, err := ibObjMgr.AllocateNetwork(testView, cidr, isIPv6, prefix, "", ibclient.EA{})
	Expect(err).NotTo(HaveOccurred())
	Expect(ibNetwork).NotTo(BeNil())
	p, err := netip.ParsePrefix(ibNetwork.Cidr)
	Expect(err).NotTo(HaveOccurred())
	return ibNetwork, p
}

func allocateNetworkContainer(cidr string, isIPv6 bool) (*ibclient.NetworkContainer, error) {
	networkContainer, err := ibObjMgr.GetNetworkContainer(testView, cidr, isIPv6, ibclient.EA{})

	if networkContainer == nil {
		networkContainer, err = ibObjMgr.CreateNetworkContainer(testView, cidr, isIPv6, "", ibclient.EA{})
	}

	return networkContainer, err
}

var _ = AfterSuite(func() {
	// Infoblox turns networks into network containers when creating subnets in them, so we need to delete the network container
	nc, err := ibObjMgr.GetNetworkContainer(testView, v4testIBNetwork.Cidr, false, ibclient.EA{})
	Expect(err).NotTo(HaveOccurred())
	Expect(nc).NotTo(BeNil())
	_, err = ibObjMgr.DeleteNetworkContainer(nc.Ref)
	Expect(err).NotTo(HaveOccurred())

	nc, err = ibObjMgr.GetNetworkContainer(testView, v6testIBNetwork.Cidr, true, ibclient.EA{})
	Expect(err).NotTo(HaveOccurred())
	Expect(nc).NotTo(BeNil())
	_, err = ibObjMgr.DeleteNetworkContainer(nc.Ref)
	Expect(err).NotTo(HaveOccurred())

	if netviewWasCreated {
		_, err = ibObjMgr.DeleteNetworkView(networkView.Ref)
		Expect(err).NotTo(HaveOccurred())
	}
})
