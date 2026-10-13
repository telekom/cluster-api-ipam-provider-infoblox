package infoblox

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/internal/wapifake"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/pkg/infoblox/ibclientmock"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/version"
	"go.uber.org/mock/gomock"
)

const (
	testHost        = "ib.example.com"
	testWapiVersion = "2.12"
)

// Responses of WAPI 2.11.2, recorded with ibtests2.sh on 2026-10-01 and 2026-10-02.
const (
	t2CannotFindAddress = `{ "Error": "AdmConProtoError: Cannot find 10.23.141.250 in ipv4addrs",
  "code": "Client.Ibap.Proto",
  "text": "Cannot find 10.23.141.250 in ipv4addrs"
}`
	t3LastAddress = `{ "Error": "AdmConDataError: None (IBDataConflictError: IB.Data.Conflict:A host record requires at least one IP address.)",
  "code": "Client.Ibap.Data.Conflict",
  "text": "A host record requires at least one IP address."
}`
	t9NetworkFull = `{ "Error": "AdmConDataError: None (IBDataConflictError: IB.Data.Conflict:Cannot find 1 available IP address(es) in this network.)",
  "code": "Client.Ibap.Data.Conflict",
  "text": "Cannot find 1 available IP address(es) in this network."
}`
	t11Unauthorized = `<!DOCTYPE HTML PUBLIC "-//IETF//DTD HTML 2.0//EN">
<html><head>
<title>401 Unauthorized</title>
</head><body>
<h1>Unauthorized</h1>
</body></html>`
	t12ReferenceNotFound = `{ "Error": "AdmConDataNotFoundError: Reference record:host/ZG5zLmhvc3Q:ipam-t1/   not found",
  "code": "Client.Ibap.Data.NotFound",
  "text": "Reference record:host/ZG5zLmhvc3Q:ipam-t1/   not found"
}`
	t14NetworkViewNotFound = `{ "Error": "AdmConDataNotFoundError: Network View  not found",
  "code": "Client.Ibap.Data.NotFound",
  "text": "Network View  not found"
}`
)

// t13WrongVersion is the answer to a request with a WAPI version that Infoblox does not support.
var t13WrongVersion = wapifake.Response{Status: http.StatusBadRequest, Body: "Version 9.9 not supported"}

// newMockedClient returns a client whose own request path goes to a fresh fake WAPI server, and whose host record
// requests go through a fresh ibclient mock.
func newMockedClient(t *testing.T) (*client, *ibclientmock.MockConnector, *wapifake.Server) {
	t.Helper()
	fake := wapifake.New(t)
	c := newFakeClient(t, fake, nil)
	connector := ibclientmock.NewMockConnector(gomock.NewController(t))
	c.connector = connector
	return c, connector, fake
}

// newFakeClient creates a client for the fake WAPI server with NewClient. modify, if not nil, changes the configuration first.
func newFakeClient(t *testing.T, fake *wapifake.Server, modify func(*Config)) *client {
	t.Helper()
	config := Config{
		HostConfig: HostConfig{Host: fake.Host(), Port: fake.Port(), Version: testWapiVersion, CustomCAPath: fake.CAFile(t)},
		AuthConfig: AuthConfig{Username: "user", Password: "pass"},
	}
	if modify != nil {
		modify(&config)
	}
	ibClient, err := NewClient(config)
	if err != nil {
		t.Fatalf("failed to create the client: %v", err)
	}
	return ibClient.(*client)
}

// selfSignedPEM returns a PEM encoded self-signed certificate and its private key.
func selfSignedPEM(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: testHost},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IsCA:         true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// writeTempFile writes content to a file in a directory removed after the test.
func writeTempFile(t *testing.T, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNewClient(t *testing.T) {
	g := NewWithT(t)
	hostConfig := HostConfig{Host: testHost, Port: "8443", Version: testWapiVersion, DefaultNetworkView: "my-view"}

	ibClient, err := NewClient(Config{HostConfig: hostConfig, AuthConfig: AuthConfig{Username: "user", Password: "pass"}})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ibClient.GetHostConfig()).To(Equal(&hostConfig))
	c, ok := ibClient.(*client)
	g.Expect(ok).To(BeTrue())
	g.Expect(c.connector).NotTo(BeNil())
	g.Expect(c.httpClient).NotTo(BeNil())
}

func TestNewClientValidatesTLSConfig(t *testing.T) {
	certPEM, keyPEM := selfSignedPEM(t)
	missingPath := filepath.Join(t.TempDir(), "missing.crt")
	tests := []struct {
		name       string
		hostConfig HostConfig
		authConfig AuthConfig
		wantErr    string
	}{
		{
			name:       "valid custom CA file",
			hostConfig: HostConfig{CustomCAPath: writeTempFile(t, certPEM)},
		},
		{
			name:       "missing custom CA file",
			hostConfig: HostConfig{CustomCAPath: missingPath},
			wantErr:    "failed to read custom CA file: open " + missingPath + ": no such file or directory",
		},
		{
			name:       "custom CA file without certificate",
			hostConfig: HostConfig{CustomCAPath: writeTempFile(t, []byte("not a certificate"))},
			wantErr:    "contains no valid PEM certificate",
		},
		{
			name:       "custom CA file is ignored when TLS verification is disabled",
			hostConfig: HostConfig{CustomCAPath: missingPath, DisableTLSVerification: true},
		},
		{
			name:       "valid client certificate",
			authConfig: AuthConfig{ClientCert: certPEM, ClientKey: keyPEM},
		},
		{
			name:       "invalid client key",
			authConfig: AuthConfig{ClientCert: certPEM, ClientKey: []byte("not a key")},
			wantErr:    "invalid client certificate or key: tls: failed to find any PEM data in key input",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			tt.hostConfig.Host = testHost

			ibClient, err := NewClient(Config{HostConfig: tt.hostConfig, AuthConfig: tt.authConfig})

			if tt.wantErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ibClient).NotTo(BeNil())
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
			g.Expect(ibClient).To(BeNil())
		})
	}
}

func TestRequestError(t *testing.T) {
	tests := []struct {
		name         string
		host         string
		port         string
		wantEndpoint string
	}{
		{name: "configured port", host: testHost, port: "8443", wantEndpoint: "ib.example.com:8443"},
		{name: "default port", host: testHost, wantEndpoint: "ib.example.com:443"},
		{name: "IPv6 host", host: "fd00::1", port: "443", wantEndpoint: "[fd00::1]:443"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c := &client{hc: HostConfig{Host: tt.host, Port: tt.port}}
			args := url.Values{"name": {"host.example.com"}, "network_view": {"my-view"}, "_return_fields": {"name"}}

			err := c.requestError(errors.New("boom"), http.MethodGet, "record:host", args)

			var reqErr RequestError
			g.Expect(errors.As(err, &reqErr)).To(BeTrue())
			g.Expect(reqErr.Endpoint).To(Equal(tt.wantEndpoint))
			g.Expect(reqErr.Operation).To(Equal("GET record:host"))
			g.Expect(reqErr.Params).To(Equal(map[string]string{"name": "host.example.com", "network_view": "my-view"}),
				"WAPI control arguments only clutter the message")
		})
	}
}

func TestWrapAsRequestError(t *testing.T) {
	g := NewWithT(t)
	c := &client{hc: HostConfig{Host: testHost}}

	err := c.wrapAsRequestError(errors.New("boom"), "Op", map[string]string{"k": "v"})

	var reqErr RequestError
	g.Expect(errors.As(err, &reqErr)).To(BeTrue())
	g.Expect(reqErr.Endpoint).To(Equal("ib.example.com:443"))
	g.Expect(reqErr.Operation).To(Equal("Op"))
	g.Expect(reqErr.Params).To(Equal(map[string]string{"k": "v"}))
}

func TestWrapAsRequestErrorReturnsNilForNil(t *testing.T) {
	g := NewWithT(t)
	c := &client{hc: HostConfig{Host: testHost}}

	g.Expect(c.wrapAsRequestError(nil, "Op", nil)).To(Succeed())
}

func TestExistenceChecks(t *testing.T) {
	checks := []struct {
		name      string
		check     func(ctx context.Context, c *client) (bool, error)
		wantPath  string
		wantQuery url.Values
	}{
		{
			name:      "network view",
			check:     func(ctx context.Context, c *client) (bool, error) { return c.CheckNetworkViewExists(ctx, "my-view") },
			wantPath:  "networkview",
			wantQuery: url.Values{"name": {"my-view"}},
		},
		{
			name:      "DNS view",
			check:     func(ctx context.Context, c *client) (bool, error) { return c.CheckDNSViewExists(ctx, "my-dns-view") },
			wantPath:  "view",
			wantQuery: url.Values{"name": {"my-dns-view"}},
		},
		{
			name: "IPv4 network",
			check: func(ctx context.Context, c *client) (bool, error) {
				return c.CheckNetworkExists(ctx, "my-view", netip.MustParsePrefix("10.0.0.0/24"))
			},
			wantPath:  "network",
			wantQuery: url.Values{"network": {"10.0.0.0/24"}, "network_view": {"my-view"}},
		},
		{
			name: "IPv6 network",
			check: func(ctx context.Context, c *client) (bool, error) {
				return c.CheckNetworkExists(ctx, "my-view", netip.MustParsePrefix("fd00::/64"))
			},
			wantPath:  "ipv6network",
			wantQuery: url.Values{"network": {"fd00::/64"}, "network_view": {"my-view"}},
		},
	}
	responses := []struct {
		name       string
		response   wapifake.Response
		wantExists bool
		wantErr    string
	}{
		{name: "found", response: wapifake.JSON(http.StatusOK, `[{"_ref": "object/abc:my-view"}]`), wantExists: true},
		{name: "empty result", response: wapifake.JSON(http.StatusOK, `[]`)},
		// A missing network view is no answer for the object in it.
		{name: "WAPI 404 of a missing network view (T14)", response: wapifake.JSON(http.StatusNotFound, t14NetworkViewNotFound), wantErr: "Network View  not found"},
		{name: "WAPI 400", response: wapifake.JSON(http.StatusBadRequest, t2CannotFindAddress), wantErr: "Cannot find 10.23.141.250 in ipv4addrs"},
		{name: "HTTP 502 of a proxy", response: wapifake.Response{Status: http.StatusBadGateway, ContentType: "text/html", Body: "<html>bad gateway</html>"}, wantErr: "HTTP error 502 (Bad Gateway)"},
	}
	for _, check := range checks {
		for _, tt := range responses {
			t.Run(check.name+", "+tt.name, func(t *testing.T) {
				g := NewWithT(t)
				c, _, fake := newMockedClient(t)
				fake.Handle(func(wapifake.Request) wapifake.Response { return tt.response })

				exists, err := check.check(t.Context(), c)

				g.Expect(exists).To(Equal(tt.wantExists))
				requests := fake.Requests()
				g.Expect(requests).To(HaveLen(1))
				g.Expect(requests[0].Method).To(Equal(http.MethodGet))
				g.Expect(requests[0].Path).To(Equal(check.wantPath))
				wantQuery := url.Values{"_proxy_search": {"GM"}}
				for key, values := range check.wantQuery {
					wantQuery[key] = values
				}
				g.Expect(requests[0].Query).To(Equal(wantQuery))
				if tt.wantErr == "" {
					g.Expect(err).NotTo(HaveOccurred())
					return
				}
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				var reqErr RequestError
				g.Expect(errors.As(err, &reqErr)).To(BeTrue())
				g.Expect(reqErr.Endpoint).To(Equal(c.endpoint()))
				g.Expect(reqErr.Operation).To(Equal("GET " + check.wantPath))
				wantParams := map[string]string{}
				for key := range check.wantQuery {
					wantParams[key] = check.wantQuery.Get(key)
				}
				g.Expect(reqErr.Params).To(Equal(wantParams))
			})
		}
	}
}

func TestExistenceChecksRejectEmptyNames(t *testing.T) {
	g := NewWithT(t)
	c, _, fake := newMockedClient(t)

	_, err := c.CheckNetworkViewExists(t.Context(), "")
	g.Expect(err).To(MatchError("network view name is empty"))
	_, err = c.CheckDNSViewExists(t.Context(), "")
	g.Expect(err).To(MatchError("DNS view name is empty"))
	_, err = c.CheckNetworkExists(t.Context(), "", netip.MustParsePrefix("10.0.0.0/24"))
	g.Expect(err).To(MatchError("network view name is empty"))

	g.Expect(fake.Requests()).To(BeEmpty())
}

func TestCheckConnection(t *testing.T) {
	g := NewWithT(t)
	c, _, fake := newMockedClient(t)
	fake.Handle(func(wapifake.Request) wapifake.Response {
		return wapifake.JSON(http.StatusOK, `{"requested_version": "2.12", "supported_objects": ["record:host"]}`)
	})

	g.Expect(c.CheckConnection(t.Context())).To(Succeed())

	requests := fake.Requests()
	g.Expect(requests).To(HaveLen(1))
	g.Expect(requests[0].Method).To(Equal(http.MethodGet))
	g.Expect(requests[0].Version).To(Equal(testWapiVersion))
	g.Expect(requests[0].Path).To(BeEmpty())
	g.Expect(requests[0].Query).To(Equal(url.Values{"_schema": {"1"}, "_proxy_search": {"GM"}}))
}

func TestCheckConnectionWrapsErrors(t *testing.T) {
	g := NewWithT(t)
	c, _, fake := newMockedClient(t)
	fake.Handle(func(wapifake.Request) wapifake.Response { return t13WrongVersion })

	err := c.CheckConnection(t.Context())

	var reqErr RequestError
	g.Expect(errors.As(err, &reqErr)).To(BeTrue())
	g.Expect(reqErr.Operation).To(Equal("GET _schema"))
	g.Expect(IsWapiError(err)).To(BeFalse())
	g.Expect(err).To(MatchError(`infoblox "` + c.endpoint() + `" GET _schema []: HTTP error 400 (Bad Request): Version 9.9 not supported`))
}

func TestAuthConfigFromSecretData(t *testing.T) {
	tests := []struct {
		name    string
		data    map[string][]byte
		want    AuthConfig
		wantErr bool
	}{
		{
			name: "username and password",
			data: map[string][]byte{"username": []byte("user"), "password": []byte("pass")},
			want: AuthConfig{Username: "user", Password: "pass"},
		},
		{
			name: "client certificate and key",
			data: map[string][]byte{"clientCert": []byte("cert"), "clientKey": []byte("key")},
			want: AuthConfig{ClientCert: []byte("cert"), ClientKey: []byte("key")},
		},
		{
			name: "both pairs",
			data: map[string][]byte{
				"username": []byte("user"), "password": []byte("pass"),
				"clientCert": []byte("cert"), "clientKey": []byte("key"),
			},
			want: AuthConfig{Username: "user", Password: "pass", ClientCert: []byte("cert"), ClientKey: []byte("key")},
		},
		{name: "username without password", data: map[string][]byte{"username": []byte("user")}, wantErr: true},
		{name: "client certificate without key", data: map[string][]byte{"clientCert": []byte("cert")}, wantErr: true},
		{name: "no data", data: nil, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			got, err := AuthConfigFromSecretData(tt.data)

			if tt.wantErr {
				g.Expect(err).To(MatchError("no usable pair of credentials found. provide either username/password or clientCert/clientKey"))
				g.Expect(got).To(Equal(AuthConfig{}))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}

func TestRequestSendsOneRequest(t *testing.T) {
	g := NewWithT(t)
	c, _, fake := newMockedClient(t)
	fake.Handle(func(wapifake.Request) wapifake.Response {
		return wapifake.JSON(http.StatusOK, `{"_ref": "record:host/abc:ipam-t1/%20%20"}`)
	})
	const ref = "record:host/abc:ipam-t1/%20%20"
	var result map[string]string

	err := c.request(t.Context(), http.MethodPut, ref, url.Values{"_return_fields": {"ipv4addrs"}},
		map[string]any{"ipv4addrs-": []map[string]string{{"ipv4addr": "10.0.0.5"}}}, &result)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(HaveKeyWithValue("_ref", ref))
	requests := fake.Requests()
	g.Expect(requests).To(HaveLen(1))
	req := requests[0]
	g.Expect(req.Method).To(Equal(http.MethodPut))
	g.Expect(req.Version).To(Equal(testWapiVersion))
	g.Expect(req.Path).To(Equal(ref), "a ref is already escaped and must not be escaped again")
	g.Expect(req.Query).To(Equal(url.Values{"_return_fields": {"ipv4addrs"}}), "only a GET searches")
	g.Expect(req.Username).To(Equal("user"))
	g.Expect(req.Password).To(Equal("pass"))
	g.Expect(req.Header.Get("Accept")).To(Equal("application/json"))
	g.Expect(req.Header.Get("Content-Type")).To(Equal("application/json"))
	g.Expect(req.Header.Get("User-Agent")).To(HavePrefix(version.OperatorName))
	g.Expect(string(req.Body)).To(Equal(`{"ipv4addrs-":[{"ipv4addr":"10.0.0.5"}]}`))
}

func TestRequestSearchesOnTheGridMaster(t *testing.T) {
	g := NewWithT(t)
	c, _, fake := newMockedClient(t)
	query := url.Values{"name": {"my-view"}}

	g.Expect(c.request(t.Context(), http.MethodGet, "networkview", query, nil, &[]json.RawMessage{})).To(Succeed())

	requests := fake.Requests()
	g.Expect(requests).To(HaveLen(1))
	g.Expect(requests[0].Query).To(Equal(url.Values{"name": {"my-view"}, "_proxy_search": {"GM"}}))
	g.Expect(requests[0].Body).To(BeEmpty())
	g.Expect(requests[0].Header.Get("Content-Type")).To(BeEmpty())
	g.Expect(query).To(Equal(url.Values{"name": {"my-view"}}), "the query of the caller stays unchanged")
}

func TestRequestClassifiesErrorResponses(t *testing.T) {
	tests := []struct {
		name          string
		response      wapifake.Response
		wantWapiCode  string
		wantMessage   string
		wantAuth      bool
		wantNotFound  bool
		wantNoAddress bool
	}{
		{
			name:         "address not in the host record (T2)",
			response:     wapifake.JSON(http.StatusBadRequest, t2CannotFindAddress),
			wantWapiCode: "Client.Ibap.Proto",
			wantMessage:  "WAPI error 400 Bad Request: Cannot find 10.23.141.250 in ipv4addrs",
		},
		{
			name:         "last address of a host record (T3)",
			response:     wapifake.JSON(http.StatusBadRequest, t3LastAddress),
			wantWapiCode: "Client.Ibap.Data.Conflict",
			wantMessage:  "WAPI error 400 Bad Request: A host record requires at least one IP address.",
		},
		{
			name:          "full network (T9)",
			response:      wapifake.JSON(http.StatusBadRequest, t9NetworkFull),
			wantWapiCode:  "Client.Ibap.Data.Conflict",
			wantMessage:   "WAPI error 400 Bad Request: Cannot find 1 available IP address(es) in this network.",
			wantNoAddress: true,
		},
		{
			name:        "wrong credentials (T11)",
			response:    wapifake.Response{Status: http.StatusUnauthorized, ContentType: "text/html; charset=iso-8859-1", Body: t11Unauthorized},
			wantMessage: "HTTP error 401 (Unauthorized)",
			wantAuth:    true,
		},
		{
			name:         "reference of a deleted object (T12)",
			response:     wapifake.JSON(http.StatusNotFound, t12ReferenceNotFound),
			wantWapiCode: "Client.Ibap.Data.NotFound",
			wantMessage:  "WAPI error 404 Not Found: Reference record:host/ZG5zLmhvc3Q:ipam-t1/   not found",
			wantNotFound: true,
		},
		{
			name:        "wrong WAPI version (T13)",
			response:    t13WrongVersion,
			wantMessage: "HTTP error 400 (Bad Request): Version 9.9 not supported",
		},
		{
			// Only callers know whether the request was a search, see D20.
			name:         "search in a missing network view (T14)",
			response:     wapifake.JSON(http.StatusNotFound, t14NetworkViewNotFound),
			wantWapiCode: "Client.Ibap.Data.NotFound",
			wantMessage:  "WAPI error 404 Not Found: Network View  not found",
			wantNotFound: true,
		},
		{
			name:        "404 of a proxy",
			response:    wapifake.Response{Status: http.StatusNotFound, ContentType: "text/html", Body: "<html>not found</html>"},
			wantMessage: "HTTP error 404 (Not Found)",
		},
		{
			name:        "JSON without WAPI error fields",
			response:    wapifake.JSON(http.StatusInternalServerError, `{"foo": "bar"}`),
			wantMessage: `HTTP error 500 (Internal Server Error): {"foo": "bar"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, _, fake := newMockedClient(t)
			fake.Handle(func(wapifake.Request) wapifake.Response { return tt.response })

			err := c.request(t.Context(), http.MethodPut, "record:host/abc:host/default", nil, map[string]string{}, nil)

			g.Expect(fake.Requests()).To(HaveLen(1), "a failed request is not sent again")
			g.Expect(err).To(MatchError(HavePrefix(tt.wantMessage)))
			var httpErr HTTPError
			g.Expect(errors.As(err, &httpErr)).To(BeTrue())
			g.Expect(httpErr.StatusCode).To(Equal(tt.response.Status))
			g.Expect(IsTransportError(err)).To(BeFalse())
			var wapiErr WapiError
			g.Expect(errors.As(err, &wapiErr)).To(Equal(tt.wantWapiCode != ""))
			g.Expect(wapiErr.Code).To(Equal(tt.wantWapiCode))
			g.Expect(IsAuthError(err)).To(Equal(tt.wantAuth))
			g.Expect(IsNotFoundError(err)).To(Equal(tt.wantNotFound))
			g.Expect(IsNoAddressAvailableError(err)).To(Equal(tt.wantNoAddress))
		})
	}
}

func TestRequestRejectsUnusableSuccessBodies(t *testing.T) {
	tests := []struct {
		name        string
		response    wapifake.Response
		wantMessage string
	}{
		{
			name:        "HTML page of a proxy",
			response:    wapifake.Response{Status: http.StatusOK, ContentType: "text/html", Body: "<html>login</html>"},
			wantMessage: "invalid response body (HTTP 200 OK)",
		},
		{
			name:        "plain text",
			response:    wapifake.Response{Status: http.StatusOK, ContentType: "text/plain", Body: "maintenance"},
			wantMessage: "invalid response body (HTTP 200 OK): maintenance",
		},
		{
			name:        "empty body",
			response:    wapifake.Response{Status: http.StatusOK},
			wantMessage: "invalid response body (HTTP 200 OK)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, _, fake := newMockedClient(t)
			fake.Handle(func(wapifake.Request) wapifake.Response { return tt.response })

			err := c.request(t.Context(), http.MethodGet, "networkview", nil, nil, &[]json.RawMessage{})

			g.Expect(err).To(MatchError(tt.wantMessage))
			g.Expect(IsHTTPError(err)).To(BeTrue())
			g.Expect(IsWapiError(err)).To(BeFalse())
		})
	}
}

func TestRequestIgnoresTheBodyWithoutResult(t *testing.T) {
	g := NewWithT(t)
	c, _, fake := newMockedClient(t)
	fake.Handle(func(wapifake.Request) wapifake.Response {
		return wapifake.Response{Status: http.StatusOK, ContentType: "text/plain", Body: "not JSON"}
	})

	g.Expect(c.request(t.Context(), http.MethodDelete, "record:host/abc:host/default", nil, nil, nil)).To(Succeed())
}

func TestRequestLimitsTheResponseBody(t *testing.T) {
	g := NewWithT(t)
	c, _, fake := newMockedClient(t)
	fake.Handle(func(wapifake.Request) wapifake.Response {
		return wapifake.JSON(http.StatusOK, `["`+strings.Repeat("a", maxResponseBodyBytes)+`"]`)
	})

	err := c.request(t.Context(), http.MethodGet, "networkview", nil, nil, &[]json.RawMessage{})

	g.Expect(err).To(MatchError("invalid response body (HTTP 200 OK): response body larger than 10 MiB"))
	g.Expect(errors.Is(err, errResponseBodyTooLarge)).To(BeTrue())
}

func TestRequestReportsTransportErrors(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, fake *wapifake.Server) context.Context
	}{
		{
			name: "server down",
			prepare: func(t *testing.T, fake *wapifake.Server) context.Context {
				t.Helper()
				fake.Close()
				return t.Context()
			},
		},
		{
			name: "canceled context",
			prepare: func(t *testing.T, _ *wapifake.Server) context.Context {
				t.Helper()
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c, _, fake := newMockedClient(t)
			ctx := tt.prepare(t, fake)

			err := c.request(ctx, http.MethodGet, "networkview", nil, nil, &[]json.RawMessage{})

			g.Expect(IsTransportError(err)).To(BeTrue(), "expected a transport error, got %v", err)
			g.Expect(IsHTTPError(err)).To(BeFalse())
		})
	}
}

func TestRequestTLS(t *testing.T) {
	certPEM, keyPEM := selfSignedPEM(t)
	tests := []struct {
		name           string
		modify         func(*Config)
		wantErr        bool
		wantClientCert bool
	}{
		{name: "custom CA"},
		{
			name:    "system roots do not trust the server",
			modify:  func(config *Config) { config.CustomCAPath = "" },
			wantErr: true,
		},
		{
			name: "verification disabled",
			modify: func(config *Config) {
				config.CustomCAPath = ""
				config.DisableTLSVerification = true
			},
		},
		{
			name: "client certificate",
			modify: func(config *Config) {
				config.Username, config.Password = "", ""
				config.ClientCert, config.ClientKey = certPEM, keyPEM
			},
			wantClientCert: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			fake := wapifake.New(t)
			c := newFakeClient(t, fake, tt.modify)

			err := c.request(t.Context(), http.MethodGet, "networkview", nil, nil, &[]json.RawMessage{})

			if tt.wantErr {
				g.Expect(IsTransportError(err)).To(BeTrue(), "expected a transport error, got %v", err)
				g.Expect(fake.Requests()).To(BeEmpty())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			requests := fake.Requests()
			g.Expect(requests).To(HaveLen(1))
			g.Expect(requests[0].ClientCert).To(Equal(tt.wantClientCert))
			if tt.wantClientCert {
				g.Expect(requests[0].Username).To(BeEmpty(), "no basic authentication without a password")
			}
		})
	}
}
