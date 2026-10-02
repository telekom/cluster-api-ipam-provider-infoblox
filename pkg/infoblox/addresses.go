package infoblox

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/go-logr/logr"
	ibclient "github.com/infobloxopen/infoblox-go-client/v2"
	"k8s.io/utils/ptr"
)

// hostRecordReturnFields is a subset of host record return fields we need when fetching host record objects from infoblox.
var hostRecordReturnFields = []string{"ipv4addrs", "ipv6addrs", "name", "view", "zone", "network_view", "configure_for_dns"}

// Known limitations:
// - Hostname must be a FQDN if DNSZone is configured because in that case we enable DNS for the host record, so Infoblox will return an error if the hostname is not a FQDN.

// getOrNewHostRecord returns the host record with the given hostname in the given view, or creates a new host record if no host record with the given hostname exists.
func (c *client) getOrNewHostRecord(networkView, dnsView, dnsZone, hostname string) (*ibclient.HostRecord, error) {
	params := map[string]string{
		"name":           hostname,
		"_return_fields": strings.Join(hostRecordReturnFields, ","),
	}
	if networkView != "" {
		params["network_view"] = networkView
	}

	var records []ibclient.HostRecord
	err := c.connector.GetObject(ibclient.NewEmptyHostRecord(), "", ibclient.NewQueryParams(false, params), &records)
	if err != nil && !IsNotFoundError(err) {
		return nil, c.wrapAsRequestError(err, "GetHostRecord", map[string]string{"name": hostname, "network_view": networkView})
	}
	switch {
	case len(records) == 0:
		hostRecord := ibclient.NewEmptyHostRecord()
		hostRecord.Name = ptr.To(hostname)
		hostRecord.NetworkView = networkView
		hostRecord.EnableDns = ptr.To(false)
		if dnsZone != "" {
			hostRecord.EnableDns = ptr.To(true)
			hostRecord.View = toDNSView(dnsView)
		}
		return hostRecord, nil
	case len(records) == 1:
		return &records[0], nil
	default:
		return nil, fmt.Errorf(
			"multiple (%d) host records found for hostname %q in network view %q",
			len(records), hostname, networkView)
	}
}

// createOrUpdateHostRecord creates or updates a host record and then fetches the updated record.
func (c *client) createOrUpdateHostRecord(hr *ibclient.HostRecord, logger logr.Logger) error {
	ref := ""
	var err error
	operation := "UpdateHostRecord"
	if hr.Ref == "" {
		operation = "CreateHostRecord"
		logger.Info("Creating Infoblox host record", "hostname", *hr.Name)
		ref, err = c.connector.CreateObject(hr)
	} else {
		prepareHostRecordForUpdate(hr)
		logger.Info("Updating Infoblox host record", "hostname", *hr.Name)
		ref, err = c.connector.UpdateObject(hr, hr.Ref)
	}

	if err != nil {
		return c.wrapAsRequestError(err, operation, map[string]string{"name": *hr.Name, "ref": hr.Ref})
	}

	logger.Info("Fetching Infoblox host record", "hostname", *hr.Name)
	params := map[string]string{
		"_return_fields": strings.Join(hostRecordReturnFields, ","),
	}
	if err := c.connector.GetObject(hr, ref, ibclient.NewQueryParams(false, params), hr); err != nil {
		return c.wrapAsRequestError(err, "GetHostRecordByRef", map[string]string{"name": *hr.Name, "ref": ref})
	}
	return nil
}

// getAllocatedHostRecordAddrInSubnet returns the first IP address in a host record that is in the given subnet.
func getAllocatedHostRecordAddrInSubnet(hr *ibclient.HostRecord, subnet netip.Prefix) netip.Addr {
	if subnet.Addr().Is4() {
		for _, ip := range hr.Ipv4Addrs {
			if ip.Ipv4Addr != nil {
				nip, err := netip.ParseAddr(*ip.Ipv4Addr)
				if err != nil {
					// As a working IPAM system, Infoblox should only return valid IP addresses. But just in case it doesn't, we just skip the address.
					continue
				}
				if subnet.Contains(nip) {
					return nip
				}
			}
		}
	} else {
		for _, ip := range hr.Ipv6Addrs {
			if ip.Ipv6Addr != nil {
				nip, err := netip.ParseAddr(*ip.Ipv6Addr)
				if err != nil {
					// As a working IPAM system, Infoblox should only return valid IP addresses. But just in case it doesn't, we just skip the address.
					continue
				}
				if subnet.Contains(nip) {
					return nip
				}
			}
		}
	}
	return netip.Addr{}
}

// GetOrAllocateAddress returns the IP address of the given hostname in the given subnet.
//
// If the hostname does not have an IP address in the subnet, it will allocate one.
func (c *client) GetOrAllocateAddress(_ context.Context, networkView, dnsView string, subnet netip.Prefix, hostname, dnsZone string, logger logr.Logger) (netip.Addr, error) {
	hr, err := c.getOrNewHostRecord(networkView, dnsView, dnsZone, hostname)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("failed to get or create Infoblox host record: %w", err)
	}

	allocatedAddr := getAllocatedHostRecordAddrInSubnet(hr, subnet)
	if allocatedAddr.IsValid() {
		return allocatedAddr, nil
	}

	if subnet.Addr().Is4() {
		ipr := ibclient.NewHostRecordIpv4Addr(nextAvailableIBFunc(subnet, networkView), "", false, "")
		hr.Ipv4Addrs = append(hr.Ipv4Addrs, *ipr)
	} else {
		ipr := ibclient.NewHostRecordIpv6Addr(nextAvailableIBFunc(subnet, networkView), "", false, "")
		hr.Ipv6Addrs = append(hr.Ipv6Addrs, *ipr)
	}

	if err := c.createOrUpdateHostRecord(hr, logger); err != nil {
		return netip.Addr{}, fmt.Errorf("failed to create or update Infoblox host record: %w", err)
	}

	allocatedAddr = getAllocatedHostRecordAddrInSubnet(hr, subnet)
	if !allocatedAddr.IsValid() {
		return netip.Addr{}, errors.New("failed to allocate IP address: Infoblox host record does not contain a matching IP address")
	}
	return allocatedAddr, nil
}

func nextAvailableIBFunc(subnet netip.Prefix, view string) string {
	return fmt.Sprintf("func:nextavailableip:%s,%s", subnet.String(), view)
}

// IsAddressAssigned reports whether the host record of the given hostname holds the given address.
func (c *client) IsAddressAssigned(_ context.Context, networkView, hostname string, addr netip.Addr) (bool, error) {
	hr, err := c.getOrNewHostRecord(networkView, "", "", hostname)
	if err != nil {
		return false, fmt.Errorf("failed to get Infoblox host record: %w", err)
	}

	assigned := make([]*string, 0, len(hr.Ipv4Addrs)+len(hr.Ipv6Addrs))
	for _, ip := range hr.Ipv4Addrs {
		assigned = append(assigned, ip.Ipv4Addr)
	}
	for _, ip := range hr.Ipv6Addrs {
		assigned = append(assigned, ip.Ipv6Addr)
	}
	for _, ip := range assigned {
		if ip == nil {
			continue
		}
		// Compared parsed, as IPv6 addresses have several valid spellings.
		if nip, err := netip.ParseAddr(*ip); err == nil && nip == addr {
			return true, nil
		}
	}
	return false, nil
}

// ReleaseAddress releases the IP address of the given hostname in the given subnet.
func (c *client) ReleaseAddress(_ context.Context, networkView, dnsView string, subnet netip.Prefix, hostname string, logger logr.Logger) error {
	hr, err := c.getOrNewHostRecord(networkView, dnsView, "", hostname)
	if err != nil {
		return fmt.Errorf("failed to get Infoblox host record: %w", err)
	}

	removed := false
	if subnet.Addr().Is4() {
		for i, ip := range hr.Ipv4Addrs {
			if ip.Ipv4Addr != nil {
				nip, err := netip.ParseAddr(*ip.Ipv4Addr)
				if err != nil {
					continue
				}
				if subnet.Contains(nip) {
					hr.Ipv4Addrs = append(hr.Ipv4Addrs[:i], hr.Ipv4Addrs[i+1:]...)
					removed = true
					break
				}
			}
		}
	} else {
		for i, ip := range hr.Ipv6Addrs {
			if ip.Ipv6Addr != nil {
				nip, err := netip.ParseAddr(*ip.Ipv6Addr)
				if err != nil {
					continue
				}
				if subnet.Contains(nip) {
					hr.Ipv6Addrs = append(hr.Ipv6Addrs[:i], hr.Ipv6Addrs[i+1:]...)
					removed = true
					break
				}
			}
		}
	}

	if !removed {
		// The address is not in the host record, so we don't need to do anything.
		return nil
	}

	if len(hr.Ipv4Addrs) == 0 && len(hr.Ipv6Addrs) == 0 {
		logger.Info("Deleting Infoblox host record", "hostname", hostname)
		if _, err := c.connector.DeleteObject(hr.Ref); err != nil {
			return fmt.Errorf("failed to delete Infoblox host record: %w",
				c.wrapAsRequestError(err, "DeleteHostRecord", map[string]string{"name": hostname, "ref": hr.Ref}))
		}
		return nil
	}
	prepareHostRecordForUpdate(hr)
	logger.Info("Updating Infoblox host record", "hostname", hostname)
	if _, err = c.connector.UpdateObject(hr, hr.Ref); err != nil {
		return fmt.Errorf("failed to update Infoblox host record: %w",
			c.wrapAsRequestError(err, "UpdateHostRecord", map[string]string{"name": hostname, "ref": hr.Ref}))
	}
	return nil
}

func toDNSView(dnsView string) *string {
	if dnsView == "" {
		return nil
	}
	return &dnsView
}

func prepareHostRecordForUpdate(hr *ibclient.HostRecord) {
	// We clear zone, network view and view because Infoblox will return an error if we try to "update" them.
	hr.Zone = ""
	hr.NetworkView = ""
	hr.View = nil
	// ipv4addrs and ipv6addrs are nil after fetching the host record, but the api requires them to be empty arrays.
	if hr.Ipv4Addrs == nil {
		hr.Ipv4Addrs = []ibclient.HostRecordIpv4Addr{}
	}
	if hr.Ipv6Addrs == nil {
		hr.Ipv6Addrs = []ibclient.HostRecordIpv6Addr{}
	}
	// clear Host field for all addresses
	for i := range hr.Ipv4Addrs {
		hr.Ipv4Addrs[i].Host = ""
	}
	for i := range hr.Ipv6Addrs {
		hr.Ipv6Addrs[i].Host = ""
	}
}
