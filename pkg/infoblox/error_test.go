package infoblox

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

// responseError returns the error of a response without a Content-Type.
func responseError(status int, body string) error {
	return newResponseError(status, "", []byte(body))
}

const wapiErrorContents = `{ "Error": "AdmConProtoError: Field is not searchable: foo",
  "code": "Client.Ibap.Proto",
  "text": "Field is not searchable: foo"
}`

func TestNewResponseErrorReturnsHTTPErrorWithoutWapiBody(t *testing.T) {
	tests := []struct {
		name string
		code int
		body string
	}{
		{name: "body is no JSON", code: 502, body: "<html>bad gateway</html>"},
		{name: "body has no error fields", code: 500, body: `{"foo": "bar"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			err := responseError(tt.code, tt.body)

			var httpErr HTTPError
			g.Expect(errors.As(err, &httpErr)).To(BeTrue())
			g.Expect(httpErr.StatusCode).To(Equal(tt.code))
			g.Expect(httpErr.Body).To(Equal(tt.body))
			g.Expect(IsWapiError(err)).To(BeFalse())
		})
	}
}

func TestHTTPErrorMessage(t *testing.T) {
	longBody := strings.Repeat("a", 151) + strings.Repeat("ä", 100)
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			name:   "plain text body",
			status: 400, body: "Version 9.9 not supported",
			want: "HTTP error 400 (Bad Request): Version 9.9 not supported",
		},
		{
			name:   "HTML body is not shown",
			status: 401, body: "\n  <!DOCTYPE html><html><body>Authorization Required</body></html>",
			want: "HTTP error 401 (Unauthorized)",
		},
		{
			name:   "XML body is not shown",
			status: 502, body: `<?xml version="1.0"?><error>bad gateway</error>`,
			want: "HTTP error 502 (Bad Gateway)",
		},
		{
			name:   "plain text body that starts with <",
			status: 400, body: "<none> is not a valid version",
			want: "HTTP error 400 (Bad Request): <none> is not a valid version",
		},
		{
			name:   "empty body",
			status: 503, body: "  \n",
			want: "HTTP error 503 (Service Unavailable)",
		},
		{
			name:   "JSON body without WAPI error fields",
			status: 500, body: `{"foo": "bar"}`,
			want: `HTTP error 500 (Internal Server Error): {"foo": "bar"}`,
		},
		{
			name:   "line breaks become spaces",
			status: 502, body: "upstream\r\nconnect error\n\nreset",
			want: "HTTP error 502 (Bad Gateway): upstream connect error reset",
		},
		{
			name:   "long body is cut after 200 bytes without a partial character",
			status: 502, body: longBody,
			want: "HTTP error 502 (Bad Gateway): " + strings.Repeat("a", 151) + strings.Repeat("ä", 24) + " [...]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			g.Expect(responseError(tt.status, tt.body)).To(MatchError(tt.want))
		})
	}
}

func TestHTTPErrorMessageUsesTheContentType(t *testing.T) {
	tests := []struct {
		name string
		err  HTTPError
		want string
	}{
		{
			name: "plain text",
			err:  HTTPError{StatusCode: 400, ContentType: "text/plain; charset=utf-8", Body: "Version 9.9 not supported"},
			want: "HTTP error 400 (Bad Request): Version 9.9 not supported",
		},
		{
			name: "JSON",
			err:  HTTPError{StatusCode: 500, ContentType: "application/json", Body: `{"foo": "bar"}`},
			want: `HTTP error 500 (Internal Server Error): {"foo": "bar"}`,
		},
		{
			name: "HTML that a sniff would take for text",
			err:  HTTPError{StatusCode: 502, ContentType: "text/html", Body: "bad gateway"},
			want: "HTTP error 502 (Bad Gateway)",
		},
		{
			name: "invalid Content-Type",
			err:  HTTPError{StatusCode: 502, ContentType: "/", Body: "bad gateway"},
			want: "HTTP error 502 (Bad Gateway)",
		},
		{
			name: "success status with an unusable body",
			err:  HTTPError{StatusCode: 200, ContentType: "text/plain", Body: "maintenance"},
			want: "invalid response body (HTTP 200 OK): maintenance",
		},
		{
			name: "body too large",
			err:  HTTPError{StatusCode: 502, ContentType: "text/plain", Err: errResponseBodyTooLarge},
			want: "HTTP error 502 (Bad Gateway): response body larger than 10 MiB",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			g.Expect(tt.err).To(MatchError(tt.want))
		})
	}
}

func TestNewResponseErrorExtractsResponseDetails(t *testing.T) {
	g := NewWithT(t)

	err := responseError(400, wapiErrorContents)

	var wapiErr WapiError
	g.Expect(errors.As(err, &wapiErr)).To(BeTrue())
	g.Expect(wapiErr.StatusCode).To(Equal(400))
	g.Expect(IsHTTPError(err)).To(BeTrue(), "a WAPI error is an HTTP error response")
	g.Expect(wapiErr.Type).To(Equal("AdmConProtoError: Field is not searchable: foo"))
	g.Expect(wapiErr.Code).To(Equal("Client.Ibap.Proto"))
	g.Expect(wapiErr.Message).To(Equal("Field is not searchable: foo"))
	g.Expect(err).To(MatchError(`WAPI error 400 Bad Request: Field is not searchable: foo ` +
		`(error: "AdmConProtoError: Field is not searchable: foo", code: "Client.Ibap.Proto")`))
}

func TestNewResponseErrorFallsBackToErrorFieldWithoutText(t *testing.T) {
	g := NewWithT(t)

	err := responseError(401, `{"Error": "AdmConAuthError: Authorization failed"}`)

	g.Expect(err).To(MatchError(`WAPI error 401 Unauthorized: AdmConAuthError: Authorization failed ` +
		`(error: "AdmConAuthError: Authorization failed", code: "")`))
}

func TestRequestErrorMessageContainsSortedParams(t *testing.T) {
	g := NewWithT(t)

	err := newRequestError(errors.New("boom"), "ib.example.com:443", "GetNetwork", map[string]string{
		"view":   "my-view",
		"subnet": "10.0.0.0/24",
	})

	g.Expect(err).To(MatchError(`infoblox "ib.example.com:443" GetNetwork [subnet="10.0.0.0/24" view="my-view"]: boom`))
}

func TestRequestErrorMessageWithoutParams(t *testing.T) {
	g := NewWithT(t)

	err := newRequestError(errors.New("boom"), "ib.example.com:443", "DeleteHostRecord", nil)

	g.Expect(err).To(MatchError(`infoblox "ib.example.com:443" DeleteHostRecord []: boom`))
}

func TestRequestErrorMessageMarksWapiErrors(t *testing.T) {
	g := NewWithT(t)
	wapiErr := responseError(401, `{"Error": "AdmConAuthError", "code": "Client.Ibap.Auth", "text": "Authorization failed"}`)

	err := newRequestError(wapiErr, "ib.example.com:443", "GetDNSView", nil)

	g.Expect(err).To(MatchError(`infoblox "ib.example.com:443" GetDNSView []: WAPI error 401 Unauthorized: ` +
		`Authorization failed (error: "AdmConAuthError", code: "Client.Ibap.Auth")`))
}

func TestRequestErrorUnwrapsToWapiError(t *testing.T) {
	g := NewWithT(t)
	cause := responseError(401, `{"Error": "AdmConAuthError", "code": "Client.Ibap.Auth", "text": "Authorization failed"}`)

	err := fmt.Errorf("outer: %w", newRequestError(cause, "ib.example.com:443", "GetDNSView", nil))

	var reqErr RequestError
	g.Expect(errors.As(err, &reqErr)).To(BeTrue())
	g.Expect(reqErr.Operation).To(Equal("GetDNSView"))
	var wapiErr WapiError
	g.Expect(errors.As(err, &wapiErr)).To(BeTrue())
	g.Expect(wapiErr.Message).To(Equal("Authorization failed"))
}

func TestRequestErrorMessageMarksTransportErrors(t *testing.T) {
	g := NewWithT(t)
	dialErr := &url.Error{Op: "Get", URL: "https://ib.example.com/wapi", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}

	err := newRequestError(dialErr, "ib.example.com:443", "GetNetwork", nil)

	g.Expect(err).To(MatchError(`infoblox "ib.example.com:443" GetNetwork []: transport error ` + dialErr.Error()))
}

func TestIsTransportError(t *testing.T) {
	dnsErr := &url.Error{Op: "Get", URL: "https://ib.example.com/wapi", Err: &net.DNSError{Err: "no such host", Name: "ib.example.com"}}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "url error of the HTTP client", err: dnsErr, want: true},
		{name: "transport error inside a request error", err: newRequestError(dnsErr, "host:443", "Op", nil), want: true},
		{name: "WAPI error", err: newRequestError(responseError(401, wapiErrorContents), "host:443", "Op", nil), want: false},
		{name: "HTTP error without WAPI body", err: responseError(502, "<html>bad gateway</html>"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			g.Expect(IsTransportError(tt.err)).To(Equal(tt.want))
		})
	}
}

func TestIsNotFoundError(t *testing.T) {
	notFound := responseError(404, t12ReferenceNotFound)
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "404 with WAPI body", err: notFound, want: true},
		{name: "404 with WAPI body inside a wrapped request error", err: fmt.Errorf("lookup: %w", newRequestError(notFound, "host:443", "Op", nil)), want: true},
		{name: "404 with another WAPI code", err: responseError(404, wapiErrorContents), want: false},
		{name: "another status with the WAPI code", err: responseError(400, t12ReferenceNotFound), want: false},
		{name: "404 without WAPI body", err: responseError(404, "<html>not found</html>"), want: false},
		{name: "untyped error ending in not found", err: errors.New("network view 'x' not found"), want: false},
		{name: "other error", err: errors.New("boom"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			g.Expect(IsNotFoundError(tt.err)).To(Equal(tt.want))
		})
	}
}

func TestIsAuthError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "WAPI 401", err: newRequestError(responseError(401, wapiErrorContents), "host:443", "Op", nil), want: true},
		{name: "HTTP 401 without WAPI body", err: newRequestError(responseError(401, "<html>401</html>"), "host:443", "Op", nil), want: true},
		{name: "WAPI 403", err: newRequestError(responseError(403, wapiErrorContents), "host:443", "Op", nil), want: true},
		{name: "WAPI 400", err: newRequestError(responseError(400, wapiErrorContents), "host:443", "Op", nil), want: false},
		{name: "other error", err: errors.New("boom"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			g.Expect(IsAuthError(tt.err)).To(Equal(tt.want))
		})
	}
}

func TestIsNoAddressAvailableError(t *testing.T) {
	// The response of WAPI 2.11.2 for a full IPv4 and IPv6 network.
	const networkFull = `{ "Error": "AdmConDataError: None (IBDataConflictError: IB.Data.Conflict:Cannot find 1 available IP address(es) in this network.)",
  "code": "Client.Ibap.Data.Conflict",
  "text": "Cannot find 1 available IP address(es) in this network."
}`
	const duplicateName = `{ "Error": "AdmConDataError: None (IBDataConflictError: IB.Data.Conflict:The record 'host.example.com' already exists.)",
  "code": "Client.Ibap.Data.Conflict",
  "text": "The record 'host.example.com' already exists."
}`
	const otherCode = `{ "Error": "AdmConProtoError: Cannot find 1 available IP address(es) in this network.",
  "code": "Client.Ibap.Proto",
  "text": "Cannot find 1 available IP address(es) in this network."
}`
	fullErr := newRequestError(responseError(400, networkFull), "host:443", "UpdateHostRecord", nil)
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "full network", err: fullErr, want: true},
		{name: "full network, wrapped", err: fmt.Errorf("subnet 10.0.0.0/30: %w", fullErr), want: true},
		{name: "other conflict", err: newRequestError(responseError(400, duplicateName), "host:443", "Op", nil), want: false},
		{name: "same text with another code", err: newRequestError(responseError(400, otherCode), "host:443", "Op", nil), want: false},
		{name: "HTTP 400 without WAPI body", err: newRequestError(responseError(400, "<html>400</html>"), "host:443", "Op", nil), want: false},
		{name: "plain error with the text", err: errors.New("cannot find 1 available IP address(es) in this network"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			g.Expect(IsNoAddressAvailableError(tt.err)).To(Equal(tt.want))
		})
	}
}
