package infoblox

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/internal/wapifake"
)

const (
	testHostname    = "machine-1.example.com"
	testNetworkView = "my-view"
	testDNSView     = "default.my-view"
	// noDNSView is the view of a host record with DNS disabled (T5).
	noDNSView = "  "
)

var (
	testSubnetV4 = netip.MustParsePrefix("10.0.0.0/29")
	testSubnetV6 = netip.MustParsePrefix("fd00::/125")
	otherSubnet  = netip.MustParsePrefix("10.1.0.0/29")
)

// newHostRecordClient returns a client for a fake WAPI server that keeps host records in the test network view.
func newHostRecordClient(t *testing.T) (*client, *wapifake.Server, *wapifake.HostRecords) {
	t.Helper()
	c, fake := newTestClient(t)
	store := wapifake.NewHostRecords(testNetworkView)
	fake.Handle(store.Handle)
	return c, fake, store
}

// beforeWrites lets change modify the store before the store answers each request with the given method, as a
// parallel writer would.
func beforeWrites(fake *wapifake.Server, store *wapifake.HostRecords, method string, change func(wapifake.Request)) {
	fake.Handle(func(req wapifake.Request) wapifake.Response {
		if req.Method == method {
			change(req)
		}
		return store.Handle(req)
	})
}

func addr(s string) netip.Addr {
	return netip.MustParseAddr(s)
}

// methods returns the method and path of each request.
func methods(requests []wapifake.Request) []string {
	result := make([]string, 0, len(requests))
	for _, req := range requests {
		result = append(result, req.Method+" "+req.Path)
	}
	return result
}

// jsonBody returns the decoded JSON body of a request.
func jsonBody(g Gomega, req wapifake.Request) map[string]any {
	var body map[string]any
	g.Expect(json.Unmarshal(req.Body, &body)).To(Succeed())
	return body
}

func TestHostRecordAddresses(t *testing.T) {
	g := NewWithT(t)
	var hr hostRecord
	g.Expect(json.Unmarshal([]byte(`{
		"_ref": "record:host/abc:h/default",
		"ipv4addrs": [{"ipv4addr": "10.0.0.5"}, {"ipv4addr": "not-an-ip"}, {"ipv4addr": "10.1.0.5"}],
		"ipv6addrs": [{"ipv6addr": "fd00:0:0:0:0:0:0:5"}]
	}`), &hr)).To(Succeed())

	g.Expect(hr.addresses()).To(Equal([]netip.Addr{addr("10.0.0.5"), addr("10.1.0.5"), addr("fd00::5")}), "invalid addresses are skipped")
	g.Expect(hr.holds(addr("fd00::5"))).To(BeTrue(), "IPv6 compares parsed")
	g.Expect(hr.holds(addr("10.0.0.6"))).To(BeFalse())
	inSubnet, ok := hr.addressIn(otherSubnet)
	g.Expect(ok).To(BeTrue())
	g.Expect(inSubnet).To(Equal(addr("10.1.0.5")))
	_, ok = hr.addressIn(netip.MustParsePrefix("10.2.0.0/24"))
	g.Expect(ok).To(BeFalse())
}

func TestGetOrAllocateAddressCreatesHostRecord(t *testing.T) {
	tests := []struct {
		name      string
		subnet    netip.Prefix
		dnsZone   string
		wantAddr  netip.Addr
		wantList  string
		wantEntry map[string]any
	}{
		{
			name: "IPv4, DNS disabled", subnet: testSubnetV4, wantAddr: addr("10.0.0.1"),
			wantList: "ipv4addrs", wantEntry: map[string]any{"ipv4addr": "func:nextavailableip:10.0.0.0/29,my-view"},
		},
		{
			name: "IPv6, DNS disabled", subnet: testSubnetV6, wantAddr: addr("fd00::1"),
			wantList: "ipv6addrs", wantEntry: map[string]any{"ipv6addr": "func:nextavailableip:fd00::/125,my-view"},
		},
		{
			name: "IPv4, DNS enabled", subnet: testSubnetV4, dnsZone: "example.com", wantAddr: addr("10.0.0.1"),
			wantList: "ipv4addrs", wantEntry: map[string]any{"ipv4addr": "func:nextavailableip:10.0.0.0/29,my-view"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, fake, store := newHostRecordClient(t)

			got, err := c.GetOrAllocateAddress(t.Context(), testNetworkView, testDNSView, tt.subnet, testHostname, tt.dnsZone, logr.Discard())

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.wantAddr))
			requests := fake.Requests()
			g.Expect(methods(requests)).To(Equal([]string{"GET record:host", "POST record:host"}))
			wantQuery := url.Values{
				"name": {testHostname}, "network_view": {testNetworkView},
				"_return_fields": {hostRecordReturnFields}, "_proxy_search": {"GM"},
			}
			wantBody := map[string]any{
				"name": testHostname, "network_view": testNetworkView, "configure_for_dns": false,
				tt.wantList: []any{tt.wantEntry},
			}
			wantView := noDNSView
			if tt.dnsZone != "" {
				wantQuery.Set("view", testDNSView)
				wantBody["configure_for_dns"] = true
				wantBody["view"] = testDNSView
				wantView = testDNSView
			}
			g.Expect(requests[0].Query).To(Equal(wantQuery))
			g.Expect(requests[1].Query).To(Equal(url.Values{"_return_fields": {hostRecordReturnFields}}))
			g.Expect(jsonBody(g, requests[1])).To(Equal(wantBody))
			records := store.Records()
			g.Expect(records).To(HaveLen(1))
			g.Expect(records[0].View).To(Equal(wantView))
		})
	}
}

func TestGetOrAllocateAddressReturnsTheExistingAddress(t *testing.T) {
	g := NewWithT(t)
	c, fake, store := newHostRecordClient(t)
	store.Add(testHostname, testNetworkView, noDNSView, addr("10.1.0.3"), addr("10.0.0.4"), addr("10.0.0.2"))

	got, err := c.GetOrAllocateAddress(t.Context(), testNetworkView, testDNSView, testSubnetV4, testHostname, "", logr.Discard())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal(addr("10.0.0.4")), "the first address in the subnet, also with more than one")
	g.Expect(methods(fake.Requests())).To(Equal([]string{"GET record:host"}))
}

func TestGetOrAllocateAddressAddsAnAddressIncrementally(t *testing.T) {
	tests := []struct {
		name      string
		existing  netip.Addr
		subnet    netip.Prefix
		wantAddr  netip.Addr
		wantField string
		wantEntry map[string]any
	}{
		{
			name: "IPv4 to an IPv4 record", existing: addr("10.1.0.1"), subnet: testSubnetV4, wantAddr: addr("10.0.0.1"),
			wantField: "ipv4addrs+", wantEntry: map[string]any{"ipv4addr": "func:nextavailableip:10.0.0.0/29,my-view"},
		},
		{
			name: "IPv6 to an IPv4 record", existing: addr("10.1.0.1"), subnet: testSubnetV6, wantAddr: addr("fd00::1"),
			wantField: "ipv6addrs+", wantEntry: map[string]any{"ipv6addr": "func:nextavailableip:fd00::/125,my-view"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, fake, store := newHostRecordClient(t)
			existing := store.Add(testHostname, testNetworkView, noDNSView, tt.existing)

			got, err := c.GetOrAllocateAddress(t.Context(), testNetworkView, testDNSView, tt.subnet, testHostname, "", logr.Discard())

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.wantAddr))
			requests := fake.Requests()
			g.Expect(methods(requests)).To(Equal([]string{"GET record:host", "PUT " + existing.Ref}))
			g.Expect(requests[1].Query).To(Equal(url.Values{"_return_fields": {hostRecordReturnFields}}))
			g.Expect(jsonBody(g, requests[1])).To(Equal(map[string]any{tt.wantField: []any{tt.wantEntry}}),
				"only the new address, a full list would overwrite parallel changes")
			records := store.Records()
			g.Expect(records).To(HaveLen(1))
			g.Expect(append(records[0].IPv4Addrs, records[0].IPv6Addrs...)).To(ConsistOf(tt.existing, tt.wantAddr))
		})
	}
}

func TestGetOrAllocateAddressSearchesTheDNSViewOfTheZone(t *testing.T) {
	g := NewWithT(t)
	c, _, store := newHostRecordClient(t)
	store.Add(testHostname, testNetworkView, "other-dns-view", addr("10.1.0.1"))

	got, err := c.GetOrAllocateAddress(t.Context(), testNetworkView, testDNSView, testSubnetV4, testHostname, "example.com", logr.Discard())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal(addr("10.0.0.1")))
	records := store.Records()
	g.Expect(records).To(HaveLen(2), "a record in another DNS view is a different record")
	g.Expect(records[1].View).To(Equal(testDNSView))
}

func TestGetOrAllocateAddressFailsForMultipleHostRecords(t *testing.T) {
	g := NewWithT(t)
	c, fake, store := newHostRecordClient(t)
	store.Add(testHostname, testNetworkView, noDNSView, addr("10.1.0.1"))
	store.Add(testHostname, testNetworkView, noDNSView, addr("10.1.0.2"))

	_, err := c.GetOrAllocateAddress(t.Context(), testNetworkView, testDNSView, testSubnetV4, testHostname, "", logr.Discard())

	g.Expect(err).To(MatchError(`multiple (2) host records found for hostname "machine-1.example.com" in network view "my-view"`))
	g.Expect(methods(fake.Requests())).To(Equal([]string{"GET record:host"}), "it is not clear which record gets the address")
}

func TestGetOrAllocateAddressReportsAFullNetwork(t *testing.T) {
	fullSubnet := netip.MustParsePrefix("10.0.0.0/30")
	tests := []struct {
		name          string
		existing      []netip.Addr
		wantOperation string
	}{
		{name: "new host record", wantOperation: "POST record:host"},
		{name: "existing host record", existing: []netip.Addr{addr("10.1.0.1")}, wantOperation: "PUT record:host"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, _, store := newHostRecordClient(t)
			store.Add("other-host", testNetworkView, noDNSView, addr("10.0.0.1"), addr("10.0.0.2"))
			if tt.existing != nil {
				store.Add(testHostname, testNetworkView, noDNSView, tt.existing...)
			}

			_, err := c.GetOrAllocateAddress(t.Context(), testNetworkView, testDNSView, fullSubnet, testHostname, "", logr.Discard())

			g.Expect(IsNoAddressAvailableError(err)).To(BeTrue(), "expected a full network, got %v", err)
			var reqErr RequestError
			g.Expect(errors.As(err, &reqErr)).To(BeTrue())
			g.Expect(reqErr.Operation).To(Equal(tt.wantOperation))
		})
	}
}

func TestGetOrAllocateAddressReportsADuplicateName(t *testing.T) {
	g := NewWithT(t)
	c, fake, store := newHostRecordClient(t)
	// A parallel writer creates the record between the lookup and the POST.
	beforeWrites(fake, store, http.MethodPost, func(wapifake.Request) {
		store.Add(testHostname, testNetworkView, testDNSView, addr("10.0.0.5"))
	})

	_, err := c.GetOrAllocateAddress(t.Context(), testNetworkView, testDNSView, testSubnetV4, testHostname, "example.com", logr.Discard())

	g.Expect(err).To(MatchError(ContainSubstring("The record 'machine-1.example.com' already exists.")))
	g.Expect(IsNoAddressAvailableError(err)).To(BeFalse())
	g.Expect(store.Records()).To(HaveLen(1))
}

func TestGetOrAllocateAddressSendsEachRequestOnce(t *testing.T) {
	g := NewWithT(t)
	c, fake, store := newHostRecordClient(t)
	fake.Handle(func(req wapifake.Request) wapifake.Response {
		if req.Method == http.MethodPost {
			return wapifake.Response{Status: http.StatusBadGateway, ContentType: "text/html", Body: "<html>bad gateway</html>"}
		}
		return store.Handle(req)
	})

	_, err := c.GetOrAllocateAddress(t.Context(), testNetworkView, testDNSView, testSubnetV4, testHostname, "", logr.Discard())

	g.Expect(err).To(MatchError(ContainSubstring("HTTP error 502 (Bad Gateway)")))
	g.Expect(methods(fake.Requests())).To(Equal([]string{"GET record:host", "POST record:host"}))
}

func TestGetOrAllocateAddressReportsALookupInAMissingNetworkView(t *testing.T) {
	g := NewWithT(t)
	c, fake, _ := newHostRecordClient(t)

	_, err := c.GetOrAllocateAddress(t.Context(), "missing-view", testDNSView, testSubnetV4, testHostname, "", logr.Discard())

	g.Expect(err).To(MatchError(ContainSubstring("Network View missing-view not found")))
	var reqErr RequestError
	g.Expect(errors.As(err, &reqErr)).To(BeTrue())
	g.Expect(reqErr.Operation).To(Equal("GET record:host"))
	g.Expect(reqErr.Params).To(Equal(map[string]string{"name": testHostname, "network_view": "missing-view"}))
	g.Expect(methods(fake.Requests())).To(Equal([]string{"GET record:host"}), "a WAPI 404 on a search is no empty result")
}

func TestIsAddressAssigned(t *testing.T) {
	tests := []struct {
		name    string
		records [][]netip.Addr
		addr    netip.Addr
		want    bool
	}{
		{name: "IPv4 address is assigned", records: [][]netip.Addr{{addr("10.0.0.5"), addr("fd00::5")}}, addr: addr("10.0.0.5"), want: true},
		{name: "IPv6 address is assigned", records: [][]netip.Addr{{addr("fd00::5")}}, addr: addr("fd00::5"), want: true},
		{name: "another address in the same subnet", records: [][]netip.Addr{{addr("10.0.0.6")}}, addr: addr("10.0.0.5")},
		{name: "no host record", addr: addr("10.0.0.5")},
		{
			name:    "two host records, one holds the address",
			records: [][]netip.Addr{{addr("10.0.0.6")}, {addr("10.0.0.5")}},
			addr:    addr("10.0.0.5"), want: true,
		},
		{
			name:    "two host records hold the address",
			records: [][]netip.Addr{{addr("10.0.0.5")}, {addr("10.0.0.5")}},
			addr:    addr("10.0.0.5"), want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, fake, store := newHostRecordClient(t)
			for _, addrs := range tt.records {
				store.Add(testHostname, testNetworkView, noDNSView, addrs...)
			}

			assigned, err := c.IsAddressAssigned(t.Context(), testNetworkView, testHostname, tt.addr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(assigned).To(Equal(tt.want))
			requests := fake.Requests()
			g.Expect(methods(requests)).To(Equal([]string{"GET record:host"}))
			key := "ipv4addr"
			if tt.addr.Is6() {
				key = "ipv6addr"
			}
			g.Expect(requests[0].Query.Get(key)).To(Equal(tt.addr.String()))
			g.Expect(requests[0].Query.Has("view")).To(BeFalse(), "a record with DNS disabled has no DNS view")
		})
	}
}

func TestIsAddressAssignedReportsLookupErrors(t *testing.T) {
	g := NewWithT(t)
	c, _, _ := newHostRecordClient(t)

	_, err := c.IsAddressAssigned(t.Context(), "missing-view", testHostname, addr("10.0.0.5"))

	g.Expect(err).To(MatchError(ContainSubstring("Network View missing-view not found")))
}

func TestReleaseAddressDeletesTheRecordWithItsLastAddress(t *testing.T) {
	for _, released := range []netip.Addr{addr("10.0.0.5"), addr("fd00::5")} {
		t.Run(released.String(), func(t *testing.T) {
			g := NewWithT(t)
			c, fake, store := newHostRecordClient(t)
			record := store.Add(testHostname, testNetworkView, noDNSView, released)

			g.Expect(c.ReleaseAddress(t.Context(), testNetworkView, testHostname, released, logr.Discard())).To(Succeed())

			g.Expect(methods(fake.Requests())).To(Equal([]string{"GET record:host", "DELETE " + record.Ref}))
			g.Expect(store.Records()).To(BeEmpty())
		})
	}
}

func TestReleaseAddressRemovesOnlyTheReleasedAddress(t *testing.T) {
	tests := []struct {
		name      string
		released  netip.Addr
		wantField string
		wantEntry map[string]any
		remaining []netip.Addr
	}{
		{
			name: "IPv4", released: addr("10.0.0.6"),
			wantField: "ipv4addrs-", wantEntry: map[string]any{"ipv4addr": "10.0.0.6"},
			remaining: []netip.Addr{addr("10.0.0.5"), addr("fd00::5")},
		},
		{
			name: "IPv6", released: addr("fd00::5"),
			wantField: "ipv6addrs-", wantEntry: map[string]any{"ipv6addr": "fd00::5"},
			remaining: []netip.Addr{addr("10.0.0.5"), addr("10.0.0.6")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, fake, store := newHostRecordClient(t)
			// Two addresses in one subnet: the release must remove the address of the IPAddress, not the first one.
			record := store.Add(testHostname, testNetworkView, noDNSView, addr("10.0.0.5"), addr("10.0.0.6"), addr("fd00::5"))

			g.Expect(c.ReleaseAddress(t.Context(), testNetworkView, testHostname, tt.released, logr.Discard())).To(Succeed())

			requests := fake.Requests()
			g.Expect(methods(requests)).To(Equal([]string{"GET record:host", "PUT " + record.Ref}))
			g.Expect(jsonBody(g, requests[1])).To(Equal(map[string]any{tt.wantField: []any{tt.wantEntry}}))
			records := store.Records()
			g.Expect(records).To(HaveLen(1))
			g.Expect(append(records[0].IPv4Addrs, records[0].IPv6Addrs...)).To(ConsistOf(tt.remaining))
		})
	}
}

func TestReleaseAddressWithoutAHolder(t *testing.T) {
	g := NewWithT(t)
	c, fake, store := newHostRecordClient(t)
	store.Add(testHostname, testNetworkView, noDNSView, addr("10.0.0.6"))

	g.Expect(c.ReleaseAddress(t.Context(), testNetworkView, testHostname, addr("10.0.0.5"), logr.Discard())).To(Succeed())

	g.Expect(methods(fake.Requests())).To(Equal([]string{"GET record:host"}))
	g.Expect(store.Records()).To(HaveLen(1))
}

func TestReleaseAddressFailsIfMoreThanOneRecordHoldsTheAddress(t *testing.T) {
	g := NewWithT(t)
	c, fake, store := newHostRecordClient(t)
	store.Add(testHostname, testNetworkView, noDNSView, addr("10.0.0.5"))
	store.Add(testHostname, testNetworkView, noDNSView, addr("10.0.0.5"), addr("10.0.0.6"))

	err := c.ReleaseAddress(t.Context(), testNetworkView, testHostname, addr("10.0.0.5"), logr.Discard())

	g.Expect(err).To(MatchError(`multiple (2) host records with hostname "machine-1.example.com" in network view "my-view" hold address 10.0.0.5`))
	g.Expect(methods(fake.Requests())).To(Equal([]string{"GET record:host"}), "a person decides which record belongs to the claim")
}

func TestReleaseAddressAfterAParallelChange(t *testing.T) {
	tests := []struct {
		name    string
		change  func(store *wapifake.HostRecords, record wapifake.HostRecord)
		wantErr string
	}{
		{
			name: "the address is gone",
			change: func(store *wapifake.HostRecords, record wapifake.HostRecord) {
				store.Handle(wapifake.Request{Method: http.MethodPut, Path: record.Ref, Body: []byte(`{"ipv4addrs-": [{"ipv4addr": "10.0.0.5"}]}`)})
			},
		},
		{
			name: "the record is gone",
			change: func(store *wapifake.HostRecords, record wapifake.HostRecord) {
				store.Handle(wapifake.Request{Method: http.MethodDelete, Path: record.Ref})
			},
		},
		{
			name: "the address is the last one now",
			change: func(store *wapifake.HostRecords, record wapifake.HostRecord) {
				store.Handle(wapifake.Request{Method: http.MethodPut, Path: record.Ref, Body: []byte(`{"ipv4addrs-": [{"ipv4addr": "10.0.0.6"}]}`)})
			},
			wantErr: "A host record requires at least one IP address.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, fake, store := newHostRecordClient(t)
			record := store.Add(testHostname, testNetworkView, noDNSView, addr("10.0.0.5"), addr("10.0.0.6"))
			beforeWrites(fake, store, http.MethodPut, func(wapifake.Request) { tt.change(store, record) })

			err := c.ReleaseAddress(t.Context(), testNetworkView, testHostname, addr("10.0.0.5"), logr.Discard())

			g.Expect(methods(fake.Requests())).To(Equal([]string{"GET record:host", "PUT " + record.Ref, "GET record:host"}),
				"a rejected removal is checked by a new lookup, not by the error text")
			if tt.wantErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
			var reqErr RequestError
			g.Expect(errors.As(err, &reqErr)).To(BeTrue())
			g.Expect(reqErr.Operation).To(Equal("PUT record:host"))
			g.Expect(reqErr.Params).To(Equal(map[string]string{"name": testHostname, "ref": record.Ref}))
		})
	}
}

func TestReleaseAddressOfADeletedRecord(t *testing.T) {
	g := NewWithT(t)
	c, fake, store := newHostRecordClient(t)
	record := store.Add(testHostname, testNetworkView, noDNSView, addr("10.0.0.5"))
	beforeWrites(fake, store, http.MethodDelete, func(wapifake.Request) {
		store.Handle(wapifake.Request{Method: http.MethodDelete, Path: record.Ref})
	})

	g.Expect(c.ReleaseAddress(t.Context(), testNetworkView, testHostname, addr("10.0.0.5"), logr.Discard())).To(Succeed(),
		"a WAPI 404 on the reference means that the record is gone (T12)")
}

func TestReleaseAddressRejectsASuccessThatIsNotFromInfoblox(t *testing.T) {
	tests := []struct {
		name   string
		method string
		addrs  []netip.Addr
	}{
		{name: "delete of the record", method: http.MethodDelete, addrs: []netip.Addr{addr("10.0.0.5")}},
		{name: "removal of the address", method: http.MethodPut, addrs: []netip.Addr{addr("10.0.0.5"), addr("10.0.0.6")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, fake, store := newHostRecordClient(t)
			record := store.Add(testHostname, testNetworkView, noDNSView, tt.addrs...)
			fake.Handle(func(req wapifake.Request) wapifake.Response {
				if req.Method == tt.method {
					return wapifake.Response{Status: http.StatusOK, ContentType: "text/html", Body: "<html>maintenance</html>"}
				}
				return store.Handle(req)
			})

			err := c.ReleaseAddress(t.Context(), testNetworkView, testHostname, addr("10.0.0.5"), logr.Discard())

			g.Expect(err).To(MatchError(ContainSubstring(tt.method + " record:host")))
			g.Expect(err).To(MatchError(ContainSubstring("invalid response body (HTTP 200 OK)")))
			g.Expect(store.Records()).To(ConsistOf(record))
		})
	}
}

func TestReleaseAddressReportsErrors(t *testing.T) {
	tests := []struct {
		name          string
		networkView   string
		failMethod    string
		wantOperation string
		wantMethods   []string
	}{
		{name: "lookup in a missing network view", networkView: "missing-view", wantOperation: "GET record:host", wantMethods: []string{"GET record:host"}},
		{name: "delete fails", networkView: testNetworkView, failMethod: http.MethodDelete, wantOperation: "DELETE record:host"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, fake, store := newHostRecordClient(t)
			record := store.Add(testHostname, testNetworkView, noDNSView, addr("10.0.0.5"))
			fake.Handle(func(req wapifake.Request) wapifake.Response {
				if req.Method == tt.failMethod {
					return wapifake.Response{Status: http.StatusBadGateway, ContentType: "text/html", Body: "<html>bad gateway</html>"}
				}
				return store.Handle(req)
			})

			err := c.ReleaseAddress(t.Context(), tt.networkView, testHostname, addr("10.0.0.5"), logr.Discard())

			var reqErr RequestError
			g.Expect(errors.As(err, &reqErr)).To(BeTrue(), "expected a RequestError, got %v", err)
			g.Expect(reqErr.Operation).To(Equal(tt.wantOperation))
			g.Expect(store.Records()).To(ConsistOf(record))
			if tt.wantMethods != nil {
				g.Expect(methods(fake.Requests())).To(Equal(tt.wantMethods))
			}
		})
	}
}
