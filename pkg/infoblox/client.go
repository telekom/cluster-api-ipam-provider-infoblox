// Package infoblox is the Infoblox WAPI client of the operator. It is not a library, and its API is not stable.
package infoblox

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	ibclient "github.com/infobloxopen/infoblox-go-client/v2"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/version"
)

//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

//go:generate go run go.uber.org/mock/mockgen -destination=ibmock/client.go -package=ibmock . Client
//go:generate go run go.uber.org/mock/mockgen -destination=ibclientmock/connector.go -package=ibclientmock -mock_names=IBConnector=MockConnector github.com/infobloxopen/infoblox-go-client/v2 IBConnector

const (
	secretKeyUsername   = "username"
	secretKeyPassowrd   = "password"
	secretKeyClientCert = "clientCert"
	secretKeyClientKey  = "clientKey"

	// requestTimeoutSeconds is in seconds because ibclient multiplies it by time.Second itself.
	requestTimeoutSeconds = 30
)

// Client is a wrapper around the infoblox client that can allocate and release addresses indempotently.
type Client interface {
	// GetOrAllocateAddress allocates an address for a given hostname if none exists, and returns the new or existing address.
	GetOrAllocateAddress(ctx context.Context, networkView, dnsView string, subnet netip.Prefix, hostname, zone string, logger logr.Logger) (netip.Addr, error)
	// IsAddressAssigned reports whether the host record of a given hostname holds the given address. It never allocates.
	IsAddressAssigned(ctx context.Context, networkView, hostname string, addr netip.Addr) (bool, error)
	// ReleaseAddress releases an address for a given hostname.
	ReleaseAddress(ctx context.Context, networkView, dnsView string, subnet netip.Prefix, hostname string, logger logr.Logger) error
	// CheckNetworkViewExists checks if Infoblox network view exists
	CheckNetworkViewExists(ctx context.Context, view string) (bool, error)
	// CheckDNSViewExists checks if Infoblox DNS view exists
	CheckDNSViewExists(ctx context.Context, view string) (bool, error)
	// CheckNetworkExists checks if Infoblox network exists
	CheckNetworkExists(ctx context.Context, view string, subnet netip.Prefix) (bool, error)
	// CheckConnection checks that Infoblox answers a WAPI request with the configured host, version and credentials.
	CheckConnection(ctx context.Context) error
	GetHostConfig() *HostConfig
}

type client struct {
	// connector sends the host record requests until they move to the own request path.
	connector  ibclient.IBConnector
	httpClient *http.Client
	hc         HostConfig
	username   string
	password   string
}

var _ Client = &client{}

// AuthConfig contains authentication parameters to use for authenticating against the API.
type AuthConfig struct {
	Username   string
	Password   string
	ClientCert []byte
	ClientKey  []byte
}

// HostConfig contains host configuration patameters.
type HostConfig struct {
	Host                   string
	Port                   string
	Version                string
	DisableTLSVerification bool
	CustomCAPath           string
	DefaultNetworkView     string
	DefaultDNSView         string
}

// Config is a wrapper config structures.
type Config struct {
	HostConfig
	AuthConfig
}

// AuthConfigFromSecretData creates a AuthConfig from the contents of a secret.
// The secret must contain either username/password or clientCert/clientKey values. The former is used if both are present.
func AuthConfigFromSecretData(data map[string][]byte) (AuthConfig, error) {
	config := AuthConfig{
		Username:   string(data[secretKeyUsername]),
		Password:   string(data[secretKeyPassowrd]),
		ClientCert: data[secretKeyClientCert],
		ClientKey:  data[secretKeyClientKey],
	}
	if (config.Username != "" && config.Password != "") ||
		(len(config.ClientCert) > 0 && len(config.ClientKey) > 0) {
		return config, nil
	}
	return AuthConfig{}, errors.New("no usable pair of credentials found. provide either username/password or clientCert/clientKey")
}

// NewClient creates a new infoblox client.
func NewClient(config Config) (Client, error) {
	httpClient, err := newHTTPClient(config)
	if err != nil {
		return nil, err
	}

	hc := ibclient.HostConfig{
		Host:    config.Host,
		Port:    config.Port,
		Version: config.Version,
	}
	ac := ibclient.AuthConfig{
		Username:   config.Username,
		Password:   config.Password,
		ClientCert: config.ClientCert,
		ClientKey:  config.ClientKey,
	}
	tlsVerify := "true"
	if config.DisableTLSVerification {
		tlsVerify = "false"
	} else if config.CustomCAPath != "" {
		tlsVerify = config.CustomCAPath
	}

	rb := &ibclient.WapiRequestBuilder{}
	rq := &ibclient.WapiHttpRequestor{}
	tc := ibclient.NewTransportConfig(tlsVerify, requestTimeoutSeconds, 5)
	// ibclient silently disables verification if it cannot load the CA file.
	if !config.DisableTLSVerification && !tc.SslVerify {
		return nil, fmt.Errorf("failed to enable TLS verification with custom CA file %q", config.CustomCAPath)
	}
	con, err := ibclient.NewConnector(hc, ac, tc, rb, rq)
	if err != nil {
		// does not happen with the current infoblox-go-client
		return nil, err
	}

	return &client{
		connector:  con,
		httpClient: httpClient,
		hc:         config.HostConfig,
		username:   config.Username,
		password:   config.Password,
	}, nil
}

func (c *client) GetHostConfig() *HostConfig {
	return &c.hc
}

func (c *client) CheckConnection(ctx context.Context) error {
	var schema json.RawMessage
	err := c.request(ctx, http.MethodGet, "", url.Values{wapiArgSchema: {"1"}}, nil, &schema)
	if err != nil {
		return c.requestError(err, http.MethodGet, wapiArgSchema, url.Values{wapiArgSchema: {"1"}})
	}
	return nil
}

func (c *client) CheckNetworkViewExists(ctx context.Context, view string) (bool, error) {
	if view == "" {
		return false, errors.New("network view name is empty")
	}
	return c.exists(ctx, wapiObjectNetworkView, url.Values{wapiFieldName: {view}})
}

func (c *client) CheckDNSViewExists(ctx context.Context, view string) (bool, error) {
	if view == "" {
		return false, errors.New("DNS view name is empty")
	}
	return c.exists(ctx, wapiObjectDNSView, url.Values{wapiFieldName: {view}})
}

func (c *client) CheckNetworkExists(ctx context.Context, view string, subnet netip.Prefix) (bool, error) {
	if view == "" {
		return false, errors.New("network view name is empty")
	}
	objectType := wapiObjectNetwork
	if subnet.Addr().Is6() {
		objectType = wapiObjectIPv6Network
	}
	return c.exists(ctx, objectType, url.Values{wapiFieldNetwork: {subnet.String()}, wapiFieldNetworkView: {view}})
}

// exists reports whether a search finds an object. Only an empty result means that it does not exist: Infoblox
// also answers a search in a network view that does not exist with a WAPI "not found".
func (c *client) exists(ctx context.Context, objectType string, query url.Values) (bool, error) {
	var objects []json.RawMessage
	err := c.request(ctx, http.MethodGet, objectType, query, nil, &objects)
	if err != nil {
		return false, c.requestError(err, http.MethodGet, objectType, query)
	}
	return len(objects) > 0, nil
}

// requestError wraps the error of a request as RequestError. The operation is the method and the object type, the
// parameters are the arguments without WAPI control arguments such as _return_fields.
func (c *client) requestError(err error, method, objectType string, args url.Values) error {
	params := make(map[string]string, len(args))
	for key := range args {
		if !strings.HasPrefix(key, "_") {
			params[key] = args.Get(key)
		}
	}
	return newRequestError(err, c.endpoint(), method+" "+objectType, params)
}

func (c *client) wrapAsRequestError(err error, operation string, params map[string]string) error {
	if err == nil {
		return nil
	}
	return newRequestError(err, c.endpoint(), operation, params)
}

// endpoint returns the host and port of the Infoblox API.
func (c *client) endpoint() string {
	port := c.hc.Port
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(c.hc.Host, port)
}

const (
	requestTimeout = requestTimeoutSeconds * time.Second

	// maxResponseBodyBytes is the most the client reads of a response body.
	maxResponseBodyBytes = 10 << 20
)

var errResponseBodyTooLarge = fmt.Errorf("response body larger than %d MiB", maxResponseBodyBytes>>20)

// newHTTPClient builds the HTTP client for the Infoblox API. It fails on an invalid TLS configuration instead of
// connecting without verification.
func newHTTPClient(config Config) (*http.Client, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	switch {
	case config.DisableTLSVerification:
		tlsConfig.InsecureSkipVerify = true
	case config.CustomCAPath != "":
		roots, err := loadCAFile(config.CustomCAPath)
		if err != nil {
			return nil, err
		}
		tlsConfig.RootCAs = roots
	}
	if config.ClientCert != nil && config.ClientKey != nil {
		cert, err := tls.X509KeyPair(config.ClientCert, config.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("invalid client certificate or key: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
		tlsConfig.Renegotiation = tls.RenegotiateOnceAsClient
	}

	// Infoblox sets the ibapauth cookie after a successful login.
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	// The clone keeps the proxy from the environment and the timeouts of the default transport.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	transport.MaxIdleConnsPerHost = 5
	return &http.Client{Transport: transport, Jar: jar, Timeout: requestTimeout}, nil
}

// loadCAFile returns the certificates of a PEM file as the only trusted roots.
func loadCAFile(path string) (*x509.CertPool, error) {
	pemData, err := os.ReadFile(path) //nolint:gosec // the admin of the InfobloxInstance sets the path, its content is never exposed
	if err != nil {
		return nil, fmt.Errorf("failed to read custom CA file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("custom CA file %q contains no valid PEM certificate", path)
	}
	return roots, nil
}

// request sends exactly one WAPI request and decodes a successful response into result, unless result is nil.
// path is an object type, or an object reference as Infoblox returns it, which is already escaped.
//
// The error is a transport error, a WapiError, or an HTTPError for a response without a WAPI error body.
func (c *client) request(ctx context.Context, method, path string, query url.Values, body, result any) error {
	if method == http.MethodGet {
		query = maps.Clone(query)
		if query == nil {
			query = url.Values{}
		}
		// Without it, a vConnector member answers a search from its local data only.
		query.Set(wapiArgProxySearch, wapiProxySearchGridMaster)
	}
	target := fmt.Sprintf("https://%s/wapi/v%s/%s", c.endpoint(), c.hc.Version, path)
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("failed to encode the request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	userAgent := version.OperatorName
	if v := version.Get().String(); v != "" {
		userAgent += "/" + v
	}
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.username != "" && c.password != "" {
		req.SetBasicAuth(c.username, c.password)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return fmt.Errorf("failed to read the response body: %w", err)
	}
	contentType := resp.Header.Get("Content-Type")
	if len(data) > maxResponseBodyBytes {
		return HTTPError{StatusCode: resp.StatusCode, ContentType: contentType, Err: errResponseBodyTooLarge}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return newResponseError(resp.StatusCode, contentType, data, nil)
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(data, result); err != nil {
		return HTTPError{StatusCode: resp.StatusCode, ContentType: contentType, Body: strings.TrimSpace(string(data)), Err: err}
	}
	return nil
}
