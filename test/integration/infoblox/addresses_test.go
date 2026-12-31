//go:build integration

package infoblox_test

import (
	"fmt"
	"net/netip"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/pkg/infoblox"
)

// addressesOf returns all addresses of a host record.
func addressesOf(hr *ibHostRecord) []netip.Addr {
	addrs := make([]netip.Addr, 0, len(hr.IPv4Addrs)+len(hr.IPv6Addrs))
	for _, a := range hr.IPv4Addrs {
		addrs = append(addrs, a.Addr)
	}
	for _, a := range hr.IPv6Addrs {
		addrs = append(addrs, a.Addr)
	}
	return addrs
}

// inSubnet matches an address that is part of the given subnet.
func inSubnet(subnet netip.Prefix) OmegaMatcher {
	return Satisfy(subnet.Contains)
}

// getHostRecord reads a host record straight from Infoblox.
func getHostRecord(ref string) *ibHostRecord {
	hr, err := wapi.getHostRecord(ref)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return hr
}

// findHostRecords returns the host records of a hostname straight from Infoblox.
func findHostRecords(hostname string) []ibHostRecord {
	records, err := wapi.findHostRecords(hostname)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return records
}

// deleteHostRecords deletes all host records of a hostname.
func deleteHostRecords(hostname string) {
	for _, hr := range findHostRecords(hostname) {
		ExpectWithOffset(1, wapi.deleteObject(hr.Ref)).To(Succeed())
	}
}

// expectHostRecordGone asserts that Infoblox reports the host record as not found.
func expectHostRecordGone(ref string) {
	_, err := wapi.getHostRecord(ref)
	ExpectWithOffset(1, err).To(MatchError(errNotFound), "expected the host record to be gone")
}

// createHostRecord creates a host record with the next available address in each subnet.
func createHostRecord(hostname string, subnets ...netip.Prefix) *ibHostRecord {
	created, err := wapi.createHostRecord(testView, testView, hostname, subnets...)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, addressesOf(created)).To(HaveLen(len(subnets)))
	return created
}

var _ = Describe("IP Address Management", func() {
	var hostname string
	logger := GinkgoLogr

	BeforeEach(func() {
		hostname = "testmachine-1." + domain
	})

	When("no host record exists", func() {
		AfterEach(func() {
			deleteHostRecords(hostname)
		})

		DescribeTable("creates a new host record and allocates an IP",
			func(subnet func() netip.Prefix) {
				addr, err := testClient.GetOrAllocateAddress(ctx, testView, testView, subnet(), hostname, "", logger)
				Expect(err).NotTo(HaveOccurred())
				Expect(subnet().Contains(addr)).To(BeTrue(), "expected %s to be in %s", addr, subnet())

				records := findHostRecords(hostname)
				Expect(records).To(HaveLen(1))
				Expect(addressesOf(&records[0])).To(ConsistOf(addr))
			},
			Entry("IPv4", func() netip.Prefix { return v4subnet1 }),
			Entry("IPv6", func() netip.Prefix { return v6subnet1 }),
		)

		It("does nothing when releasing an address", func() {
			Expect(testClient.ReleaseAddress(ctx, testView, hostname, v4subnet1.Addr().Next(), logger)).To(Succeed())

			Expect(findHostRecords(hostname)).To(BeEmpty())
		})

		It("reports an address as not assigned", func() {
			assigned, err := testClient.IsAddressAssigned(ctx, testView, hostname, v4subnet1.Addr().Next())

			Expect(err).NotTo(HaveOccurred())
			Expect(assigned).To(BeFalse())
		})
	})

	When("a host record with one address exists", func() {
		var hostRecord *ibHostRecord
		var hrDeleted bool
		BeforeEach(func() {
			hostRecord = nil
			hrDeleted = false
		})
		AfterEach(func() {
			if hostRecord != nil && !hrDeleted {
				Expect(wapi.deleteObject(hostRecord.Ref)).To(Succeed())
			}
		})

		DescribeTable("allocating",
			func(recordSubnet, requestSubnet func() netip.Prefix, wantExisting bool) {
				hostRecord = createHostRecord(hostname, recordSubnet())
				existing := addressesOf(hostRecord)

				addr, err := testClient.GetOrAllocateAddress(ctx, testView, testView, requestSubnet(), hostname, "", logger)

				Expect(err).NotTo(HaveOccurred())
				if wantExisting {
					Expect(existing).To(ConsistOf(addr))
					Expect(addressesOf(getHostRecord(hostRecord.Ref))).To(ConsistOf(existing))
					return
				}
				Expect(requestSubnet().Contains(addr)).To(BeTrue(), "expected %s to be in %s", addr, requestSubnet())
				Expect(addressesOf(getHostRecord(hostRecord.Ref))).To(ConsistOf(existing[0], addr))
			},
			Entry("returns the existing IPv4 address for the same subnet",
				func() netip.Prefix { return v4subnet1 }, func() netip.Prefix { return v4subnet1 }, true),
			Entry("adds an IPv4 address for a different subnet",
				func() netip.Prefix { return v4subnet1 }, func() netip.Prefix { return v4subnet2 }, false),
			Entry("adds an IPv6 address to an IPv4 record",
				func() netip.Prefix { return v4subnet1 }, func() netip.Prefix { return v6subnet1 }, false),
			Entry("returns the existing IPv6 address for the same subnet",
				func() netip.Prefix { return v6subnet1 }, func() netip.Prefix { return v6subnet1 }, true),
			Entry("adds an IPv6 address for a different subnet",
				func() netip.Prefix { return v6subnet1 }, func() netip.Prefix { return v6subnet2 }, false),
			Entry("adds an IPv4 address to an IPv6 record",
				func() netip.Prefix { return v6subnet1 }, func() netip.Prefix { return v4subnet1 }, false),
		)

		DescribeTable("reports whether an address is assigned to the host record",
			func(subnet func() netip.Prefix) {
				hostRecord = createHostRecord(hostname, subnet())
				addr := addressesOf(hostRecord)[0]

				assigned, err := testClient.IsAddressAssigned(ctx, testView, hostname, addr)
				Expect(err).NotTo(HaveOccurred())
				Expect(assigned).To(BeTrue(), "expected %s to be assigned", addr)

				assigned, err = testClient.IsAddressAssigned(ctx, testView, hostname, addr.Next())
				Expect(err).NotTo(HaveOccurred())
				Expect(assigned).To(BeFalse(), "expected %s not to be assigned", addr.Next())
			},
			Entry("IPv4", func() netip.Prefix { return v4subnet1 }),
			Entry("IPv6", func() netip.Prefix { return v6subnet1 }),
		)

		DescribeTable("deletes the host record when releasing its only address",
			func(subnet func() netip.Prefix) {
				hostRecord = createHostRecord(hostname, subnet())

				Expect(testClient.ReleaseAddress(ctx, testView, hostname, addressesOf(hostRecord)[0], logger)).To(Succeed())

				expectHostRecordGone(hostRecord.Ref)
				hrDeleted = true
			},
			Entry("IPv4", func() netip.Prefix { return v4subnet1 }),
			Entry("IPv6", func() netip.Prefix { return v6subnet1 }),
		)

		DescribeTable("does not change the host record when releasing an address it does not hold",
			func(recordSubnet, releaseSubnet func() netip.Prefix) {
				hostRecord = createHostRecord(hostname, recordSubnet())

				Expect(testClient.ReleaseAddress(ctx, testView, hostname, releaseSubnet().Addr().Next(), logger)).To(Succeed())

				Expect(addressesOf(getHostRecord(hostRecord.Ref))).To(ConsistOf(addressesOf(hostRecord)))
			},
			Entry("IPv4", func() netip.Prefix { return v4subnet1 }, func() netip.Prefix { return v4subnet2 }),
			Entry("IPv6", func() netip.Prefix { return v6subnet1 }, func() netip.Prefix { return v6subnet2 }),
		)
	})

	When("a host record with multiple addresses exists", func() {
		var hostRecord *ibHostRecord
		BeforeEach(func() {
			hostRecord = nil
		})
		AfterEach(func() {
			if hostRecord == nil {
				return
			}
			Expect(wapi.deleteObject(hostRecord.Ref)).To(Succeed())
		})

		DescribeTable("keeps the host record and only removes the released address",
			func(recordSubnets func() []netip.Prefix, releaseSubnet func() netip.Prefix) {
				hostRecord = createHostRecord(hostname, recordSubnets()...)
				var released netip.Addr
				for _, addr := range addressesOf(hostRecord) {
					if releaseSubnet().Contains(addr) {
						released = addr
					}
				}

				Expect(testClient.ReleaseAddress(ctx, testView, hostname, released, logger)).To(Succeed())

				remaining := addressesOf(getHostRecord(hostRecord.Ref))
				Expect(remaining).To(HaveLen(len(recordSubnets()) - 1))
				Expect(remaining).NotTo(ContainElement(inSubnet(releaseSubnet())))
			},
			Entry("IPv4 record",
				func() []netip.Prefix { return []netip.Prefix{v4subnet1, v4subnet2} }, func() netip.Prefix { return v4subnet1 }),
			Entry("IPv6 record",
				func() []netip.Prefix { return []netip.Prefix{v6subnet1, v6subnet2} }, func() netip.Prefix { return v6subnet1 }),
			Entry("mixed record, releasing IPv4",
				func() []netip.Prefix { return []netip.Prefix{v4subnet1, v6subnet1} }, func() netip.Prefix { return v4subnet1 }),
			Entry("mixed record, releasing IPv6",
				func() []netip.Prefix { return []netip.Prefix{v4subnet1, v6subnet1} }, func() netip.Prefix { return v6subnet1 }),
		)
	})

	When("the network is full", func() {
		var (
			hostnames   []string
			fullNetwork *ibNetwork
		)
		BeforeEach(func() {
			hostnames = nil
			fullNetwork = nil
		})
		AfterEach(func() {
			for _, name := range hostnames {
				deleteHostRecords(name)
			}
			if fullNetwork != nil {
				Expect(wapi.deleteObject(fullNetwork.Ref)).To(Succeed())
			}
		})

		// fillNetwork allocates addresses in a small network until Infoblox has none left, and returns its error.
		fillNetwork := func(container netip.Prefix, prefixLen int) (netip.Prefix, error) {
			fullNetwork = allocateNetwork(container, prefixLen)
			subnet := fullNetwork.CIDR
			for i := range 5 {
				name := fmt.Sprintf("full-%d.%s", i, domain)
				hostnames = append(hostnames, name)
				if _, err := testClient.GetOrAllocateAddress(ctx, testView, testView, subnet, name, "", logger); err != nil {
					ExpectWithOffset(1, i).To(BeNumerically(">", 0), "expected at least one allocation before the network is full")
					return subnet, err
				}
			}
			Fail(fmt.Sprintf("network %s was not full after 5 allocations", subnet))
			return subnet, nil
		}

		DescribeTable("reports a full network when creating a host record",
			func(container func() netip.Prefix, prefixLen int) {
				_, err := fillNetwork(container(), prefixLen)

				Expect(infoblox.IsNoAddressAvailableError(err)).To(BeTrue(), "expected a full network, got %v", err)
			},
			Entry("IPv4", func() netip.Prefix { return v4container }, 30),
			Entry("IPv6", func() netip.Prefix { return v6container }, 126),
		)

		DescribeTable("reports a full network when adding an address to an existing host record",
			func(container func() netip.Prefix, prefixLen int, otherSubnet func() netip.Prefix) {
				subnet, _ := fillNetwork(container(), prefixLen)
				name := "full-update." + domain
				hostnames = append(hostnames, name)
				createHostRecord(name, otherSubnet())

				_, err := testClient.GetOrAllocateAddress(ctx, testView, testView, subnet, name, "", logger)

				Expect(infoblox.IsNoAddressAvailableError(err)).To(BeTrue(), "expected a full network, got %v", err)
			},
			Entry("IPv4", func() netip.Prefix { return v4container }, 30, func() netip.Prefix { return v4subnet1 }),
			Entry("IPv6", func() netip.Prefix { return v6container }, 126, func() netip.Prefix { return v6subnet1 }),
		)
	})
})
