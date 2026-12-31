// Package wapifake is a fake Infoblox WAPI server for tests.
package wapifake

import (
	"crypto/tls"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Request is a request that the server received.
type Request struct {
	Method string
	// Version is the WAPI version of the path, e.g. "2.12".
	Version string
	// Path is the escaped path after the version, e.g. an object type or an object reference.
	Path     string
	Query    url.Values
	Header   http.Header
	Body     []byte
	Username string
	Password string
	// ClientCert reports whether the client presented a TLS client certificate.
	ClientCert bool
}

// Response is the answer of the server to a request.
type Response struct {
	Status      int
	ContentType string
	Body        string
}

// JSON returns a response with a JSON body.
func JSON(status int, body string) Response {
	return Response{Status: status, ContentType: "application/json", Body: body}
}

// Server is a fake WAPI server with TLS. It records each request and answers it with its handler.
type Server struct {
	server *httptest.Server

	mu       sync.Mutex
	handler  func(Request) Response
	requests []Request
}

// New starts a server that answers each request with an empty search result, until Handle sets a handler.
func New(tb testing.TB) *Server {
	tb.Helper()
	s := &Server{handler: func(Request) Response { return JSON(http.StatusOK, "[]") }}
	s.server = httptest.NewUnstartedServer(http.HandlerFunc(s.serveHTTP))
	s.server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequestClientCert}
	s.server.StartTLS()
	tb.Cleanup(s.server.Close)
	return s
}

// Handle sets the handler that answers the following requests.
func (s *Server) Handle(handler func(Request) Response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = handler
}

// Requests returns the requests that the server received, in their order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Host returns the host of the server.
func (s *Server) Host() string {
	host, _, _ := net.SplitHostPort(s.server.Listener.Addr().String())
	return host
}

// Port returns the port of the server.
func (s *Server) Port() string {
	_, port, _ := net.SplitHostPort(s.server.Listener.Addr().String())
	return port
}

// CAFile writes the certificate of the server to a PEM file and returns its path.
func (s *Server) CAFile(tb testing.TB) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "wapifake-ca.crt")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.server.Certificate().Raw})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		tb.Fatal(err)
	}
	return path
}

// Close stops the server. Requests after it fail with a transport error.
func (s *Server) Close() {
	s.server.Close()
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	version, path, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/wapi/v"), "/")
	username, password, _ := r.BasicAuth()
	req := Request{
		Method:     r.Method,
		Version:    version,
		Path:       path,
		Query:      r.URL.Query(),
		Header:     r.Header.Clone(),
		Body:       body,
		Username:   username,
		Password:   password,
		ClientCert: r.TLS != nil && len(r.TLS.PeerCertificates) > 0,
	}

	s.mu.Lock()
	s.requests = append(s.requests, req)
	handler := s.handler
	s.mu.Unlock()

	resp := handler(req)
	if resp.ContentType != "" {
		w.Header().Set("Content-Type", resp.ContentType)
	} else {
		// Without it, net/http sniffs and sets a Content-Type. Infoblox sends none for some errors (T13).
		w.Header()["Content-Type"] = nil
	}
	w.WriteHeader(resp.Status)
	_, _ = io.WriteString(w, resp.Body)
}
