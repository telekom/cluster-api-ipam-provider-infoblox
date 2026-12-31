package wapifake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
)

const (
	hostRecordObject = "record:host"
	nextAvailableIP  = "func:nextavailableip:"
	// noDNSView is the view of a host record with DNS disabled (T5).
	noDNSView = "  "
)

// HostRecord is a host record of a HostRecords store.
type HostRecord struct {
	Ref             string
	Name            string
	View            string
	NetworkView     string
	ConfigureForDNS bool
	IPv4Addrs       []netip.Addr
	IPv6Addrs       []netip.Addr
}

// HostRecords is an in-memory store of host records. It answers requests on record:host and on host record
// references as WAPI 2.11.2 does in the tests of ibtests2.sh. Each write is atomic.
type HostRecords struct {
	mu           sync.Mutex
	networkViews []string
	records      []*HostRecord
	nextID       int
}

// NewHostRecords returns an empty store for the given network views.
func NewHostRecords(networkViews ...string) *HostRecords {
	return &HostRecords{networkViews: networkViews}
}

// Add adds a host record with the given addresses, without any check, and returns it.
func (s *HostRecords) Add(name, networkView, view string, addrs ...netip.Addr) HostRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	hr := s.newRecord(name, networkView, view)
	for _, addr := range addrs {
		hr.add(addr)
	}
	s.records = append(s.records, hr)
	return hr.clone()
}

// Records returns the host records in the order of their creation.
func (s *HostRecords) Records() []HostRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	records := make([]HostRecord, 0, len(s.records))
	for _, hr := range s.records {
		records = append(records, hr.clone())
	}
	return records
}

// Handle answers a request on record:host or on a host record reference. Other requests get an empty search result.
func (s *HostRecords) Handle(req Request) Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case req.Path == hostRecordObject && req.Method == http.MethodGet:
		return s.search(req)
	case req.Path == hostRecordObject && req.Method == http.MethodPost:
		return s.create(req)
	case strings.HasPrefix(req.Path, hostRecordObject+"/"):
		hr := s.byRef(req.Path)
		if hr == nil {
			return wapiError(http.StatusNotFound, "Client.Ibap.Data.NotFound", fmt.Sprintf("Reference %s not found", req.Path))
		}
		switch req.Method {
		case http.MethodGet:
			return s.object(http.StatusOK, req, hr)
		case http.MethodPut:
			return s.update(req, hr)
		case http.MethodDelete:
			s.records = slices.DeleteFunc(s.records, func(other *HostRecord) bool { return other == hr })
			return refResponse(http.StatusOK, hr.Ref)
		}
	}
	return JSON(http.StatusOK, "[]")
}

func (s *HostRecords) search(req Request) Response {
	networkView := req.Query.Get("network_view")
	if req.Query.Has("network_view") && !slices.Contains(s.networkViews, networkView) {
		return networkViewNotFound(networkView)
	}
	results := []map[string]any{}
	for _, hr := range s.records {
		if !matches(req.Query, "name", hr.Name) || !matches(req.Query, "network_view", hr.NetworkView) || !matches(req.Query, "view", hr.View) {
			continue
		}
		if !holdsSearched(req.Query, "ipv4addr", hr.IPv4Addrs) || !holdsSearched(req.Query, "ipv6addr", hr.IPv6Addrs) {
			continue
		}
		results = append(results, hr.toJSON())
	}
	data, _ := json.Marshal(results)
	return JSON(http.StatusOK, string(data))
}

func (s *HostRecords) create(req Request) Response {
	var body struct {
		Name            string           `json:"name"`
		NetworkView     string           `json:"network_view"`
		View            string           `json:"view"`
		ConfigureForDNS *bool            `json:"configure_for_dns"`
		IPv4Addrs       []map[string]any `json:"ipv4addrs"`
		IPv6Addrs       []map[string]any `json:"ipv6addrs"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return wapiError(http.StatusBadRequest, "Client.Ibap.Proto", err.Error())
	}
	if body.NetworkView == "" {
		body.NetworkView = "default"
	}
	if !slices.Contains(s.networkViews, body.NetworkView) {
		return networkViewNotFound(body.NetworkView)
	}
	view := noDNSView
	if body.ConfigureForDNS == nil || *body.ConfigureForDNS {
		view = body.View
		if view == "" {
			view = "default"
		}
		for _, other := range s.records {
			if other.Name == body.Name && other.View == view {
				return wapiError(http.StatusBadRequest, "Client.Ibap.Data.Conflict", fmt.Sprintf("The record '%s' already exists.", body.Name))
			}
		}
	}

	hr := s.newRecord(body.Name, body.NetworkView, view)
	for _, entry := range slices.Concat(body.IPv4Addrs, body.IPv6Addrs) {
		if resp, ok := s.addEntry(hr, entry); !ok {
			return resp
		}
	}
	if len(hr.IPv4Addrs)+len(hr.IPv6Addrs) == 0 {
		return lastAddress()
	}
	s.records = append(s.records, hr)
	return s.object(http.StatusCreated, req, hr)
}

func (s *HostRecords) update(req Request, hr *HostRecord) Response {
	var body map[string][]map[string]any
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return wapiError(http.StatusBadRequest, "Client.Ibap.Proto", err.Error())
	}
	// A failed update leaves the record unchanged.
	updated := hr.clone()
	for field, entries := range body {
		switch field {
		case "ipv4addrs", "ipv6addrs":
			if field == "ipv4addrs" {
				updated.IPv4Addrs = nil
			} else {
				updated.IPv6Addrs = nil
			}
			for _, entry := range entries {
				if resp, ok := s.addEntry(&updated, entry); !ok {
					return resp
				}
			}
		case "ipv4addrs+", "ipv6addrs+":
			for _, entry := range entries {
				if resp, ok := s.addEntry(&updated, entry); !ok {
					return resp
				}
			}
		case "ipv4addrs-", "ipv6addrs-":
			for _, entry := range entries {
				value := entryValue(entry)
				addr, err := netip.ParseAddr(value)
				if err != nil || !updated.remove(addr) {
					return wapiError(http.StatusBadRequest, "Client.Ibap.Proto",
						fmt.Sprintf("Cannot find %s in %s", value, strings.TrimSuffix(field, "-")))
				}
			}
		default:
			return wapiError(http.StatusBadRequest, "Client.Ibap.Proto", "Unknown argument/field: '"+field+"'")
		}
	}
	if len(updated.IPv4Addrs)+len(updated.IPv6Addrs) == 0 {
		return lastAddress()
	}
	*hr = updated
	return s.object(http.StatusOK, req, hr)
}

// addEntry adds an address or the next available address of a network to the host record.
func (s *HostRecords) addEntry(hr *HostRecord, entry map[string]any) (Response, bool) {
	value := entryValue(entry)
	if function, ok := strings.CutPrefix(value, nextAvailableIP); ok {
		cidr, networkView, _ := strings.Cut(function, ",")
		subnet, err := netip.ParsePrefix(cidr)
		if err != nil {
			return wapiError(http.StatusBadRequest, "Client.Ibap.Proto", err.Error()), false
		}
		addr, ok := s.nextAvailable(subnet, networkView, hr)
		if !ok {
			return wapiError(http.StatusBadRequest, "Client.Ibap.Data.Conflict", "Cannot find 1 available IP address(es) in this network."), false
		}
		hr.add(addr)
		return Response{}, true
	}
	addr, err := netip.ParseAddr(value)
	if err != nil {
		return wapiError(http.StatusBadRequest, "Client.Ibap.Proto", err.Error()), false
	}
	if slices.Contains(slices.Concat(hr.IPv4Addrs, hr.IPv6Addrs), addr) {
		return wapiError(http.StatusBadRequest, "Client.Ibap.Proto", fmt.Sprintf("%s already exists in the host record", addr)), false
	}
	hr.add(addr)
	return Response{}, true
}

// nextAvailable returns the lowest address of the subnet that no host record of the network view holds. It skips the
// network address, and the broadcast address of an IPv4 subnet.
func (s *HostRecords) nextAvailable(subnet netip.Prefix, networkView string, pending *HostRecord) (netip.Addr, bool) {
	subnet = subnet.Masked()
	for addr := subnet.Addr().Next(); subnet.Contains(addr); addr = addr.Next() {
		if addr.Is4() && !subnet.Contains(addr.Next()) {
			break
		}
		if !s.used(addr, networkView, pending) {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

func (s *HostRecords) used(addr netip.Addr, networkView string, pending *HostRecord) bool {
	if slices.Contains(slices.Concat(pending.IPv4Addrs, pending.IPv6Addrs), addr) {
		return true
	}
	for _, hr := range s.records {
		if hr.NetworkView == networkView && hr.Ref != pending.Ref && slices.Contains(slices.Concat(hr.IPv4Addrs, hr.IPv6Addrs), addr) {
			return true
		}
	}
	return false
}

func (s *HostRecords) newRecord(name, networkView, view string) *HostRecord {
	s.nextID++
	return &HostRecord{
		Ref:             fmt.Sprintf("record:host/ZG5zLmhvc3Q%d:%s/%s", s.nextID, name, url.PathEscape(view)),
		Name:            name,
		View:            view,
		NetworkView:     networkView,
		ConfigureForDNS: view != noDNSView,
	}
}

func (s *HostRecords) byRef(ref string) *HostRecord {
	for _, hr := range s.records {
		if hr.Ref == ref {
			return hr
		}
	}
	return nil
}

// object answers a write with the object if the request asks for return fields, and with the reference otherwise.
func (s *HostRecords) object(status int, req Request, hr *HostRecord) Response {
	if !req.Query.Has("_return_fields") && req.Method != http.MethodGet {
		return refResponse(status, hr.Ref)
	}
	data, _ := json.Marshal(hr.toJSON())
	return JSON(status, string(data))
}

func (hr *HostRecord) add(addr netip.Addr) {
	if addr.Is4() {
		hr.IPv4Addrs = append(hr.IPv4Addrs, addr)
	} else {
		hr.IPv6Addrs = append(hr.IPv6Addrs, addr)
	}
}

func (hr *HostRecord) remove(addr netip.Addr) bool {
	addrs := &hr.IPv4Addrs
	if addr.Is6() {
		addrs = &hr.IPv6Addrs
	}
	i := slices.Index(*addrs, addr)
	if i < 0 {
		return false
	}
	*addrs = slices.Delete(*addrs, i, i+1)
	return true
}

func (hr *HostRecord) clone() HostRecord {
	c := *hr
	c.IPv4Addrs = slices.Clone(hr.IPv4Addrs)
	c.IPv6Addrs = slices.Clone(hr.IPv6Addrs)
	return c
}

func (hr *HostRecord) toJSON() map[string]any {
	ipv4addrs := []map[string]any{}
	for _, addr := range hr.IPv4Addrs {
		ipv4addrs = append(ipv4addrs, map[string]any{"ipv4addr": addr.String(), "host": hr.Name, "configure_for_dhcp": false})
	}
	ipv6addrs := []map[string]any{}
	for _, addr := range hr.IPv6Addrs {
		ipv6addrs = append(ipv6addrs, map[string]any{"ipv6addr": addr.String(), "host": hr.Name, "configure_for_dhcp": false})
	}
	return map[string]any{
		"_ref":              hr.Ref,
		"name":              hr.Name,
		"view":              hr.View,
		"network_view":      hr.NetworkView,
		"configure_for_dns": hr.ConfigureForDNS,
		"ipv4addrs":         ipv4addrs,
		"ipv6addrs":         ipv6addrs,
	}
}

func matches(query url.Values, key, value string) bool {
	return !query.Has(key) || query.Get(key) == value
}

// holdsSearched reports whether the addresses hold the address that the query searches with key, if it searches one.
func holdsSearched(query url.Values, key string, addrs []netip.Addr) bool {
	if !query.Has(key) {
		return true
	}
	addr, err := netip.ParseAddr(query.Get(key))
	return err == nil && slices.Contains(addrs, addr)
}

func entryValue(entry map[string]any) string {
	for _, key := range []string{"ipv4addr", "ipv6addr"} {
		if value, ok := entry[key].(string); ok {
			return value
		}
	}
	return ""
}

func wapiError(status int, code, text string) Response {
	data, _ := json.Marshal(map[string]string{"Error": "AdmConError: " + text, "code": code, "text": text})
	return JSON(status, string(data))
}

func networkViewNotFound(name string) Response {
	return wapiError(http.StatusNotFound, "Client.Ibap.Data.NotFound", fmt.Sprintf("Network View %s not found", name))
}

func lastAddress() Response {
	return wapiError(http.StatusBadRequest, "Client.Ibap.Data.Conflict", "A host record requires at least one IP address.")
}

func refResponse(status int, ref string) Response {
	data, _ := json.Marshal(ref)
	return JSON(status, string(data))
}
