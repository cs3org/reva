// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

package ocmd

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmincoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/wellknown"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/studio-b12/gowebdav"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// ocmDiscoveryServer starts a local httptest.Server that responds to
// /.well-known/ocm with a minimal OcmDiscoveryData payload advertising
// the given protocol for the given resource type.
// The caller must call server.Close() when done.
func ocmDiscoveryServer(t *testing.T, proto, resType string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		// srv.URL is not yet known when we register the handler, so we
		// build the endpoint dynamically from the request.
		endpoint := fmt.Sprintf("http://%s", r.Host)
		disco := wellknown.OcmDiscoveryData{
			Endpoint: endpoint,
			ResourceTypes: []wellknown.ResourceTypes{
				{
					Name: resType,
					Protocols: map[string]any{
						proto: "/remote.php/dav/ocm",
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(disco)
	})
	srv := httptest.NewServer(mux)
	return srv
}

// --- gateway mock ---

type sharesMockGW struct {
	gateway.GatewayAPIClient
	createResp     *ocmincoming.CreateOCMIncomingShareResponse
	rejectAccepted bool
	acceptedUser   *userpb.UserId
	recipientID    string
	createCalls    int
	created        *ocmincoming.CreateOCMIncomingShareRequest
}

func (m *sharesMockGW) IsProviderAllowed(context.Context, *ocmprovider.IsProviderAllowedRequest, ...grpc.CallOption) (*ocmprovider.IsProviderAllowedResponse, error) {
	return &ocmprovider.IsProviderAllowedResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}, nil
}

func (m *sharesMockGW) GetUser(_ context.Context, req *userpb.GetUserRequest, _ ...grpc.CallOption) (*userpb.GetUserResponse, error) {
	return &userpb.GetUserResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		User: &userpb.User{
			Id: &userpb.UserId{OpaqueId: cmp.Or(m.recipientID, req.UserId.OpaqueId), Idp: "local.example.org"},
		},
	}, nil
}

func (m *sharesMockGW) CreateOCMIncomingShare(_ context.Context, req *ocmincoming.CreateOCMIncomingShareRequest, _ ...grpc.CallOption) (*ocmincoming.CreateOCMIncomingShareResponse, error) {
	m.createCalls++
	m.created = req
	return m.createResp, nil
}

func (m *sharesMockGW) GetAcceptedUser(_ context.Context, req *invitepb.GetAcceptedUserRequest, _ ...grpc.CallOption) (*invitepb.GetAcceptedUserResponse, error) {
	code := rpc.Code_CODE_OK
	if m.rejectAccepted || (m.acceptedUser != nil && !proto.Equal(req.RemoteUserId, m.acceptedUser)) {
		code = rpc.Code_CODE_NOT_FOUND
	}
	return &invitepb.GetAcceptedUserResponse{
		Status:     &rpc.Status{Code: code},
		RemoteUser: &userpb.User{Id: req.RemoteUserId},
	}, nil
}

func initSharesHandler(t *testing.T, c *config) *sharesHandler {
	t.Helper()
	if c == nil {
		c = &config{}
	}
	c.ApplyDefaults()
	h := &sharesHandler{}
	if err := h.init(c); err != nil {
		t.Fatal(err)
	}
	return h
}

// --- tests ---

func TestCreateShareFromAcceptedSender(t *testing.T) {
	disco := ocmDiscoveryServer(t, "webdav", "file")
	defer disco.Close()
	provider := disco.Listener.Addr().String()
	h := initSharesHandler(t, &config{AllowLoopbackFederation: true})
	ordinary := &userpb.UserId{OpaqueId: "einstein", Idp: provider, Type: userpb.UserType_USER_TYPE_FEDERATED}
	issuer := &userpb.UserId{OpaqueId: "einstein@https://" + provider, Idp: provider, Type: userpb.UserType_USER_TYPE_FEDERATED}
	other := &userpb.UserId{OpaqueId: "curie@https://" + provider, Idp: provider, Type: userpb.UserType_USER_TYPE_FEDERATED}
	for _, tc := range []struct{ sender, owner *userpb.UserId }{
		{ordinary, ordinary},
		{issuer, issuer},
		{issuer, other},
	} {
		gw := &sharesMockGW{
			acceptedUser: tc.sender,
			createResp:   &ocmincoming.CreateOCMIncomingShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}},
		}
		stampGateway(gw)
		body := shareBody(provider, "file", map[string]any{
			"webdav": map[string]any{"uri": disco.URL + "/dav", "sharedSecret": "secret", "permissions": []string{"read"}},
		})
		body["shareWith"] = "marie@local.example.org@local.example.org"
		body["sender"] = tc.sender.OpaqueId + "@" + tc.sender.Idp
		body["owner"] = tc.owner.OpaqueId + "@" + tc.owner.Idp
		rr := postShare(t, h, body)
		if rr.Code != http.StatusCreated {
			t.Fatalf("sender %v: status %d, body %s", tc.sender, rr.Code, rr.Body)
		}
		if got := gw.created.GetShareWith().GetOpaqueId(); got != "marie@local.example.org" {
			t.Errorf("created recipient = %q", got)
		}
		if got := gw.created.GetSender(); !proto.Equal(got, tc.sender) {
			t.Errorf("created sender = %v, want %v", got, tc.sender)
		}
		if got := gw.created.GetOwner(); !proto.Equal(got, tc.owner) {
			t.Errorf("created owner = %v, want %v", got, tc.owner)
		}
	}
}

func TestCreateShareReturnsServerErrorForNonOKCreateStatus(t *testing.T) {
	// Start a local OCM discovery server so the discovery succeeds.
	disco := ocmDiscoveryServer(t, "webdav", "file")
	defer disco.Close()

	// The sender's Idp must equal the host:port of our local discovery server
	// so that the discovery calls it instead of the real internet.
	senderAddr := disco.Listener.Addr().String() // e.g. "127.0.0.1:54321"

	gw := &sharesMockGW{
		createResp: &ocmincoming.CreateOCMIncomingShareResponse{
			Status: &rpc.Status{
				Code:    rpc.Code_CODE_INTERNAL,
				Message: "store failed",
			},
		},
	}
	stampGateway(gw)
	h := initSharesHandler(t, &config{AllowLoopbackFederation: true})

	body, _ := json.Marshal(map[string]any{
		"shareWith":    "marie@local.example.org@Local.example.org",
		"name":         "test.txt",
		"providerId":   "provider-id",
		"owner":        "owner@https://" + senderAddr + "@" + senderAddr,
		"sender":       "einstein@" + senderAddr + "@" + senderAddr,
		"shareType":    "user",
		"resourceType": "file",
		"protocol": map[string]any{
			"webdav": map[string]any{
				"sharedSecret": "secret",
				"permissions":  []string{"read"},
				"uri":          fmt.Sprintf("http://%s/remote.php/dav/files/einstein/test.txt", senderAddr),
			},
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/ocm/shares", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.15:12345"

	rr := httptest.NewRecorder()
	h.CreateShare(rr, req)

	if gw.created.GetShareWith().GetOpaqueId() != "marie@local.example.org" || gw.created.GetSender().GetOpaqueId() != "einstein@"+senderAddr || gw.created.GetOwner().GetOpaqueId() != "owner@https://"+senderAddr {
		t.Fatalf("unexpected recipient %v, sender %v, owner %v", gw.created.GetShareWith(), gw.created.GetSender(), gw.created.GetOwner())
	}
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("CreateShare() status = %d, want %d", rr.Code, http.StatusInternalServerError)
	}
}

func TestCreateShareRejectsUsernameMatch(t *testing.T) {
	stampGateway(&sharesMockGW{recipientID: "another-user"})
	body := shareBody("peer.example", "file", map[string]any{"webdav": map[string]any{
		"sharedSecret": "secret", "permissions": []string{"read"}, "uri": "https://peer.example/dav/ocm/1",
	}})
	if rr := postShare(t, initSharesHandler(t, nil), body); rr.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", rr.Code)
	}
}

func TestMatchesAutoAccept(t *testing.T) {
	h := initSharesHandler(t, &config{AutoAcceptProviders: []string{`^Trusted\.Example\.org$`, `\.cern\.ch$`}})

	cases := map[string]bool{
		"trusted.example.org":      true,
		"data.cern.ch":             true,
		"sub.data.cern.ch":         true,
		"untrusted.example.org":    false,
		"trusted.example.org.evil": false,
		"cern.ch.evil":             false,
	}
	for domain, want := range cases {
		if got := h.matchesAutoAccept(domain); got != want {
			t.Errorf("matchesAutoAccept(%q) = %v, want %v", domain, got, want)
		}
	}

	// no configured providers -> never matches
	empty := &sharesHandler{}
	if empty.matchesAutoAccept("trusted.example.org") {
		t.Errorf("matchesAutoAccept with no providers should return false")
	}
}

func TestOCMUser(t *testing.T) {
	for _, tc := range []struct{ addr, opaque, idp string }{
		{"marie@cernbox2.docker", "marie", "cernbox2.docker"},
		{"alex@peer@peer@peer", "alex@peer@peer", "peer"},
		{"Alex@Else@PEER:8443", "Alex@Else", "peer:8443"},
		{"alex@https://peer@peer", "alex@https://peer", "peer"},
		{"alex@https://Issuer@https://PEER:8443", "alex@https://Issuer", "peer:8443"},
		{"id@http://host.docker", "id", "host.docker"},
		{"marie@CERNBox2.docker:8443", "marie", "cernbox2.docker:8443"},
		{"Marie@example.org@cernbox2.docker", "Marie@example.org", "cernbox2.docker"},
		{"4c510ada@ocis1.docker@ocis1.docker", "4c510ada@ocis1.docker", "ocis1.docker"},
		{"b1f74ec4@https://opencloud1.docker@OpenCloud1.docker", "b1f74ec4@https://opencloud1.docker", "opencloud1.docker"},
	} {
		got, err := GetUserIdFromOCMAddress(tc.addr)
		if err != nil || got.OpaqueId != tc.opaque || got.Idp != tc.idp {
			t.Errorf("%q: got %v, %v, want %s at %s", tc.addr, got, err, tc.opaque, tc.idp)
		} else if addr := FormatOCMUser(got); addr != tc.opaque+"@"+tc.idp {
			t.Errorf("format %q = %q", tc.addr, addr)
		}
	}
	for _, addr := range []string{"no-at-sign", "@peer", "a@", "a@peer/path", "a@https://", "a@https://http://peer"} {
		if _, err := GetUserIdFromOCMAddress(addr); err == nil {
			t.Errorf("accepted %q", addr)
		}
	}
}

// Each address of a share is checked before anything is looked up.
func TestCreateShareRefusesMalformedAddresses(t *testing.T) {
	stampGateway(&sharesMockGW{})
	h := initSharesHandler(t, nil)
	for _, field := range []string{"sender", "owner", "shareWith"} {
		for _, addr := range []string{
			"alice", "alice@https://http://peer.example.org", "alice@http://peer.example.org/path",
			"alice@peer.example.org/nextcloud", "alice@peer.example.org:port",
			strings.Repeat("界", 247) + "@peer:443", strings.Repeat("界", 246) + "@https://peer:443",
		} {
			body := shareBody("peer.example.org", "file", map[string]any{"webdav": map[string]any{
				"sharedSecret": "secret", "permissions": []string{"read"}, "uri": "https://peer.example.org/dav/ocm/1",
			}})
			body[field] = addr
			if rr := postShare(t, h, body); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), field) {
				t.Errorf("%s %q: got %d %s, want 400", field, addr, rr.Code, rr.Body)
			}
		}
	}
	if gatewayCalls() != 0 {
		t.Errorf("the gateway was asked %d times", gatewayCalls())
	}
}

func TestTooLargeBodyIsRefused(t *testing.T) {
	for path, tc := range map[string]struct {
		handler    http.HandlerFunc
		limit      int
		body, want string
	}{
		"/ocm/shares":          {(&sharesHandler{}).CreateShare, maxShareBody, "{}", "error reading the request body"},
		"/ocm/invite-accepted": {(&invitesHandler{}).AcceptInvite, maxRequestBody, "{}", "error reading the request body"},
		"/ocm/token":           {(&tokenHandler{}).ExchangeToken, maxRequestBody, "grant_type=other", "invalid_request"},
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body+strings.Repeat(" ", tc.limit)))
		rr := httptest.NewRecorder()
		tc.handler(rr, req)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), tc.want) {
			t.Errorf("%s: got %d %s, want 400 %s", path, rr.Code, rr.Body, tc.want)
		}
	}
}

// tlsOcmDiscoveryServer serves discovery over TLS with a self-signed cert.
func tlsOcmDiscoveryServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		disco := wellknown.OcmDiscoveryData{
			Endpoint: "https://" + r.Host,
			ResourceTypes: []wellknown.ResourceTypes{
				{Name: "file", Protocols: map[string]any{"webdav": "/remote.php/dav/ocm"}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(disco)
	})
	return httptest.NewTLSServer(mux)
}

// discovery must verify certs by default, and skip only when asked.
func TestDiscoverVerifiesTLSUnlessInsecure(t *testing.T) {
	srv := tlsOcmDiscoveryServer(t) // self-signed, https://127.0.0.1:port
	defer srv.Close()

	tests := []struct {
		name    string
		conf    config
		wantErr bool
	}{
		{
			name:    "verifies by default",
			conf:    config{AllowLoopbackFederation: true},
			wantErr: true,
		},
		{
			name: "skips when opted out",
			conf: config{
				AllowLoopbackFederation: true,
				OCMClientInsecure:       true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := initSharesHandler(t, &tt.conf)
			_, err := h.ocmClient.Discover(context.Background(), srv.URL)
			if (err != nil) != tt.wantErr {
				t.Errorf("Discover() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestSharesHandlerInitCreatesPublicOnlyClient(t *testing.T) {
	h := initSharesHandler(t, &config{})
	if h.ocmClient == nil {
		t.Fatal("init() did not store a discovery client")
	}
	const wantDefaultTimeout = 10 * time.Second
	if h.ocmClient.client.Timeout != wantDefaultTimeout {
		t.Errorf("timeout = %v, want %v", h.ocmClient.client.Timeout, wantDefaultTimeout)
	}
	tr := client.HTTPTransport(h.ocmClient.client.Transport)
	if tr == nil {
		t.Fatalf("transport: got %T, want *http.Transport or public-only wrapper", h.ocmClient.client.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("default inbound discovery client must be public-only and must not use a proxy")
	}
	if tr.TLSClientConfig == nil {
		t.Fatal("TLSClientConfig is nil")
	}
	if tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("default inbound discovery client must verify TLS")
	}
	if h.webdavTransport == nil {
		t.Fatal("init() did not store a WebDAV round tripper")
	}
	wtr := client.HTTPTransport(h.webdavTransport)
	if wtr == nil {
		t.Fatalf("transport: got %T, want *http.Transport or public-only wrapper", h.webdavTransport)
	}
	if wtr.Proxy != nil {
		t.Fatal("default inbound WebDAV round tripper must be public-only and must not use a proxy")
	}
	if wtr.TLSClientConfig == nil {
		t.Fatal("WebDAV TLSClientConfig is nil")
	}
	if wtr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("default inbound WebDAV round tripper must verify TLS")
	}
}

const (
	sharesProxyChildKey    = "OCMD_SHARES_TEST_PROXY_CHILD"
	sharesProxyAddrKey     = "OCMD_SHARES_TEST_PROXY_ADDR"
	sharesProxyTarget      = "https://192.168.1.1"
	sharesProxyCONNECTHost = "192.168.1.1:443"
)

// TestSharesHandlerInitUseEnvProxyWiring checks inbound discovery proxy
// wiring by observing CONNECT on a local 127.0.0.1:0 listener. The
// target is HTTPS RFC1918 so Go will not bypass the proxy the way it
// does for localhost. Direct discovery is rejected before a socket is
// created; the proxy case tunnels CONNECT through the local listener.
// Each case runs in a child because ProxyFromEnvironment snapshots
// HTTPS_PROXY once per process.
func TestSharesHandlerInitUseEnvProxyWiring(t *testing.T) {
	if scenario := os.Getenv(sharesProxyChildKey); scenario != "" {
		runSharesProxyChild(t, scenario)
		return
	}

	t.Run("zero config dials HTTPS non-loopback direct", func(t *testing.T) {
		spy := startCONNECTListener(t)
		runSharesProxyChildProcess(t, "direct", spy.addr())
		if seen := spy.seenRequests(); len(seen) != 0 {
			t.Fatalf("zero config observed CONNECT: %q", seen)
		}
	})

	t.Run("true config sends CONNECT through HTTPS_PROXY", func(t *testing.T) {
		spy := startCONNECTListener(t)
		runSharesProxyChildProcess(t, "proxy", spy.addr())
		want := "CONNECT " + sharesProxyCONNECTHost
		for _, got := range spy.seenRequests() {
			if got == want {
				return
			}
		}
		t.Fatalf("true config CONNECT requests = %q, want %q", spy.seenRequests(), want)
	})
}

type connectListener struct {
	ln   net.Listener
	mu   sync.Mutex
	seen []string
}

func startCONNECTListener(t *testing.T) *connectListener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &connectListener{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go s.accept()
	return s
}

func (s *connectListener) accept() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *connectListener) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	req, err := http.ReadRequest(bufio.NewReader(conn))
	if err != nil {
		return
	}
	s.mu.Lock()
	s.seen = append(s.seen, req.Method+" "+req.Host)
	s.mu.Unlock()
	_, _ = conn.Write([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n"))
}

func (s *connectListener) addr() string {
	return s.ln.Addr().String()
}

func (s *connectListener) seenRequests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.seen))
	copy(out, s.seen)
	return out
}

func sharesProxyChildEnv(scenario, proxyAddr string) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(key) {
		case "http_proxy", "https_proxy", "no_proxy", "cgi_no_proxy":
			continue
		}
		if key == sharesProxyChildKey || key == sharesProxyAddrKey {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		sharesProxyChildKey+"="+scenario,
		sharesProxyAddrKey+"="+proxyAddr,
	)
}

func runSharesProxyChildProcess(t *testing.T, scenario, proxyAddr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(
		ctx,
		os.Args[0],
		"-test.run=^TestSharesHandlerInitUseEnvProxyWiring$",
		"-test.v=true",
	)
	cmd.Env = sharesProxyChildEnv(scenario, proxyAddr)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("proxy child %s timed out: %v\n%s", scenario, err, out)
	}
	if err != nil {
		t.Fatalf("proxy child %s failed: %v\n%s", scenario, err, out)
	}
}

func runSharesProxyChild(t *testing.T, scenario string) {
	t.Helper()
	proxyAddr := os.Getenv(sharesProxyAddrKey)
	if proxyAddr == "" {
		t.Fatal("child missing " + sharesProxyAddrKey)
	}
	t.Setenv("HTTPS_PROXY", "http://"+proxyAddr)

	conf := &config{}
	switch scenario {
	case "direct":
		// Zero config keeps Proxy nil, so HTTPS_PROXY must not CONNECT.
	case "proxy":
		// AllowLoopbackFederation is required so Control accepts the
		// 127.0.0.1 proxy hop; otherwise CONNECT never reaches the listener.
		conf = &config{
			OCMClientUseEnvProxy:    true,
			AllowLoopbackFederation: true,
		}
	default:
		t.Fatalf("unknown child scenario %q", scenario)
	}

	h := initSharesHandler(t, conf)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := h.ocmClient.Discover(ctx, sharesProxyTarget)
	if scenario == "direct" && !errors.Is(err, client.ErrPolicyViolation) {
		t.Fatalf("zero config error = %v, want ErrPolicyViolation", err)
	}
	if scenario == "proxy" && errors.Is(err, client.ErrPolicyViolation) {
		t.Fatalf("true config denied the proxy hop: %v", err)
	}
}

func TestDiscoverOcmLoopbackPolicy(t *testing.T) {
	srv := ocmDiscoveryServer(t, "webdav", "file")
	defer srv.Close()

	tests := []struct {
		name    string
		conf    config
		wantErr bool
	}{
		{name: "fails by default", wantErr: true},
		{
			name: "succeeds with allow_loopback_federation",
			conf: config{AllowLoopbackFederation: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := initSharesHandler(t, &tt.conf)
			d, err := h.ocmClient.Discover(context.Background(), srv.URL)
			if (err != nil) != tt.wantErr {
				t.Errorf("Discover() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if !errors.Is(err, client.ErrPolicyViolation) {
					t.Errorf("Discover() error = %v, want ErrPolicyViolation", err)
				}
				return
			}
			if err != nil {
				return
			}
			if len(d.ResourceTypes) == 0 {
				t.Fatal("expected advertised resource types")
			}
			if d.Endpoint == "" {
				t.Fatal("expected discovery endpoint")
			}
		})
	}
}

func TestDiscoverOcmMalformedReturnsDecodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()

	h := initSharesHandler(t, &config{AllowLoopbackFederation: true})
	_, err := h.ocmClient.Discover(context.Background(), srv.URL)
	if err == nil {
		t.Fatal("expected discovery decode error")
	}
	if _, ok := err.(errtypes.InternalError); !ok {
		t.Errorf("error type = %T, want errtypes.InternalError", err)
	}
	if !strings.Contains(err.Error(), "Invalid payload on OCM discovery") {
		t.Errorf("error = %v, want Invalid payload on OCM discovery", err)
	}
}

func TestCreateShareUnauthorizedSenderFailsBeforeDiscovery(t *testing.T) {
	var hits int
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		hits++
		endpoint := fmt.Sprintf("http://%s", r.Host)
		disco := wellknown.OcmDiscoveryData{
			Endpoint: endpoint,
			ResourceTypes: []wellknown.ResourceTypes{
				{
					Name: "file",
					Protocols: map[string]any{
						"webdav": "/remote.php/dav/ocm",
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(disco)
	})
	disco := httptest.NewServer(mux)
	defer disco.Close()

	senderAddr := disco.Listener.Addr().String()
	stampGateway(&sharesMockGW{rejectAccepted: true})
	h := initSharesHandler(t, &config{AllowLoopbackFederation: true})

	body, _ := json.Marshal(map[string]any{
		"shareWith":    "marie@local.example.org",
		"name":         "test.txt",
		"providerId":   "provider-id",
		"owner":        fmt.Sprintf("einstein@%s", senderAddr),
		"sender":       fmt.Sprintf("einstein@%s", senderAddr),
		"shareType":    "user",
		"resourceType": "file",
		"protocol": map[string]any{
			"webdav": map[string]any{
				"sharedSecret": "secret",
				"permissions":  []string{"read"},
				"uri":          fmt.Sprintf("http://%s/remote.php/dav/files/einstein/test.txt", senderAddr),
			},
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/ocm/shares", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.15:12345"

	rr := httptest.NewRecorder()
	h.CreateShare(rr, req)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("CreateShare() status = %d, want %d", rr.Code, http.StatusForbidden)
	}
	if hits != 0 {
		t.Fatalf("discovery hits = %d, want 0 (acceptance gate must run first)", hits)
	}
}

func TestSharesHandlerInitRespectsExplicitTimeout(t *testing.T) {
	h := initSharesHandler(t, &config{OCMClientTimeout: 3})
	if h.ocmClient.client.Timeout != 3*time.Second {
		t.Errorf("timeout = %v, want %v", h.ocmClient.client.Timeout, 3*time.Second)
	}
}

func TestConfigApplyDefaultsOCMClientTimeout(t *testing.T) {
	var c config
	c.ApplyDefaults()
	if c.OCMClientTimeout != 10 {
		t.Errorf("default timeout = %d, want 10", c.OCMClientTimeout)
	}
	c.OCMClientTimeout = 7
	c.ApplyDefaults()
	if c.OCMClientTimeout != 7 {
		t.Errorf("explicit timeout = %d, want 7 (default must not overwrite)", c.OCMClientTimeout)
	}
}

// dialOCMTransport dials the address through the real guarded transport; the
// guard admits allowed private ranges, so the dial proceeds to the network
// layer, which is expected to fail with a non-policy net.Error
// (timeout/refused/unreachable) for this unlikely destination.
func dialOCMTransport(t *testing.T, h *sharesHandler, address string) error {
	t.Helper()
	tr := client.HTTPTransport(h.ocmClient.client.Transport)
	if tr == nil {
		t.Fatalf("transport: got %T, want *http.Transport or public-only wrapper", h.ocmClient.client.Transport)
	}
	if tr.DialContext == nil {
		t.Fatal("inbound discovery transport must install a guarded DialContext")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	conn, err := tr.DialContext(ctx, "tcp", address)
	if conn != nil {
		_ = conn.Close()
	}
	return err
}

// TestOcmServiceAllowedFederationCIDRs drives the native config map through
// service New so decode and init failures both propagate before the router is
// served. gatewaysvc is set so the required-field validator passes and the
// CIDR parse path is reached for the malformed/mixed cases.
func TestOcmServiceAllowedFederationCIDRs(t *testing.T) {
	tests := []struct {
		name      string
		cidrs     any
		setKey    bool
		wantErr   bool
		wantParse bool
	}{
		{name: "absent key succeeds", setKey: false, wantErr: false},
		{name: "empty list succeeds", cidrs: []any{}, setKey: true, wantErr: false},
		{name: "valid ipv4 succeeds", cidrs: []any{"10.197.228.0/24"}, setKey: true, wantErr: false},
		{name: "valid ula succeeds", cidrs: []any{"fd42:8c6d:7a10:23::/64"}, setKey: true, wantErr: false},
		{name: "valid ipv4 and ula succeeds", cidrs: []any{"10.197.228.0/24", "fd42:8c6d:7a10:23::/64"}, setKey: true, wantErr: false},
		{name: "scalar instead of list fails decode", cidrs: "10.0.0.0/8", setKey: true, wantErr: true},
		{name: "wrong element type fails decode", cidrs: []any{"10.0.0.0/8", 5}, setKey: true, wantErr: true},
		{name: "malformed cidr fails init", cidrs: []any{"not-a-cidr"}, setKey: true, wantErr: true, wantParse: true},
		{name: "public cidr fails init", cidrs: []any{"8.8.8.0/24"}, setKey: true, wantErr: true, wantParse: true},
		{name: "mixed valid invalid fails init atomically", cidrs: []any{"10.0.0.0/8", "8.8.8.0/24"}, setKey: true, wantErr: true, wantParse: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// gatewaysvc satisfies the required-field validator; token_managers
			// lets the token handler init succeed so success cases pass full New
			// and CIDR parse failures still surface from sharesHandler.init, which
			// runs first in routerInit.
			m := map[string]any{
				"gatewaysvc": "localhost:9100",
				"endpoint":   "https://cernbox.example.org",
				"token_managers": map[string]any{
					"jwt": map[string]any{"secret": "ocm-test-jwt-secret"},
				},
			}
			if tt.setKey {
				m["allowed_federation_cidrs"] = tt.cidrs
			}
			svc, err := New(context.Background(), m)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("New() error = nil, want error")
				}
				if svc != nil {
					t.Fatalf("New() returned a service on error")
				}
				if tt.wantParse && !strings.Contains(err.Error(), "invalid federation CIDR") {
					t.Errorf("error = %v, want it to wrap the parser failure", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}
			if svc == nil {
				t.Fatal("New() returned nil service")
			}
		})
	}
}

// TestSharesHandlerInitDefaultDeniesPrivateDestinations confirms the stored
// inbound discovery client refuses RFC 1918 and ULA destinations by default.
func TestSharesHandlerInitDefaultDeniesPrivateDestinations(t *testing.T) {
	h := initSharesHandler(t, &config{})
	for _, addr := range []string{"10.0.0.5:9", "192.168.1.1:9", "172.16.5.4:9", "[fd00::1]:9"} {
		err := dialOCMTransport(t, h, addr)
		if !errors.Is(err, client.ErrPolicyViolation) {
			t.Errorf("default dial %q = %v, want ErrPolicyViolation", addr, err)
		}
	}
}

// TestSharesHandlerInitAllowedFederationCIDRsReachTransport confirms the parsed
// exception reaches the real guarded transport: configured private ranges pass
// the guard, while unrelated private ranges stay denied.
func TestSharesHandlerInitAllowedFederationCIDRsReachTransport(t *testing.T) {
	h := initSharesHandler(t, &config{
		AllowedFederationCIDRs: []string{"10.50.0.0/16", "fd42:8c6d:7a10:23::/64"},
	})
	// Configured private ranges are admitted past the guard, then the dial
	// proceeds to the network layer and must fail with a non-policy net.Error
	// (timeout/refused/unreachable). A nil error (successful handshake) must
	// FAIL: it would mean the guard admitted AND a real service answered on
	// this unlikely destination. A non-policy net.Error PASSes (guard admitted,
	// network failed - expected).
	for _, addr := range []string{"10.50.1.1:9", "[fd42:8c6d:7a10:23::1]:9"} {
		err := dialOCMTransport(t, h, addr)
		if err == nil {
			t.Fatalf("configured CIDR dial %q = nil; want a non-policy net.Error (guard admitted, network failed)", addr)
		}
		if errors.Is(err, client.ErrPolicyViolation) {
			t.Fatalf("configured CIDR dial %q = %v; want it to pass the guard (non-policy net.Error)", addr, err)
		}
	}
	// Unrelated private ranges stay denied even with a configured exception.
	for _, addr := range []string{"10.9.9.9:9", "192.168.1.1:9", "172.16.5.4:9", "[fd00::1]:9"} {
		err := dialOCMTransport(t, h, addr)
		if !errors.Is(err, client.ErrPolicyViolation) {
			t.Errorf("unrelated private dial %q = %v, want ErrPolicyViolation", addr, err)
		}
	}
}

func webDAVPropfindXML(isDir bool) string {
	resourceType := "<d:resourcetype/>"
	if isDir {
		resourceType = `<d:resourcetype><d:collection/></d:resourcetype>`
	}
	return `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:">
  <d:response>
    <d:href>/</d:href>
    <d:propstat>
      <d:prop>
        <d:displayname>item</d:displayname>
        ` + resourceType + `
        <d:getcontentlength>1</d:getcontentlength>
        <d:getcontenttype>text/plain</d:getcontenttype>
        <d:getetag>"e"</d:getetag>
        <d:getlastmodified>Mon, 01 Jan 2024 00:00:00 GMT</d:getlastmodified>
      </d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
</d:multistatus>`
}

func writeWebDAVPropfind(w http.ResponseWriter, isDir bool) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write([]byte(webDAVPropfindXML(isDir)))
}

func discoveryAndDAVServer(t *testing.T, discoHits, davHits *int, isDir bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		if discoHits != nil {
			*discoHits++
		}
		disco := wellknown.OcmDiscoveryData{
			Endpoint: fmt.Sprintf("http://%s", r.Host),
			ResourceTypes: []wellknown.ResourceTypes{
				{Name: "file", Protocols: map[string]any{"webdav": "/public.php/webdav/"}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(disco)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			http.NotFound(w, r)
			return
		}
		if davHits != nil {
			*davHits++
		}
		writeWebDAVPropfind(w, isDir)
	})
	return httptest.NewServer(mux)
}

func TestLegacyWebDAVStatPublicOnlyPolicy(t *testing.T) {
	t.Run("rejects loopback by default before the server receives a request", func(t *testing.T) {
		var hits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			writeWebDAVPropfind(w, false)
		}))
		defer srv.Close()

		h := initSharesHandler(t, &config{})
		c := gowebdav.NewClient(srv.URL, "", "")
		c.SetTransport(h.webdavTransport)
		_, err := c.Stat("")
		if err == nil {
			t.Fatal("expected Stat to refuse loopback")
		}
		if !errors.Is(err, client.ErrPolicyViolation) {
			t.Errorf("Stat() error = %v, want ErrPolicyViolation", err)
		}
		if hits != 0 {
			t.Fatalf("server hits = %d, want 0", hits)
		}
	})

	t.Run("succeeds with allow_loopback_federation", func(t *testing.T) {
		var hits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			writeWebDAVPropfind(w, false)
		}))
		defer srv.Close()

		h := initSharesHandler(t, &config{AllowLoopbackFederation: true})
		c := gowebdav.NewClient(srv.URL, "", "")
		c.SetTransport(h.webdavTransport)
		info, err := c.Stat("")
		if err != nil {
			t.Fatalf("Stat() error = %v", err)
		}
		if info.IsDir() {
			t.Fatal("expected a file resource")
		}
		if hits == 0 {
			t.Fatal("expected the WebDAV server to receive Stat")
		}
	})

	t.Run("allow_loopback_federation does not permit RFC1918", func(t *testing.T) {
		h := initSharesHandler(t, &config{AllowLoopbackFederation: true})
		c := gowebdav.NewClient("https://192.168.1.1:9/", "", "")
		c.SetTransport(h.webdavTransport)
		_, err := c.Stat("")
		if err == nil {
			t.Fatal("expected Stat to refuse RFC1918")
		}
		if !errors.Is(err, client.ErrPolicyViolation) {
			t.Fatalf("Stat() error = %v, want ErrPolicyViolation", err)
		}
		got := err.Error()
		if !strings.Contains(got, "non-public address") {
			t.Errorf("Stat() error = %q, want non-public address", got)
		}
		if !strings.Contains(got, "192.168.1.1:9") {
			t.Errorf("Stat() error = %q, want 192.168.1.1:9", got)
		}
		if strings.Contains(got, "refusing scheme") {
			t.Errorf("Stat() error = %q, must not contain refusing scheme", got)
		}
	})
}

func TestGowebDAVPublicOnlyTransportRejectsHTTPSDowngrade(t *testing.T) {
	var httpHits int
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits++
		writeWebDAVPropfind(w, false)
	}))
	defer httpSrv.Close()

	var tlsHits int
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tlsHits++
		http.Redirect(w, r, httpSrv.URL, http.StatusFound)
	}))
	defer tlsSrv.Close()

	c := gowebdav.NewClient(tlsSrv.URL, "", "")
	c.SetTransport(client.NewPublicOnlyRoundTripper(client.TransportConfig{
		Timeout:       5 * time.Second,
		Insecure:      true,
		AllowLoopback: true,
	}))
	_, err := c.Stat("")
	if !errors.Is(err, client.ErrPolicyViolation) {
		t.Fatalf("Stat() error = %v, want ErrPolicyViolation", err)
	}
	if !strings.Contains(err.Error(), "refusing http redirect") {
		t.Errorf("Stat() error = %q, want refusing http redirect", err)
	}
	if tlsHits < 1 {
		t.Fatalf("tls requests = %d, want at least 1", tlsHits)
	}
	if httpHits != 0 {
		t.Fatalf("http requests = %d, want 0", httpHits)
	}
}

func TestCreateShareReadsOnlyTheNewForm(t *testing.T) {
	const secret = "incoming-create-share-secret"
	tests := []struct {
		name     string
		protocol map[string]any
		want     int
	}{
		{"relative uri", map[string]any{"webdav": map[string]any{"uri": "item", "sharedSecret": secret, "permissions": []string{"read"}}}, http.StatusCreated},
		{"no uri", map[string]any{"webdav": map[string]any{"sharedSecret": secret, "permissions": []string{"read"}}}, http.StatusBadRequest},
		{"OCM 1.0", map[string]any{"name": "webdav", "options": map[string]any{"sharedSecret": secret}}, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := ocmDiscoveryServer(t, "webdav", "file")
			defer srv.Close()
			gw := &sharesMockGW{createResp: &ocmincoming.CreateOCMIncomingShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}}
			stampGateway(gw)

			var logs bytes.Buffer
			rr := postShareLogged(t, initSharesHandler(t, &config{AllowLoopbackFederation: true}), shareBody(srv.Listener.Addr().String(), "file", tt.protocol), &logs)
			if rr.Code != tt.want {
				t.Fatalf("CreateShare() status = %d, want %d", rr.Code, tt.want)
			}
			if stored := gw.createCalls == 1; stored != (tt.want == http.StatusCreated) {
				t.Errorf("stored = %v with status %d", stored, rr.Code)
			}
			if strings.Contains(rr.Body.String(), secret) {
				t.Errorf("answer contains the secret: %s", rr.Body)
			}
			if rr.Code == http.StatusCreated && (strings.Contains(logs.String(), secret) || !strings.Contains(logs.String(), secretLogPlaceholder)) {
				t.Errorf("secret not masked in the log: %s", logs.String())
			}
			if got := rr.Result().Header.Get("Content-Type"); rr.Code == http.StatusCreated && got != "application/json" {
				t.Errorf("CreateShare() Content-Type = %q, want application/json", got)
			}
		})
	}
}

func TestCreateShareAsksIfFileIsFolder(t *testing.T) {
	const file, folder = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE, ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER
	webdav := func(uri string, requirements ...string) map[string]any {
		return map[string]any{"webdav": map[string]any{
			"uri": uri, "sharedSecret": "secret", "permissions": []string{"read"}, "requirements": requirements,
		}}
	}
	const nextcloud = "/public.php/webdav/"
	tests := []struct {
		name     string
		protocol map[string]any
		isDir    bool
		noAnswer bool
		cutOff   bool
		redirect bool
		wantAsks int
		want     ocm.SharedResourceType
	}{
		{name: "folder", protocol: webdav(nextcloud), isDir: true, wantAsks: 1, want: folder},
		{name: "file", protocol: webdav(nextcloud), wantAsks: 1, want: file},
		{name: "no answer in time", protocol: webdav(nextcloud), isDir: true, noAnswer: true, wantAsks: 1, want: file},
		{name: "answer cut off", protocol: webdav(nextcloud), isDir: true, cutOff: true, wantAsks: 1, want: file},
		{name: "redirect is not followed", protocol: webdav(nextcloud), isDir: true, redirect: true, wantAsks: 1, want: file},
		{name: "not Nextcloud", protocol: webdav("item"), isDir: true, want: file},
		{name: "with requirements", protocol: webdav(nextcloud, "must-exchange-token"), isDir: true, want: file},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := discoveryAndDAVServer(t, nil, nil, tt.isDir)
			defer srv.Close()
			h := initSharesHandler(t, &config{AllowLoopbackFederation: true})
			base, asks := h.webdavTransport, 0
			h.webdavTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				asks++
				if user, _, _ := r.BasicAuth(); user != "secret" {
					t.Errorf("login = %q, want the shared secret", user)
				}
				// Only a request with a limit runs out of time, so the test doesn't have to wait for it.
				if limit, ok := r.Context().Deadline(); tt.noAnswer && ok && time.Until(limit) <= 3*time.Second {
					return nil, context.DeadlineExceeded
				}
				if tt.cutOff {
					return &http.Response{StatusCode: http.StatusMultiStatus, Body: http.NoBody}, nil
				}
				if tt.redirect {
					return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"/elsewhere"}}, Body: http.NoBody}, nil
				}
				return base.RoundTrip(r)
			})
			gw := &sharesMockGW{createResp: &ocmincoming.CreateOCMIncomingShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}}
			stampGateway(gw)

			if rr := postShare(t, h, shareBody(srv.Listener.Addr().String(), "file", tt.protocol)); rr.Code != http.StatusCreated {
				t.Fatalf("CreateShare() status = %d, want %d", rr.Code, http.StatusCreated)
			}
			if got := gw.created.SharedResourceType; got != tt.want {
				t.Errorf("stored type = %v, want %v", got, tt.want)
			}
			if asks != tt.wantAsks {
				t.Errorf("requests = %d, want %d", asks, tt.wantAsks)
			}
		})
	}
}

// TestSharesHandlerOCMAndWebDAVShareParsedPolicy checks that inbound discovery
// and the legacy WebDAV probe admit and deny the same private ranges.
func TestSharesHandlerOCMAndWebDAVShareParsedPolicy(t *testing.T) {
	h := initSharesHandler(t, &config{
		AllowedFederationCIDRs: []string{"10.50.0.0/16", "fd42:8c6d:7a10:23::/64"},
	})
	admitted := []string{"10.50.1.1:9", "[fd42:8c6d:7a10:23::1]:9"}
	denied := []string{"10.9.9.9:9", "192.168.1.1:9", "[fd00::1]:9"}
	for _, addr := range admitted {
		err := dialOCMTransport(t, h, addr)
		if err == nil || errors.Is(err, client.ErrPolicyViolation) {
			t.Fatalf("discovery dial %q = %v; want a non-policy network error", addr, err)
		}
		err = dialSharesRoundTripper(t, h.webdavTransport, addr)
		if err == nil || errors.Is(err, client.ErrPolicyViolation) {
			t.Fatalf("webdav dial %q = %v; want a non-policy network error", addr, err)
		}
	}
	for _, addr := range denied {
		if err := dialOCMTransport(t, h, addr); !errors.Is(err, client.ErrPolicyViolation) {
			t.Errorf("discovery dial %q = %v, want ErrPolicyViolation", addr, err)
		}
		if err := dialSharesRoundTripper(t, h.webdavTransport, addr); !errors.Is(err, client.ErrPolicyViolation) {
			t.Errorf("webdav dial %q = %v, want ErrPolicyViolation", addr, err)
		}
	}
}

func dialSharesRoundTripper(t *testing.T, rt http.RoundTripper, address string) error {
	t.Helper()
	tr := client.HTTPTransport(rt)
	if tr == nil {
		t.Fatalf("transport: got %T, want *http.Transport or public-only wrapper", rt)
	}
	if tr.DialContext == nil {
		t.Fatal("transport must install a guarded DialContext")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	conn, err := tr.DialContext(ctx, "tcp", address)
	if conn != nil {
		_ = conn.Close()
	}
	return err
}

// TestSharesHandlerOCMAndWebDAVSchemeAndRedirect checks that configured
// ranges do not open an HTTP exception, and that OCM literal redirects use
// the same admit and deny decisions as the legacy WebDAV dial guard.
func TestSharesHandlerOCMAndWebDAVSchemeAndRedirect(t *testing.T) {
	h := initSharesHandler(t, &config{
		AllowedFederationCIDRs: []string{"10.50.0.0/16", "fd42:8c6d:7a10:23::/64"},
	})
	if h.ocmClient.client.CheckRedirect == nil {
		t.Fatal("OCM client must install CheckRedirect")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := h.ocmClient.Discover(ctx, "http://10.50.1.1:9")
	assertSharesPolicyText(t, "discovery http in range", err, "refusing scheme")
	_, err = h.ocmClient.Discover(ctx, "http://127.0.0.1:9")
	assertSharesPolicyText(t, "discovery http loopback", err, "refusing scheme")

	dav := gowebdav.NewClient("http://10.50.1.1:9/", "", "")
	dav.SetTransport(h.webdavTransport)
	_, err = dav.Stat("")
	assertSharesPolicyText(t, "webdav http in range", err, "refusing scheme")

	ulaReq, err := http.NewRequest(http.MethodGet, "http://[fd42:8c6d:7a10:23::1]/", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.webdavTransport.RoundTrip(ulaReq)
	assertSharesPolicyText(t, "webdav http ula", err, "refusing scheme")

	allowed := []string{
		"https://10.50.1.1/",
		"https://[fd42:8c6d:7a10:23::1]/",
		"https://[::ffff:10.50.1.1]/",
		"https://[64:ff9b::a32:101]/",
	}
	denied := []string{
		"https://192.168.1.1/",
		"https://[fd00::1]/",
		"https://[::ffff:192.168.1.1]/",
		"http://10.50.1.1/next",
		"https://[fd42:8c6d:7a10:23::1%25eth0]/",
	}
	for _, raw := range allowed {
		assertSharesRedirect(t, h, raw, false)
	}
	for _, raw := range denied {
		assertSharesRedirect(t, h, raw, true)
	}

	zoned := "[fd42:8c6d:7a10:23::1%eth0]:9"
	if err = dialOCMTransport(t, h, zoned); !errors.Is(err, client.ErrPolicyViolation) {
		t.Errorf("discovery dial %q = %v, want ErrPolicyViolation", zoned, err)
	}
	if err = dialSharesRoundTripper(t, h.webdavTransport, zoned); !errors.Is(err, client.ErrPolicyViolation) {
		t.Errorf("webdav dial %q = %v, want ErrPolicyViolation", zoned, err)
	}
}

func TestSharesHandlerOCMAndWebDAVLiveRedirect(t *testing.T) {
	h := initSharesHandler(t, &config{
		AllowedFederationCIDRs:  []string{"10.50.0.0/16"},
		AllowLoopbackFederation: true,
		OCMClientInsecure:       true,
		OCMClientTimeout:        1,
	})

	t.Run("http inside CIDR", func(t *testing.T) {
		var hits int
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			http.Redirect(w, r, "http://10.50.1.1/ocm", http.StatusFound)
		}))
		defer tlsSrv.Close()

		assertSharesLiveRedirect(t, h, tlsSrv.URL, "refusing")
		if hits < 2 {
			t.Fatalf("tls hits = %d, want at least 2", hits)
		}
	})

	t.Run("https outside CIDR", func(t *testing.T) {
		var hits int
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			http.Redirect(w, r, "https://192.168.9.9:9/ocm", http.StatusFound)
		}))
		defer tlsSrv.Close()

		assertSharesLiveRedirect(t, h, tlsSrv.URL, "192.168.9.9")
		if hits < 2 {
			t.Fatalf("tls hits = %d, want at least 2", hits)
		}
	})
}

func assertSharesPolicyText(t *testing.T, op string, err error, text string) {
	t.Helper()
	if !errors.Is(err, client.ErrPolicyViolation) {
		t.Fatalf("%s = %v, want ErrPolicyViolation", op, err)
	}
	if !strings.Contains(err.Error(), text) {
		t.Fatalf("%s = %q, want substring %q", op, err, text)
	}
}

func assertSharesRedirect(t *testing.T, h *sharesHandler, rawURL string, wantErr bool) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("NewRequest(%q): %v", rawURL, err)
	}
	via := []*http.Request{mustSharesRequest(t, "https://example.com/")}
	err = h.ocmClient.client.CheckRedirect(req, via)
	if (err != nil) != wantErr {
		t.Fatalf("CheckRedirect(%q) error = %v, wantErr %v", rawURL, err, wantErr)
	}
	if wantErr && !errors.Is(err, client.ErrPolicyViolation) {
		t.Fatalf("CheckRedirect(%q) error = %v, want ErrPolicyViolation", rawURL, err)
	}
}

func assertSharesLiveRedirect(t *testing.T, h *sharesHandler, rawURL, text string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL+"/.well-known/ocm", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.ocmClient.client.Do(req)
	assertSharesPolicyText(t, "ocm redirect", err, text)

	dav := gowebdav.NewClient(rawURL, "", "")
	dav.SetTransport(h.webdavTransport)
	_, err = dav.Stat("")
	assertSharesPolicyText(t, "webdav redirect", err, text)
}

func mustSharesRequest(t *testing.T, rawURL string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("NewRequest(%q): %v", rawURL, err)
	}
	return req
}

func TestCreateShareRejectsUnsignedFromSigningServer(t *testing.T) {
	remote := signingServer(t, newSigningKey(t))
	defer remote.Close()
	senderAddr := remote.Listener.Addr().String()

	stampGateway(&sharesMockGW{
		createResp: &ocmincoming.CreateOCMIncomingShareResponse{
			Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		},
	})
	h := initSharesHandler(t, &config{AllowLoopbackFederation: true})

	body, _ := json.Marshal(map[string]any{
		"shareWith":    "marie@local.example.org",
		"name":         "test.txt",
		"providerId":   "provider-id",
		"owner":        fmt.Sprintf("einstein@%s", senderAddr),
		"sender":       fmt.Sprintf("einstein@%s", senderAddr),
		"shareType":    "user",
		"resourceType": "file",
		"protocol": map[string]any{
			"webdav": map[string]any{
				"sharedSecret": "secret",
				"permissions":  []string{"read"},
				"uri":          fmt.Sprintf("http://%s/remote.php/dav/files/einstein/test.txt", senderAddr),
			},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/ocm/shares", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.15:12345"

	rr := httptest.NewRecorder()
	h.CreateShare(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("CreateShare() status = %d, want %d", rr.Code, http.StatusUnauthorized)
	}
}
