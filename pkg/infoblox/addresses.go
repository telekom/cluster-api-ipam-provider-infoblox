package infoblox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"

	"github.com/go-logr/logr"
)

// hostRecordReturnFields are the fields of hostRecord.
const hostRecordReturnFields = wapiFieldName + "," + wapiFieldView + "," + wapiFieldNetworkView + "," +
	wapiFieldConfigureForDNS + "," + wapiFieldIPv4Addrs + "," + wapiFieldIPv6Addrs

// Known limitations:
// - Hostname must be a FQDN if DNSZone is configured because in that case we enable DNS for the host record, so Infoblox will return an error if the hostname is not a FQDN.

// hostRecord is a WAPI record:host.
type hostRecord struct {
	Ref             string           `json:"_ref"`
	Name            string           `json:"name"`
	View            string           `json:"view"`
	NetworkView     string           `json:"network_view"`
	ConfigureForDNS bool             `json:"configure_for_dns"`
	IPv4Addrs       []hostRecordAddr `json:"ipv4addrs"`
	IPv6Addrs       []hostRecordAddr `json:"ipv6addrs"`
}

// hostRecordAddr is an entry of the address lists of a host record.
type hostRecordAddr struct {
	IPv4Addr string `json:"ipv4addr,omitempty"`
	IPv6Addr string `json:"ipv6addr,omitempty"`
}

// addresses returns the valid addresses of the host record.
func (hr *hostRecord) addresses() []netip.Addr {
	var addrs []netip.Addr
	for _, entry := range slices.Concat(hr.IPv4Addrs, hr.IPv6Addrs) {
		if addr, err := netip.ParseAddr(entry.IPv4Addr + entry.IPv6Addr); err == nil {
			addrs = append(addrs, addr)
		}
	}
	return addrs
}

// addressIn returns the first address of the host record in the subnet.
func (hr *hostRecord) addressIn(subnet netip.Prefix) (netip.Addr, bool) {
	for _, addr := range hr.addresses() {
		if subnet.Contains(addr) {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

// holds reports whether the host record holds the address. Parsed addresses compare equal in each IPv6 spelling.
func (hr *hostRecord) holds(addr netip.Addr) bool {
	return slices.Contains(hr.addresses(), addr)
}

// IsAddressAssigned reports whether a host record of the given hostname holds the given address. Several records can
// hold it, each of them keeps it reserved.
func (c *client) IsAddressAssigned(ctx context.Context, networkView, hostname string, addr netip.Addr) (bool, error) {
	records, err := c.findHostRecords(ctx, addressQuery(networkView, hostname, addr))
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(records, func(hr hostRecord) bool { return hr.holds(addr) }), nil
}

// GetOrAllocateAddress returns the IP address of the given hostname in the given subnet.
//
// If the hostname does not have an IP address in the subnet, it adds the next available one to its host record, or
// creates the host record with it. Each request is sent once: after an unclear result, the next call finds the address.
func (c *client) GetOrAllocateAddress(ctx context.Context, networkView, dnsView string, subnet netip.Prefix, hostname, dnsZone string, logger logr.Logger) (netip.Addr, error) {
	query := url.Values{wapiFieldName: {hostname}, wapiFieldNetworkView: {networkView}}
	// Only a record with DNS enabled is in a DNS view. In another DNS view, the same name is a different record.
	if dnsZone != "" {
		query.Set(wapiFieldView, dnsView)
	}
	records, err := c.findHostRecords(ctx, query)
	if err != nil {
		return netip.Addr{}, err
	}
	if len(records) > 1 {
		return netip.Addr{}, fmt.Errorf("multiple (%d) host records found for hostname %q in network view %q",
			len(records), hostname, networkView)
	}

	addrListName, addrsToAdd := addressList(
		subnet.Addr().Is6(), fmt.Sprintf(wapiNextAvailableIPFormat, subnet, networkView))
	returnFields := url.Values{wapiArgReturnFields: {hostRecordReturnFields}}
	var record hostRecord
	if len(records) == 0 {
		body := map[string]any{
			wapiFieldName:            hostname,
			wapiFieldNetworkView:     networkView,
			wapiFieldConfigureForDNS: dnsZone != "",
			addrListName:             addrsToAdd,
		}
		if dnsZone != "" {
			body[wapiFieldView] = dnsView
		}
		logger.Info("Creating Infoblox host record")
		err := c.request(ctx, http.MethodPost, wapiObjectHostRecord, returnFields, body, &record)
		if err != nil {
			return netip.Addr{}, fmt.Errorf("failed to create Infoblox host record: %w",
				c.requestError(err, http.MethodPost, wapiObjectHostRecord, query))
		}
	} else {
		if addr, ok := records[0].addressIn(subnet); ok {
			return addr, nil
		}
		ref := records[0].Ref
		addAddrBody := map[string]any{
			addrListName + wapiListAdd: addrsToAdd,
		}
		logger.Info("Adding an address to Infoblox host record", "ref", ref)
		err := c.request(ctx, http.MethodPut, ref, returnFields, addAddrBody, &record)
		if err != nil {
			return netip.Addr{}, fmt.Errorf("failed to add an address to Infoblox host record: %w",
				c.requestError(err, http.MethodPut, wapiObjectHostRecord, url.Values{wapiFieldName: {hostname}, "ref": {ref}}))
		}
	}

	addr, ok := record.addressIn(subnet)
	if !ok {
		return netip.Addr{}, errors.New("failed to allocate IP address: Infoblox host record does not contain a matching IP address")
	}
	return addr, nil
}

// ReleaseAddress removes the given address from the host record of the given hostname, and deletes the record with
// its last address. An address that no host record holds is released.
func (c *client) ReleaseAddress(ctx context.Context, networkView, hostname string, addr netip.Addr, logger logr.Logger) error {
	record, err := c.findHostRecordWith(ctx, networkView, hostname, addr)
	if err != nil || record == nil {
		return err
	}
	params := url.Values{wapiFieldName: {hostname}, "ref": {record.Ref}}
	// Infoblox answers both writes with the reference. Another body, e.g. of a proxy, is no proof of the release.
	var releasedRef string

	if len(record.IPv4Addrs)+len(record.IPv6Addrs) == 1 {
		logger.Info("Deleting Infoblox host record", "ref", record.Ref)
		err := c.request(ctx, http.MethodDelete, record.Ref, nil, nil, &releasedRef)
		// A reference to a deleted object gives a WAPI "not found".
		if err != nil && !IsNotFoundError(err) {
			return fmt.Errorf("failed to delete Infoblox host record: %w", c.requestError(err, http.MethodDelete, wapiObjectHostRecord, params))
		}
		return nil
	}

	addrListName, addrsToDelete := addressList(addr.Is6(), addr.String())
	removeAddrBody := map[string]any{
		addrListName + wapiListRemove: addrsToDelete,
	}
	logger.Info("Removing the address from Infoblox host record", "ref", record.Ref)
	err = c.request(ctx, http.MethodPut, record.Ref, nil, removeAddrBody, &releasedRef)
	if err == nil {
		return nil
	}
	// The record changed since the lookup: the address or the record is gone, or the address is its last one now.
	if current, lookupErr := c.findHostRecordWith(ctx, networkView, hostname, addr); lookupErr == nil && current == nil {
		return nil
	}
	return fmt.Errorf("failed to remove the address from Infoblox host record: %w", c.requestError(err, http.MethodPut, wapiObjectHostRecord, params))
}

// addressList returns the name of the address list of a host record and a list with one entry of the given address or
// function, for IPv4 or for IPv6.
func addressList(is6 bool, value string) (string, []hostRecordAddr) {
	if is6 {
		return wapiFieldIPv6Addrs, []hostRecordAddr{{IPv6Addr: value}}
	}
	return wapiFieldIPv4Addrs, []hostRecordAddr{{IPv4Addr: value}}
}

// addressQuery returns the search arguments for the host records of the hostname that hold the address.
func addressQuery(networkView, hostname string, addr netip.Addr) url.Values {
	key := wapiFieldIPv4Addr
	if addr.Is6() {
		key = wapiFieldIPv6Addr
	}
	return url.Values{wapiFieldName: {hostname}, wapiFieldNetworkView: {networkView}, key: {addr.String()}}
}

// findHostRecords searches host records. Only an empty result means that none exists: Infoblox also answers a search
// in a network view that does not exist with a WAPI "not found".
func (c *client) findHostRecords(ctx context.Context, query url.Values) ([]hostRecord, error) {
	query.Set(wapiArgReturnFields, hostRecordReturnFields)
	var records []hostRecord
	if err := c.request(ctx, http.MethodGet, wapiObjectHostRecord, query, nil, &records); err != nil {
		return nil, fmt.Errorf("failed to get Infoblox host record: %w", c.requestError(err, http.MethodGet, wapiObjectHostRecord, query))
	}
	return records, nil
}

// findHostRecordWith returns the host record of the hostname that holds the address, or nil if none holds it.
// It fails if more than one host record holds it: changing one of them could release an address that another claim uses.
func (c *client) findHostRecordWith(ctx context.Context, networkView, hostname string, addr netip.Addr) (*hostRecord, error) {
	records, err := c.findHostRecords(ctx, addressQuery(networkView, hostname, addr))
	if err != nil {
		return nil, err
	}
	records = slices.DeleteFunc(records, func(hr hostRecord) bool { return !hr.holds(addr) })
	switch len(records) {
	case 0:
		return nil, nil
	case 1:
		return &records[0], nil
	default:
		return nil, fmt.Errorf("multiple (%d) host records with hostname %q in network view %q hold address %s",
			len(records), hostname, networkView, addr)
	}
}
