//go:build integration

package infoblox_test

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"github.com/telekom/cluster-api-ipam-provider-infoblox/pkg/infoblox"
)

var errNotFound = errors.New("not found")

// wapiClient talks to the instance directly, so the fixtures do not depend on the client under test.
type wapiClient struct {
	httpClient *http.Client
	baseURL    string
	username   string
	password   string
}

// ibNetwork is a WAPI network or network container.
type ibNetwork struct {
	Ref  string       `json:"_ref"`
	CIDR netip.Prefix `json:"network"`
}

// ibHostRecord is a WAPI host record.
type ibHostRecord struct {
	Ref       string `json:"_ref"`
	IPv4Addrs []struct {
		Addr netip.Addr `json:"ipv4addr"`
	} `json:"ipv4addrs"`
	IPv6Addrs []struct {
		Addr netip.Addr `json:"ipv6addr"`
	} `json:"ipv6addrs"`
}

func newWapiClient(config infoblox.Config) (*wapiClient, error) {
	tlsConfig := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: config.DisableTLSVerification, //nolint:gosec // set by the user for a test instance
	}
	if config.ClientCert != nil && config.ClientKey != nil {
		cert, err := tls.X509KeyPair(config.ClientCert, config.ClientKey)
		if err != nil {
			return nil, err
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
		tlsConfig.Renegotiation = tls.RenegotiateOnceAsClient
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	return &wapiClient{
		httpClient: &http.Client{Transport: transport, Timeout: time.Minute},
		baseURL:    fmt.Sprintf("https://%s/wapi/v%s/", net.JoinHostPort(config.Host, config.Port), config.Version),
		username:   config.Username,
		password:   config.Password,
	}, nil
}

// request sends a WAPI request and decodes the response into result, unless result is nil.
func (w *wapiClient) request(method, path string, query url.Values, body, result any) error {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, w.baseURL+path+"?"+query.Encode(), bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if w.username != "" {
		req.SetBasicAuth(w.username, w.password)
	}
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
	case http.StatusNotFound:
		return fmt.Errorf("%s %s: %w: %s", method, path, errNotFound, data)
	default:
		return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, data)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(data, result)
}

func (w *wapiClient) deleteObject(ref string) error {
	return w.request(http.MethodDelete, ref, nil, nil, nil)
}

func (w *wapiClient) createNetworkView(name string) (ref string, err error) {
	err = w.request(http.MethodPost, "networkview", nil, map[string]any{"name": name}, &ref)
	return ref, err
}

func networkContainerType(cidr netip.Prefix) string {
	if cidr.Addr().Is6() {
		return "ipv6networkcontainer"
	}
	return "networkcontainer"
}

func (w *wapiClient) findNetworkContainer(networkView string, cidr netip.Prefix) (*ibNetwork, error) {
	var found []ibNetwork
	query := url.Values{"network": {cidr.String()}, "network_view": {networkView}, "_return_fields": {"network"}}
	if err := w.request(http.MethodGet, networkContainerType(cidr), query, nil, &found); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("network container %s: %w", cidr, errNotFound)
	}
	return &found[0], nil
}

func (w *wapiClient) createNetworkContainer(networkView string, cidr netip.Prefix) (*ibNetwork, error) {
	created := &ibNetwork{}
	body := map[string]any{"network": cidr.String(), "network_view": networkView}
	err := w.request(http.MethodPost, networkContainerType(cidr), url.Values{"_return_fields": {"network"}}, body, created)
	return created, err
}

// allocateNetwork creates the next available network with the given prefix length in a network container.
func (w *wapiClient) allocateNetwork(networkView string, container netip.Prefix, prefixLen int) (*ibNetwork, error) {
	objectType := "network"
	if container.Addr().Is6() {
		objectType = "ipv6network"
	}
	created := &ibNetwork{}
	body := map[string]any{
		"network":      fmt.Sprintf("func:nextavailablenetwork:%s,%s,%d", container, networkView, prefixLen),
		"network_view": networkView,
	}
	err := w.request(http.MethodPost, objectType, url.Values{"_return_fields": {"network"}}, body, created)
	return created, err
}

// createHostRecord creates a host record with DNS enabled and the next available address in each subnet.
func (w *wapiClient) createHostRecord(networkView, dnsView, hostname string, subnets ...netip.Prefix) (*ibHostRecord, error) {
	body := map[string]any{"name": hostname, "network_view": networkView, "view": dnsView, "configure_for_dns": true}
	var ipv4Addrs, ipv6Addrs []map[string]string
	for _, subnet := range subnets {
		next := fmt.Sprintf("func:nextavailableip:%s,%s", subnet, networkView)
		if subnet.Addr().Is4() {
			ipv4Addrs = append(ipv4Addrs, map[string]string{"ipv4addr": next})
		} else {
			ipv6Addrs = append(ipv6Addrs, map[string]string{"ipv6addr": next})
		}
	}
	if ipv4Addrs != nil {
		body["ipv4addrs"] = ipv4Addrs
	}
	if ipv6Addrs != nil {
		body["ipv6addrs"] = ipv6Addrs
	}
	created := &ibHostRecord{}
	err := w.request(http.MethodPost, "record:host", url.Values{"_return_fields": {"ipv4addrs,ipv6addrs"}}, body, created)
	return created, err
}

func (w *wapiClient) getHostRecord(ref string) (*ibHostRecord, error) {
	hr := &ibHostRecord{}
	err := w.request(http.MethodGet, ref, url.Values{"_return_fields": {"ipv4addrs,ipv6addrs"}}, nil, hr)
	return hr, err
}

func (w *wapiClient) findHostRecords(hostname string) ([]ibHostRecord, error) {
	var found []ibHostRecord
	query := url.Values{"name": {hostname}, "_return_fields": {"ipv4addrs,ipv6addrs"}}
	err := w.request(http.MethodGet, "record:host", query, nil, &found)
	return found, err
}
