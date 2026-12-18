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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/cs3org/reva/v3/pkg/ocm/httpsig"
	"github.com/rs/zerolog"
)

var proxyEnvKeys = []string{
	"HTTP_PROXY",
	"HTTPS_PROXY",
	"NO_PROXY",
	"http_proxy",
	"https_proxy",
	"no_proxy",
}

func TestMain(m *testing.M) {
	for _, key := range proxyEnvKeys {
		_ = os.Unsetenv(key)
	}
	os.Exit(m.Run())
}

func TestExchangeTokenSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Fatalf("token request used a query: %s", r.URL.RawQuery)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		form := string(body)
		if !strings.Contains(form, "grant_type=authorization_code") ||
			!strings.Contains(form, "code=code123") ||
			!strings.Contains(form, "client_id=client1") {
			t.Fatalf("form body %s", form)
		}
		if r.PostForm.Get("grant_type") != "authorization_code" ||
			r.PostForm.Get("code") != "code123" ||
			r.PostForm.Get("client_id") != "client1" {
			t.Fatalf(
				"form values grant_type=%q code=%q client_id=%q",
				r.PostForm.Get("grant_type"),
				r.PostForm.Get("code"),
				r.PostForm.Get("client_id"),
			)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "jwt-tok",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	tok, exp, err := c.ExchangeToken(context.Background(), srv.URL, "code123", "client1", newSigningKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if tok != "jwt-tok" {
		t.Errorf("access_token: got %q, want jwt-tok", tok)
	}
	if exp != 3600 {
		t.Errorf("expires_in: got %d, want 3600", exp)
	}
}

func TestExchangeTokenInvalidGrant(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
	}))
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	_, _, err := c.ExchangeToken(context.Background(), srv.URL, "bad-code", "", newSigningKey(t))
	if err == nil {
		t.Fatal("expected error for invalid_grant")
	}
	if _, ok := err.(errtypes.InvalidCredentials); !ok {
		t.Errorf("expected InvalidCredentials, got %T: %v", err, err)
	}
}

func TestExchangeTokenUnsupportedGrantType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "unsupported_grant_type"})
	}))
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	_, _, err := c.ExchangeToken(context.Background(), srv.URL, "code", "", newSigningKey(t))
	if err == nil {
		t.Fatal("expected error for unsupported_grant_type")
	}
	if _, ok := err.(errtypes.InternalError); !ok {
		t.Errorf("expected InternalError, got %T: %v", err, err)
	}
}

func TestExchangeTokenForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	_, _, err := c.ExchangeToken(context.Background(), srv.URL, "code", "", newSigningKey(t))
	if err == nil {
		t.Fatal("expected error for 403")
	}
	if _, ok := err.(errtypes.PermissionDenied); !ok {
		t.Errorf("expected PermissionDenied, got %T: %v", err, err)
	}
}

func TestExchangeTokenUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	_, _, err := c.ExchangeToken(context.Background(), srv.URL, "code", "", newSigningKey(t))
	if err == nil {
		t.Fatal("expected error for 401")
	}
	if _, ok := err.(errtypes.PermissionDenied); !ok {
		t.Errorf("expected PermissionDenied, got %T: %v", err, err)
	}
}

func TestExchangeTokenServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	_, _, err := c.ExchangeToken(context.Background(), srv.URL, "code", "", newSigningKey(t))
	if err == nil {
		t.Fatal("expected error for 500")
	}
	if _, ok := err.(errtypes.InternalError); !ok {
		t.Errorf("expected InternalError, got %T: %v", err, err)
	}
}

func TestExchangeTokenMissingAccessToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token_type": "Bearer",
			"expires_in": 3600,
		})
	}))
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	_, _, err := c.ExchangeToken(context.Background(), srv.URL, "code", "", newSigningKey(t))
	if err == nil {
		t.Fatal("expected error for missing access_token")
	}
	if _, ok := err.(errtypes.InternalError); !ok {
		t.Errorf("expected InternalError, got %T: %v", err, err)
	}
}

func TestExchangeTokenMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	_, _, err := c.ExchangeToken(context.Background(), srv.URL, "code", "", newSigningKey(t))
	if err == nil {
		t.Fatal("expected error for malformed JSON response")
	}
	var internal errtypes.InternalError
	if !errors.As(err, &internal) {
		t.Fatalf("expected InternalError, got %T: %v", err, err)
	}
	if strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "not json") {
		t.Fatalf("decode error leaked remote material: %v", err)
	}
}

func TestExchangeTokenTransportAndConstructionOmitRemoteMaterial(t *testing.T) {
	const endpoint = "https://token.example/ocm/token"
	const code = "code-secret"
	c := &OCMClient{client: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial " + endpoint + " " + code)
	})}}
	_, _, err := c.ExchangeToken(context.Background(), endpoint, code, "client", newSigningKey(t))
	if err == nil {
		t.Fatal("expected transport error")
	}
	var internal errtypes.InternalError
	if !errors.As(err, &internal) {
		t.Fatalf("expected InternalError, got %T: %v", err, err)
	}
	if strings.Contains(err.Error(), endpoint) || strings.Contains(err.Error(), code) {
		t.Fatalf("transport error leaked remote material: %v", err)
	}

	_, _, err = c.ExchangeToken(context.Background(), "http://[::1", code, "client", newSigningKey(t))
	if err == nil {
		t.Fatal("expected construction error")
	}
	if !errors.As(err, &internal) {
		t.Fatalf("expected InternalError, got %T: %v", err, err)
	}
	if strings.Contains(err.Error(), code) || strings.Contains(err.Error(), "[::1") {
		t.Fatalf("construction error leaked remote material: %v", err)
	}
}

func TestExchangeTokenPolicyFailureIsSafe(t *testing.T) {
	const endpoint = "https://10.9.9.9:9/ocm/token"
	const code = "code-secret"
	const marker = "ENDPOINT-MARKER"
	c := &OCMClient{client: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{
			Op:  "Post",
			URL: endpoint,
			Err: fmt.Errorf("%s %s: %w", marker, code, client.ErrPolicyViolation),
		}
	})}}
	tok, ttl, err := c.ExchangeToken(
		context.Background(),
		endpoint,
		code,
		"client",
		newSigningKey(t),
	)
	if err == nil {
		t.Fatal("expected policy error")
	}
	if tok != "" || ttl != 0 {
		t.Fatalf("token %q ttl %d, want empty token and zero ttl", tok, ttl)
	}
	if !errors.Is(err, client.ErrPolicyViolation) {
		t.Fatalf("error = %v, want ErrPolicyViolation", err)
	}
	var internal errtypes.InternalError
	if !errors.As(err, &internal) || string(internal) != "token exchange request failed" {
		t.Fatalf("error = %v (%T), want InternalError %q", err, err, "token exchange request failed")
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		t.Fatalf("retained url.Error: %v", err)
	}
	got := err.Error()
	if strings.Contains(got, endpoint) || strings.Contains(got, code) || strings.Contains(got, marker) {
		t.Fatalf("policy error leaked remote material: %v", err)
	}
}

type markerReadCloser struct {
	err    error
	closed bool
}

func (b *markerReadCloser) Read([]byte) (int, error) {
	return 0, b.err
}

func (b *markerReadCloser) Close() error {
	b.closed = true
	return nil
}

func TestExchangeTokenReadErrorsAreSafe(t *testing.T) {
	const endpoint = "https://token.example/ocm/token"
	const code = "code-secret"
	const marker = "BODY-MARKER"
	tests := []struct {
		name    string
		status  int
		message string
	}{
		{
			name:    "http 200",
			status:  http.StatusOK,
			message: "token exchange response could not be decoded",
		},
		{
			name:    "http 400",
			status:  http.StatusBadRequest,
			message: "token exchange response could not be read",
		},
		{
			name:    "http 500",
			status:  http.StatusInternalServerError,
			message: "token exchange response could not be read",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &markerReadCloser{
				err: fmt.Errorf("read %s %s %s", endpoint, code, marker),
			}
			c := &OCMClient{client: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tt.status,
					Header:     make(http.Header),
					Body:       body,
				}, nil
			})}}
			tok, ttl, err := c.ExchangeToken(
				context.Background(),
				endpoint,
				code,
				"client",
				newSigningKey(t),
			)
			if err == nil {
				t.Fatal("expected read error")
			}
			if tok != "" || ttl != 0 {
				t.Fatalf("token %q ttl %d, want empty token and zero ttl", tok, ttl)
			}
			var internal errtypes.InternalError
			if !errors.As(err, &internal) || string(internal) != tt.message {
				t.Fatalf("error = %v (%T), want InternalError %q", err, err, tt.message)
			}
			got := err.Error()
			if strings.Contains(got, endpoint) || strings.Contains(got, code) || strings.Contains(got, marker) {
				t.Fatalf("read error leaked remote material: %v", err)
			}
			if !body.closed {
				t.Fatal("response body was not closed")
			}
		})
	}
}

func TestExchangeTokenContextFailuresRemainObservable(t *testing.T) {
	const endpoint = "https://token.example/ocm/token"
	const code = "code-secret"
	tests := []struct {
		name string
		err  error
	}{
		{name: "canceled", err: context.Canceled},
		{name: "deadline", err: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &OCMClient{client: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("post %s %s: %w", endpoint, code, tt.err)
			})}}
			tok, ttl, err := c.ExchangeToken(
				context.Background(),
				endpoint,
				code,
				"client",
				newSigningKey(t),
			)
			if tok != "" || ttl != 0 {
				t.Fatalf("token %q ttl %d, want empty token and zero ttl", tok, ttl)
			}
			if err != tt.err {
				t.Fatalf("error = %v, want canonical %v", err, tt.err)
			}
			got := err.Error()
			if strings.Contains(got, endpoint) || strings.Contains(got, code) {
				t.Fatalf("context error retained remote material: %v", err)
			}
		})
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCompatibilityConstructorsTimeoutAndInsecure(t *testing.T) {
	tests := []struct {
		name     string
		ocm      *OCMClient
		timeout  time.Duration
		insecure bool
	}{
		{
			name:     "NewClient",
			ocm:      NewClient(7*time.Second, true),
			timeout:  7 * time.Second,
			insecure: true,
		},
		{
			name:     "NewClient zero timeout",
			ocm:      NewClient(0, false),
			timeout:  10 * time.Second,
			insecure: false,
		},
		{
			name:     "NewPublicOnlyClient",
			ocm:      NewPublicOnlyClient(3*time.Second, true),
			timeout:  3 * time.Second,
			insecure: true,
		},
		{
			name: "NewClientWithConfig",
			ocm: NewClientWithConfig(client.TransportConfig{
				Timeout:  4 * time.Second,
				Insecure: true,
			}),
			timeout:  4 * time.Second,
			insecure: true,
		},
		{
			name: "NewPublicOnlyClientWithConfig",
			ocm: NewPublicOnlyClientWithConfig(client.TransportConfig{
				Timeout:  2 * time.Second,
				Insecure: false,
			}),
			timeout:  2 * time.Second,
			insecure: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.ocm.client.Timeout != tt.timeout {
				t.Errorf("timeout = %v, want %v", tt.ocm.client.Timeout, tt.timeout)
			}
			tr := client.HTTPTransport(tt.ocm.client.Transport)
			if tr == nil {
				t.Fatalf("transport: got %T, want *http.Transport or public-only wrapper", tt.ocm.client.Transport)
			}
			if tr.TLSClientConfig == nil {
				t.Fatal("TLSClientConfig is nil")
			}
			if tr.TLSClientConfig.InsecureSkipVerify != tt.insecure {
				t.Errorf("InsecureSkipVerify = %v, want %v", tr.TLSClientConfig.InsecureSkipVerify, tt.insecure)
			}
		})
	}
}

func TestClientWithConfigPolicy(t *testing.T) {
	trusted := NewClientWithConfig(client.TransportConfig{
		Timeout:  5 * time.Second,
		Insecure: true,
	})
	tr, ok := trusted.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("trusted transport: got %T, want *http.Transport", trusted.client.Transport)
	}
	if tr.Proxy == nil {
		t.Fatal("NewClientWithConfig must remain trusted and keep a proxy callback")
	}

	pub := NewPublicOnlyClientWithConfig(client.TransportConfig{
		Timeout:  5 * time.Second,
		Insecure: true,
	})
	ptr := client.HTTPTransport(pub.client.Transport)
	if ptr == nil {
		t.Fatalf("transport: got %T, want *http.Transport or public-only wrapper", pub.client.Transport)
	}
	if ptr.Proxy != nil {
		t.Fatal("NewPublicOnlyClientWithConfig must be public-only and must not use a proxy")
	}
}

// only the public-only client refuses internal targets; the plain one still reaches them.
func TestPublicOnlyClientRefusesInternalHosts(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"enabled":true,"apiVersion":"1.1"}`))
	}))
	defer srv.Close()

	cfg := client.TransportConfig{Timeout: 5 * time.Second, Insecure: true}
	tests := []struct {
		name    string
		client  *OCMClient
		wantErr bool
	}{
		{name: "public-only client refuses the loopback target", client: NewPublicOnlyClient(5*time.Second, true), wantErr: true},
		{name: "plain client still reaches it", client: NewClient(5*time.Second, true), wantErr: false},
		{name: "NewPublicOnlyClientWithConfig refuses the loopback target", client: NewPublicOnlyClientWithConfig(cfg), wantErr: true},
		{name: "NewClientWithConfig still reaches it", client: NewClientWithConfig(cfg), wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.client.Discover(context.Background(), srv.URL)
			if !tt.wantErr {
				if err != nil {
					t.Errorf("Discover() error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error")
			}
			if !errors.Is(err, client.ErrPolicyViolation) {
				t.Fatalf("error = %v (%T), want ErrPolicyViolation", err, err)
			}
			if _, ok := err.(errtypes.InternalError); ok {
				t.Fatalf("policy error was rewritten as InternalError: %v", err)
			}
		})
	}
}

type hideLenReader struct{ io.Reader }

type bodyCloseTracker struct {
	mu     sync.Mutex
	opened int
	closed int
}

type trackingRoundTripper struct {
	base    http.RoundTripper
	tracker *bodyCloseTracker
}

func (t *trackingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	t.tracker.mu.Lock()
	t.tracker.opened++
	t.tracker.mu.Unlock()
	resp.Body = &trackedBody{ReadCloser: resp.Body, tracker: t.tracker}
	return resp, nil
}

type discoverPathPolicyRT struct {
	base      http.RoundTripper
	wellKnown bool
	legacy    bool
}

func (p *discoverPathPolicyRT) RoundTrip(req *http.Request) (*http.Response, error) {
	switch {
	case p.wellKnown && req.URL.Path == "/.well-known/ocm":
		return nil, client.ErrPolicyViolation
	case p.legacy && req.URL.Path == "/ocm-provider":
		return nil, client.ErrPolicyViolation
	default:
		return p.base.RoundTrip(req)
	}
}

type trackedBody struct {
	io.ReadCloser
	tracker *bodyCloseTracker
	once    sync.Once
}

func (b *trackedBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() {
		b.tracker.mu.Lock()
		b.tracker.closed++
		b.tracker.mu.Unlock()
	})
	return err
}

func trackClientBodies(c *OCMClient) *bodyCloseTracker {
	tr := &bodyCloseTracker{}
	c.client.Transport = &trackingRoundTripper{
		base:    c.client.Transport,
		tracker: tr,
	}
	return tr
}

func (t *bodyCloseTracker) assertClosed(tt *testing.T) {
	tt.Helper()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.opened == 0 {
		tt.Fatal("expected at least one response body")
	}
	if t.closed != t.opened {
		tt.Fatalf("response bodies opened=%d closed=%d", t.opened, t.closed)
	}
}

func testShareRequest() *NewShareRequest {
	return &NewShareRequest{
		ShareWith:    "user@remote.example",
		Name:         "notes.txt",
		ProviderID:   "provider-1",
		Owner:        "owner@example",
		Sender:       "sender@example",
		ShareType:    "user",
		ResourceType: "file",
		Protocols: Protocols{
			&WebDAV{
				SharedSecret: "secret",
				Permissions:  []string{"read"},
				URI:          "https://example.com/dav",
			},
		},
	}
}

func testInviteRequest() *InviteAcceptedRequest {
	return &InviteAcceptedRequest{
		UserID: "alice",
		Token:  "invite-token",
		Name:   "Alice",
		Email:  "alice@example.com",
	}
}

func padJSON(t *testing.T, raw []byte, n int) []byte {
	t.Helper()
	if len(raw) > n {
		t.Fatalf("fixture length %d exceeds target %d", len(raw), n)
	}
	out := bytes.Repeat([]byte(" "), n)
	copy(out, raw)
	return out
}

func oversizedMarker(n int) []byte {
	marker := []byte("OVERSIZED-OCM-BODY-")
	out := bytes.Repeat(marker, (n/len(marker))+1)
	return out[:n]
}

func writeChunkedBody(t *testing.T, w http.ResponseWriter, status int, body []byte) {
	t.Helper()
	flusher, ok := w.(http.Flusher)
	if !ok {
		t.Fatal("httptest ResponseWriter is not a Flusher")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if len(body) == 0 {
		flusher.Flush()
		return
	}
	_, _ = w.Write(body[:1])
	flusher.Flush()
	if len(body) > 1 {
		_, _ = w.Write(body[1:])
	}
}

func callOCMMethod(c *OCMClient, method, base string, key *httpsig.Key) error {
	ctx := context.Background()
	switch method {
	case "discover":
		_, err := c.Discover(ctx, base)
		return err
	case "directory":
		_, err := c.GetDirectoryService(ctx, base)
		return err
	case "newshare":
		_, err := c.NewShare(ctx, base, testShareRequest(), key)
		return err
	case "invite":
		_, err := c.InviteAccepted(ctx, base, testInviteRequest(), key)
		return err
	case "token":
		_, _, err := c.ExchangeToken(ctx, base, "code", "client1", key)
		return err
	default:
		return errors.New("unknown OCM method " + method)
	}
}

func TestReadOCMBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		limit   int64
		want    string
		wantErr error
	}{
		{name: "below cap", body: "hello", limit: 8, want: "hello"},
		{name: "exactly at limit", body: "12345678", limit: 8, want: "12345678"},
		{name: "limit plus one", body: "123456789", limit: 8, wantErr: ErrResponseTooLarge},
		{name: "empty body", body: "", limit: 8, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := readOCMBody(hideLenReader{strings.NewReader(tt.body)}, tt.limit)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want %v", err, tt.wantErr)
				}
				if got != nil {
					t.Fatalf("data = %q, want nil", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Fatalf("data = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDecodeOCMJSON(t *testing.T) {
	t.Parallel()

	type payload struct {
		Name string `json:"name"`
		Age  int    `json:"age"`
	}

	tests := []struct {
		name         string
		body         string
		limit        int64
		want         payload
		wantTooLarge bool
		wantDecode   bool
	}{
		{
			name:  "valid json below cap",
			body:  `{"name":"ada","age":1}`,
			limit: 64,
			want:  payload{Name: "ada", Age: 1},
		},
		{
			name:  "exactly at limit",
			body:  `{"name":"ada"}` + strings.Repeat(" ", 64-len(`{"name":"ada"}`)),
			limit: 64,
			want:  payload{Name: "ada"},
		},
		{
			name:  "unknown fields remain accepted",
			body:  `{"name":"ada","age":1,"extra":true}`,
			limit: 64,
			want:  payload{Name: "ada", Age: 1},
		},
		{
			name:       "malformed json",
			body:       `{not json`,
			limit:      64,
			wantDecode: true,
		},
		{
			name:         "oversized malformed wins over decode",
			body:         strings.Repeat("x", 9),
			limit:        8,
			wantTooLarge: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got payload
			err := decodeOCMJSON(hideLenReader{strings.NewReader(tt.body)}, tt.limit, &got)
			switch {
			case tt.wantTooLarge:
				if !errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("error = %v, want ErrResponseTooLarge", err)
				}
			case tt.wantDecode:
				if err == nil {
					t.Fatal("expected decode error")
				}
				if errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("got ErrResponseTooLarge, want decode error: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if got != tt.want {
					t.Fatalf("decoded %+v, want %+v", got, tt.want)
				}
			}
		})
	}
}

func TestOCMClientAcceptsValidControlPlaneJSON(t *testing.T) {
	t.Parallel()

	discoveryJSON := []byte(`{"enabled":true,"apiVersion":"1.1"}`)
	directoryJSON := []byte(`{"federation":"https://fed.example","servers":[]}`)
	shareJSON := []byte(`{"recipientDisplayName":"Ada"}`)
	inviteJSON := []byte(`{"userID":"ada","email":"ada@example.com","name":"Ada"}`)
	tokenJSON := []byte(`{"access_token":"jwt-tok","token_type":"Bearer","expires_in":3600}`)

	tests := []struct {
		name   string
		status int
		body   []byte
		check  func(*testing.T, *OCMClient, string)
	}{
		{
			name:   "discovery below cap",
			status: http.StatusOK,
			body:   discoveryJSON,
			check: func(t *testing.T, c *OCMClient, base string) {
				disco, err := c.Discover(context.Background(), base)
				if err != nil {
					t.Fatal(err)
				}
				if !disco.Enabled || disco.APIVersion != "1.1" {
					t.Fatalf("discovery = %+v", disco)
				}
			},
		},
		{
			name:   "directory below cap",
			status: http.StatusOK,
			body:   directoryJSON,
			check: func(t *testing.T, c *OCMClient, base string) {
				dir, err := c.GetDirectoryService(context.Background(), base)
				if err != nil {
					t.Fatal(err)
				}
				if dir.Federation != "https://fed.example" {
					t.Fatalf("federation = %q", dir.Federation)
				}
			},
		},
		{
			name:   "ExchangeToken success",
			status: http.StatusOK,
			body:   tokenJSON,
			check: func(t *testing.T, c *OCMClient, base string) {
				tok, exp, err := c.ExchangeToken(context.Background(), base, "code", "client1", newSigningKey(t))
				if err != nil {
					t.Fatal(err)
				}
				if tok != "jwt-tok" || exp != 3600 {
					t.Fatalf("token=%q exp=%d", tok, exp)
				}
			},
		},
		{
			name:   "discovery exactly at limit",
			status: http.StatusOK,
			body:   padJSON(t, discoveryJSON, int(DefaultResponseLimit)),
			check: func(t *testing.T, c *OCMClient, base string) {
				if _, err := c.Discover(context.Background(), base); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "directory exactly at limit",
			status: http.StatusOK,
			body:   padJSON(t, directoryJSON, int(DefaultResponseLimit)),
			check: func(t *testing.T, c *OCMClient, base string) {
				if _, err := c.GetDirectoryService(context.Background(), base); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "NewShare exactly at limit",
			status: http.StatusCreated,
			body:   padJSON(t, shareJSON, int(DefaultResponseLimit)),
			check: func(t *testing.T, c *OCMClient, base string) {
				if _, err := c.NewShare(context.Background(), base, testShareRequest(), newSigningKey(t)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "InviteAccepted exactly at limit",
			status: http.StatusOK,
			body:   padJSON(t, inviteJSON, int(DefaultResponseLimit)),
			check: func(t *testing.T, c *OCMClient, base string) {
				if _, err := c.InviteAccepted(context.Background(), base, testInviteRequest(), newSigningKey(t)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "ExchangeToken exactly at limit",
			status: http.StatusOK,
			body:   padJSON(t, tokenJSON, int(DefaultResponseLimit)),
			check: func(t *testing.T, c *OCMClient, base string) {
				if _, _, err := c.ExchangeToken(context.Background(), base, "code", "client1", newSigningKey(t)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "ExchangeToken invalid_grant exactly at limit",
			status: http.StatusBadRequest,
			body:   padJSON(t, []byte(`{"error":"invalid_grant"}`), int(DefaultResponseLimit)),
			check: func(t *testing.T, c *OCMClient, base string) {
				_, _, err := c.ExchangeToken(context.Background(), base, "code", "client1", newSigningKey(t))
				if err == nil {
					t.Fatal("expected error for invalid_grant")
				}
				if errors.Is(err, ErrResponseTooLarge) {
					t.Fatal("exactly-at-limit invalid_grant was rejected as oversized")
				}
				if _, ok := err.(errtypes.InvalidCredentials); !ok {
					t.Fatalf("expected InvalidCredentials, got %T: %v", err, err)
				}
			},
		},
		{
			name:   "discovery unknown fields remain accepted",
			status: http.StatusOK,
			body:   []byte(`{"enabled":true,"apiVersion":"1.1","extraField":"x"}`),
			check: func(t *testing.T, c *OCMClient, base string) {
				disco, err := c.Discover(context.Background(), base)
				if err != nil {
					t.Fatal(err)
				}
				if !disco.Enabled {
					t.Fatal("expected enabled discovery")
				}
			},
		},
		{
			name:   "token unknown fields remain accepted",
			status: http.StatusOK,
			body:   []byte(`{"access_token":"jwt-tok","expires_in":9,"surprise":true}`),
			check: func(t *testing.T, c *OCMClient, base string) {
				tok, exp, err := c.ExchangeToken(context.Background(), base, "code", "client1", newSigningKey(t))
				if err != nil {
					t.Fatal(err)
				}
				if tok != "jwt-tok" || exp != 9 {
					t.Fatalf("token=%q exp=%d", tok, exp)
				}
			},
		},
		{
			name:   "NewShare unknown fields remain accepted",
			status: http.StatusOK,
			body:   []byte(`{"recipientDisplayName":"Ada","extra":true}`),
			check: func(t *testing.T, c *OCMClient, base string) {
				res, err := c.NewShare(context.Background(), base, testShareRequest(), newSigningKey(t))
				if err != nil {
					t.Fatal(err)
				}
				if res.RecipientDisplayName != "Ada" {
					t.Fatalf("recipient = %q", res.RecipientDisplayName)
				}
			},
		},
		{
			name:   "InviteAccepted unknown fields remain accepted",
			status: http.StatusOK,
			body:   []byte(`{"userID":"ada","email":"ada@example.com","name":"Ada","extra":1}`),
			check: func(t *testing.T, c *OCMClient, base string) {
				u, err := c.InviteAccepted(context.Background(), base, testInviteRequest(), newSigningKey(t))
				if err != nil {
					t.Fatal(err)
				}
				if u.UserID != "ada" {
					t.Fatalf("remote user = %+v", u)
				}
			},
		},
		{
			name:   "directory unknown fields remain accepted",
			status: http.StatusOK,
			body:   []byte(`{"federation":"https://fed.example","servers":[],"extra":{}}`),
			check: func(t *testing.T, c *OCMClient, base string) {
				dir, err := c.GetDirectoryService(context.Background(), base)
				if err != nil {
					t.Fatal(err)
				}
				if dir.Federation != "https://fed.example" {
					t.Fatalf("federation = %q", dir.Federation)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write(tt.body)
			}))
			defer srv.Close()

			c := NewClient(10*time.Second, true)
			tracker := trackClientBodies(c)
			tt.check(t, c, srv.URL)
			tracker.assertClosed(t)
		})
	}
}

func TestOCMClientRejectsOversizedAndMalformedBodies(t *testing.T) {
	t.Parallel()

	over := oversizedMarker(int(DefaultResponseLimit) + 1)
	overJSON := padJSON(t, []byte(`{"enabled":true,"apiVersion":"1.1"}`), int(DefaultResponseLimit)+1)
	overShare := padJSON(t, []byte(`{"recipientDisplayName":"Ada"}`), int(DefaultResponseLimit)+1)
	overInvite := padJSON(t, []byte(`{"userID":"ada"}`), int(DefaultResponseLimit)+1)
	overToken := padJSON(t, []byte(`{"access_token":"jwt-tok","expires_in":1}`), int(DefaultResponseLimit)+1)
	overGrant := padJSON(t, []byte(`{"error":"invalid_grant"}`), int(DefaultResponseLimit)+1)
	overDir := padJSON(t, []byte(`{"federation":"https://fed.example","servers":[]}`), int(DefaultResponseLimit)+1)

	tests := []struct {
		name     string
		method   string
		status   int
		body     []byte
		chunked  bool
		wantKind string
	}{
		{name: "directory limit plus one", method: "directory", status: http.StatusOK, body: overDir, wantKind: "too-large"},
		{name: "NewShare limit plus one", method: "newshare", status: http.StatusOK, body: overShare, wantKind: "too-large"},
		{name: "InviteAccepted limit plus one", method: "invite", status: http.StatusOK, body: overInvite, wantKind: "too-large"},
		{name: "ExchangeToken limit plus one", method: "token", status: http.StatusOK, body: overToken, wantKind: "too-large"},
		{name: "chunked oversized discovery is rejected after fallback", method: "discover", status: http.StatusOK, body: overJSON, chunked: true, wantKind: "too-large"},
		{name: "chunked oversized NewShare", method: "newshare", status: http.StatusOK, body: overShare, chunked: true, wantKind: "too-large"},
		{name: "chunked oversized directory", method: "directory", status: http.StatusOK, body: overDir, chunked: true, wantKind: "too-large"},
		{name: "malformed discovery", method: "discover", status: http.StatusOK, body: []byte("not json"), wantKind: "internal"},
		{name: "malformed directory", method: "directory", status: http.StatusOK, body: []byte("{bad"), wantKind: "decode"},
		{name: "malformed NewShare", method: "newshare", status: http.StatusOK, body: []byte("{bad"), wantKind: "decode"},
		{name: "malformed InviteAccepted", method: "invite", status: http.StatusOK, body: []byte("{bad"), wantKind: "decode"},
		{name: "malformed ExchangeToken", method: "token", status: http.StatusOK, body: []byte("not json"), wantKind: "decode"},
		{name: "oversized NewShare error body", method: "newshare", status: http.StatusInternalServerError, body: over, wantKind: "too-large"},
		{name: "oversized InviteAccepted error body", method: "invite", status: http.StatusInternalServerError, body: over, wantKind: "too-large"},
		{name: "oversized unknown-status directory", method: "directory", status: http.StatusInternalServerError, body: over, wantKind: "too-large"},
		{name: "oversized token-default", method: "token", status: http.StatusInternalServerError, body: over, wantKind: "too-large"},
		{name: "oversized token-error body", method: "token", status: http.StatusBadRequest, body: overGrant, wantKind: "too-large"},
		{name: "oversized malformed NewShare", method: "newshare", status: http.StatusOK, body: over, wantKind: "too-large"},
		{name: "oversized malformed token", method: "token", status: http.StatusOK, body: over, wantKind: "too-large"},
		{name: "oversized malformed token-error", method: "token", status: http.StatusBadRequest, body: over, wantKind: "too-large"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.chunked {
					writeChunkedBody(t, w, tt.status, tt.body)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write(tt.body)
			}))
			defer srv.Close()

			c := NewClient(10*time.Second, true)
			tracker := trackClientBodies(c)
			err := callOCMMethod(c, tt.method, srv.URL, newSigningKey(t))
			if err == nil {
				t.Fatal("expected error")
			}
			if errors.Is(err, io.EOF) {
				t.Fatal("decoded the body more than once")
			}
			switch tt.wantKind {
			case "too-large":
				if !errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("error = %v (%T), want ErrResponseTooLarge", err, err)
				}
				if strings.Contains(err.Error(), "OVERSIZED-OCM-BODY-") {
					t.Fatalf("oversized body was truncated into the error string: %v", err)
				}
			case "decode":
				if errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("got ErrResponseTooLarge, want decode error: %v", err)
				}
			case "internal":
				if _, ok := err.(errtypes.InternalError); !ok {
					t.Fatalf("error = %T %v, want InternalError", err, err)
				}
			default:
				t.Fatalf("unknown wantKind %q", tt.wantKind)
			}
			tracker.assertClosed(t)
		})
	}
}

func TestDiscoverFallsBackToLegacyEndpoint(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/ocm-provider", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"enabled":true,"apiVersion":"1.1"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	tracker := trackClientBodies(c)
	disco, err := c.Discover(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !disco.Enabled || disco.APIVersion != "1.1" {
		t.Fatalf("discovery = %+v", disco)
	}
	tracker.assertClosed(t)
}

func TestDiscoverFallsBackToLegacyAfterOversizedWellKnown(t *testing.T) {
	t.Parallel()

	overJSON := padJSON(t, []byte(`{"enabled":true,"apiVersion":"well-known"}`), int(DefaultResponseLimit)+1)
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(overJSON)
	})
	mux.HandleFunc("/ocm-provider", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"enabled":true,"apiVersion":"1.1"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewClient(10*time.Second, true)
	tracker := trackClientBodies(c)
	disco, err := c.Discover(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !disco.Enabled || disco.APIVersion != "1.1" {
		t.Fatalf("discovery = %+v", disco)
	}
	tracker.assertClosed(t)
}

func TestDiscoverPreservesFinalSizeAndPolicyErrors(t *testing.T) {
	t.Parallel()

	valid := []byte(`{"enabled":true,"apiVersion":"1.1"}`)
	over := padJSON(t, []byte(`{"enabled":true,"apiVersion":"well-known"}`), int(DefaultResponseLimit)+1)
	malformed := []byte("not json")
	smallFail := []byte("missing")

	tests := []struct {
		name         string
		wellKnown    string
		legacy       string
		policyWK     bool
		policyLegacy bool
		want         string
		noLegacy     bool
	}{
		{name: "oversized well-known + successful legacy", wellKnown: "oversized", legacy: "success", want: "success"},
		{name: "oversized well-known + small legacy failure", wellKnown: "oversized", legacy: "small-fail", want: "response"},
		{name: "small well-known failure + oversized legacy", wellKnown: "small-fail", legacy: "oversized", want: "size"},
		{name: "policy well-known + successful legacy", wellKnown: "success", legacy: "success", policyWK: true, want: "success"},
		{name: "policy well-known + oversized legacy", wellKnown: "success", legacy: "oversized", policyWK: true, want: "size"},
		{name: "oversized well-known + policy legacy", wellKnown: "oversized", legacy: "success", policyLegacy: true, want: "policy"},
		{name: "policy well-known + small legacy failure", wellKnown: "success", legacy: "small-fail", policyWK: true, want: "response"},
		{name: "empty well-known + successful legacy", wellKnown: "empty", legacy: "success", want: "success"},
		{name: "empty final legacy", wellKnown: "empty", legacy: "empty", want: "response"},
		{name: "malformed non-empty well-known", wellKnown: "malformed", legacy: "success", want: "payload", noLegacy: true},
		{name: "malformed final legacy", wellKnown: "small-fail", legacy: "malformed", want: "payload"},
	}

	writeKind := func(w http.ResponseWriter, kind string) {
		switch kind {
		case "success":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(valid)
		case "oversized":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(over)
		case "empty":
			w.WriteHeader(http.StatusOK)
		case "malformed":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(malformed)
		case "small-fail":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(smallFail)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			legacyHits := 0
			mux := http.NewServeMux()
			mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
				writeKind(w, tt.wellKnown)
			})
			mux.HandleFunc("/ocm-provider", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				legacyHits++
				mu.Unlock()
				writeKind(w, tt.legacy)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			c := NewClient(10*time.Second, true)
			tracker := trackClientBodies(c)
			if tt.policyWK || tt.policyLegacy {
				c.client.Transport = &discoverPathPolicyRT{
					base:      c.client.Transport,
					wellKnown: tt.policyWK,
					legacy:    tt.policyLegacy,
				}
			}

			disco, err := c.Discover(context.Background(), srv.URL)
			switch tt.want {
			case "success":
				if err != nil {
					t.Fatal(err)
				}
				if disco == nil || !disco.Enabled || disco.APIVersion != "1.1" {
					t.Fatalf("discovery = %+v", disco)
				}
			case "size":
				if !errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("error = %v (%T), want ErrResponseTooLarge", err, err)
				}
			case "policy":
				if !errors.Is(err, client.ErrPolicyViolation) {
					t.Fatalf("error = %v (%T), want ErrPolicyViolation", err, err)
				}
				if _, ok := err.(errtypes.InternalError); ok {
					t.Fatalf("policy error was rewritten as InternalError: %v", err)
				}
			case "response":
				ie, ok := err.(errtypes.InternalError)
				if !ok {
					t.Fatalf("error = %T %v, want InternalError", err, err)
				}
				if errors.Is(err, ErrResponseTooLarge) || errors.Is(err, client.ErrPolicyViolation) {
					t.Fatalf("generic response error leaked a sentinel: %v", err)
				}
				want := "Invalid response on OCM discovery"
				if tt.legacy == "small-fail" {
					want = "Remote does not offer a valid OCM discovery endpoint"
				}
				if string(ie) != want {
					t.Fatalf("error = %v, want %s", err, want)
				}
				if strings.Contains(string(ie), "Invalid payload") {
					t.Fatalf("got payload error, want response error: %v", err)
				}
			case "payload":
				ie, ok := err.(errtypes.InternalError)
				if !ok {
					t.Fatalf("error = %T %v, want InternalError", err, err)
				}
				if errors.Is(err, ErrResponseTooLarge) || errors.Is(err, client.ErrPolicyViolation) {
					t.Fatalf("payload error leaked a sentinel: %v", err)
				}
				if !strings.Contains(string(ie), "Invalid payload") {
					t.Fatalf("error = %v, want Invalid payload", err)
				}
			default:
				t.Fatalf("unknown want %q", tt.want)
			}

			if tt.noLegacy {
				mu.Lock()
				hits := legacyHits
				mu.Unlock()
				if hits != 0 {
					t.Fatalf("legacy fallback hits = %d, want 0", hits)
				}
			}
			tracker.assertClosed(t)
		})
	}
}

func TestOCMClientClosesResponseBodiesOnMappedErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		method string
		status int
		body   []byte
	}{
		{name: "NewShare 400", method: "newshare", status: http.StatusBadRequest, body: []byte(`{"error":"bad"}`)},
		{name: "NewShare 403", method: "newshare", status: http.StatusForbidden, body: []byte(`denied`)},
		{name: "InviteAccepted 400", method: "invite", status: http.StatusBadRequest, body: []byte(`{"error":"bad"}`)},
		{name: "InviteAccepted 409", method: "invite", status: http.StatusConflict, body: []byte(`{"error":"conflict"}`)},
		{name: "InviteAccepted 403", method: "invite", status: http.StatusForbidden, body: []byte(`denied`)},
		{name: "ExchangeToken 401", method: "token", status: http.StatusUnauthorized, body: []byte(`denied`)},
		{name: "ExchangeToken 403", method: "token", status: http.StatusForbidden, body: []byte(`denied`)},
		{name: "ExchangeToken 400 invalid_grant", method: "token", status: http.StatusBadRequest, body: []byte(`{"error":"invalid_grant"}`)},
		{name: "ExchangeToken 500", method: "token", status: http.StatusInternalServerError, body: []byte(`oops`)},
		{name: "directory 500", method: "directory", status: http.StatusInternalServerError, body: []byte(`oops`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write(tt.body)
			}))
			defer srv.Close()

			c := NewClient(10*time.Second, true)
			tracker := trackClientBodies(c)
			if err := callOCMMethod(c, tt.method, srv.URL, newSigningKey(t)); err == nil {
				t.Fatal("expected error")
			}
			tracker.assertClosed(t)
		})
	}
}

func TestNewShareAndInviteAcceptedDecodeOnce(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		path   string
		body   []byte
		invoke func(*testing.T, *OCMClient, string)
	}{
		{
			name: "NewShare",
			path: "/shares",
			body: []byte(`{"recipientDisplayName":"Ada"}`),
			invoke: func(t *testing.T, c *OCMClient, base string) {
				res, err := c.NewShare(context.Background(), base, testShareRequest(), newSigningKey(t))
				if errors.Is(err, io.EOF) {
					t.Fatal("NewShare decoded the body more than once")
				}
				if err != nil {
					t.Fatal(err)
				}
				if res == nil || res.RecipientDisplayName != "Ada" {
					t.Fatalf("share response = %+v", res)
				}
			},
		},
		{
			name: "InviteAccepted",
			path: "/invite-accepted",
			body: []byte(`{"userID":"ada","email":"ada@example.com","name":"Ada"}`),
			invoke: func(t *testing.T, c *OCMClient, base string) {
				u, err := c.InviteAccepted(context.Background(), base, testInviteRequest(), newSigningKey(t))
				if errors.Is(err, io.EOF) {
					t.Fatal("InviteAccepted decoded the body more than once")
				}
				if err != nil {
					t.Fatal(err)
				}
				if u == nil || u.UserID != "ada" || u.Name != "Ada" {
					t.Fatalf("invite response = %+v", u)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tt.path {
					t.Errorf("path = %q, want %q", r.URL.Path, tt.path)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(tt.body)
			}))
			defer srv.Close()

			c := NewClient(10*time.Second, true)
			tracker := trackClientBodies(c)
			tt.invoke(t, c, srv.URL)
			tracker.assertClosed(t)
		})
	}
}

func TestOutgoingRequestSigning(t *testing.T) {
	key := newSigningKey(t)
	jwks := func() ([]byte, error) { return key.JWKS() }
	verified := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		verified <- httpsig.Verify(r, body, "", jwks)
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":60}`))
	}))
	defer srv.Close()
	c := NewClient(time.Second, false)

	senders := map[string]func() error{
		"NewShare": func() error {
			_, err := c.NewShare(context.Background(), srv.URL, testShareRequest(), key)
			return err
		},
		"InviteAccepted": func() error {
			_, err := c.InviteAccepted(context.Background(), srv.URL, testInviteRequest(), key)
			return err
		},
		"ExchangeToken": func() error {
			_, _, err := c.ExchangeToken(context.Background(), srv.URL+"/ocm/token", "code", "cernbox.example.org", key)
			return err
		},
	}
	for name, send := range senders {
		t.Run(name, func(t *testing.T) {
			if err := send(); err != nil {
				t.Fatal(err)
			}
			if err := <-verified; err != nil {
				t.Fatalf("Verify() error = %v", err)
			}
		})
	}
}

func TestNewShareLogsMaskSecrets(t *testing.T) {
	const marker = "synthetic-secret-marker"
	newReq := func() *NewShareRequest {
		return &NewShareRequest{
			ShareWith:    "marie@remote.example",
			Name:         "notes.txt",
			ProviderID:   "provider-1",
			Owner:        "einstein@sender.example",
			Sender:       "einstein@sender.example",
			ShareType:    "user",
			ResourceType: "file",
			Protocols: Protocols{
				&WebDAV{
					URI:          "https://sender.example/remote.php/dav/ocm/share-opaque",
					SharedSecret: marker,
					Permissions:  []string{"read"},
					Requirements: []string{"must-exchange-token"},
				},
			},
		}
	}

	t.Run("success", func(t *testing.T) {
		var seen bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			if !strings.Contains(string(body), marker) {
				t.Errorf("posted body missing marker: %s", body)
			}
			seen = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"recipientDisplayName":"Marie"}`))
		}))
		defer srv.Close()

		logs := captureNewShareLogs(t, srv.URL, http.StatusCreated, newReq())
		if !seen {
			t.Fatal("server did not see the share request")
		}
		if strings.Contains(logs, marker) {
			t.Fatalf("logs contain secret marker: %s", logs)
		}
		if !strings.Contains(logs, "Sending OCM share") {
			t.Fatalf("logs missing send line: %s", logs)
		}
		if !strings.Contains(logs, "/shares") {
			t.Fatalf("logs missing url: %s", logs)
		}
		for _, want := range []string{"notes.txt", "marie@remote.example", "share-opaque", secretLogPlaceholder, "Marie"} {
			if !strings.Contains(logs, want) {
				t.Fatalf("logs missing %q: %s", want, logs)
			}
		}
		if !strings.Contains(logs, "remote OCM server responded") {
			t.Fatalf("logs missing response diagnostic: %s", logs)
		}
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			if !strings.Contains(string(body), marker) {
				t.Errorf("posted body missing marker: %s", body)
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(marker))
		}))
		defer srv.Close()

		var logs string
		var err error
		logs, err = captureNewShareLogsResult(t, srv.URL, newReq())
		if err == nil || !strings.Contains(err.Error(), marker) {
			t.Fatalf("error = %v, want the response marker in the returned error only", err)
		}
		if strings.Contains(logs, marker) {
			t.Fatalf("error logs contain secret marker: %s", logs)
		}
		if !strings.Contains(logs, "error in remote OCM server response") {
			t.Fatalf("logs missing error diagnostic: %s", logs)
		}
		if !strings.Contains(logs, secretLogPlaceholder) {
			t.Fatalf("error logs missing masked placeholder: %s", logs)
		}
	})
}

func captureNewShareLogs(t *testing.T, endpoint string, wantStatus int, req *NewShareRequest) string {
	t.Helper()
	logs, status, err := observeNewShareLogs(t, endpoint, req)
	if err != nil {
		t.Fatal(err)
	}
	if status != wantStatus {
		t.Fatalf("status = %d, want %d", status, wantStatus)
	}
	return logs
}

func captureNewShareLogsResult(t *testing.T, endpoint string, req *NewShareRequest) (string, error) {
	t.Helper()
	logs, _, err := observeNewShareLogs(t, endpoint, req)
	return logs, err
}

func observeNewShareLogs(t *testing.T, endpoint string, req *NewShareRequest) (string, int, error) {
	t.Helper()
	var buf bytes.Buffer
	logger := zerolog.New(&buf)
	ctx := appctx.WithLogger(context.Background(), &logger)
	client := NewClient(2*time.Second, true)
	capture := &statusCaptureTransport{base: client.client.Transport}
	client.client.Transport = capture
	_, err := client.NewShare(ctx, endpoint, req, newSigningKey(t))
	return buf.String(), capture.status, err
}

type statusCaptureTransport struct {
	base   http.RoundTripper
	status int
}

func (s *statusCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := s.base.RoundTrip(req)
	if resp != nil {
		s.status = resp.StatusCode
	}
	return resp, err
}

func TestDiscoverSafeFallbackResults(t *testing.T) {
	const marker = "private-discovery-body-marker"
	timeout := &net.DNSError{Err: "timed out", Name: "peer.example", IsTimeout: true}
	policy := fmt.Errorf("policy: %w", client.ErrPolicyViolation)
	size := fmt.Errorf("size: %w", ErrResponseTooLarge)
	ordinary := errors.New("discovery unavailable")
	valid := `{"enabled":true,"endPoint":"https://peer.example/` + marker + `","capabilities":["notifications"]}`
	for _, tc := range []struct {
		name        string
		primary     string
		primaryErr  error
		legacy      string
		legacyErr   error
		status      int
		cancelAt    string
		deadlineAt  string
		wantErr     error
		wantTimeout bool
		wantMessage string
		calls       int
	}{
		{name: "decoded primary values stay out of logs", primary: valid, calls: 1},
		{name: "primary timeout then successful fallback", primaryErr: timeout, legacy: valid, calls: 2},
		{name: "primary policy then successful fallback", primaryErr: policy, legacy: valid, calls: 2},
		{name: "final timeout", primaryErr: ordinary, legacyErr: timeout, wantTimeout: true, calls: 2},
		{name: "final policy sentinel", primaryErr: ordinary, legacyErr: policy, wantErr: client.ErrPolicyViolation, calls: 2},
		{name: "final size sentinel", primaryErr: ordinary, legacyErr: size, wantErr: ErrResponseTooLarge, calls: 2},
		{name: "final ordinary error overrides primary timeout", primaryErr: timeout, legacyErr: ordinary, wantErr: ordinary, calls: 2},
		{name: "empty fallback", wantMessage: "Invalid response on OCM discovery", calls: 2},
		{
			name: "both endpoints missing", primary: "missing", legacy: "gone",
			status: http.StatusNotFound, wantMessage: "Remote does not offer", calls: 2,
		},
		{name: "malformed primary is terminal", primary: marker, legacy: valid, wantMessage: "Invalid payload", calls: 1},
		{name: "empty primary then malformed legacy", legacy: marker, wantMessage: "Invalid payload", calls: 2},
		{name: "cancel primary before fallback", cancelAt: "/.well-known/ocm", primaryErr: timeout, wantErr: context.Canceled, calls: 1},
		{name: "cancel fallback overrides policy", primaryErr: ordinary, cancelAt: "/ocm-provider", legacyErr: policy, wantErr: context.Canceled, calls: 2},
		{name: "deadline during primary", deadlineAt: "/.well-known/ocm", primaryErr: ordinary, wantErr: context.DeadlineExceeded, calls: 1},
		{name: "deadline during fallback", primaryErr: ordinary, deadlineAt: "/ocm-provider", legacyErr: ordinary, wantErr: context.DeadlineExceeded, calls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			duration := 2 * time.Second
			if tc.deadlineAt != "" {
				duration = time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), duration)
			defer cancel()
			var logs bytes.Buffer
			logger := zerolog.New(&logs).Level(zerolog.DebugLevel)
			ctx = appctx.WithLogger(ctx, &logger)
			var paths []string
			responses := 0
			c := NewClient(5*time.Second, false)
			c.client.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.Path)
				if r.URL.Host != "peer.example:0443" || r.URL.Scheme != "https" {
					t.Errorf("discovery identity %s", r.URL)
				}
				if r.URL.Path == tc.cancelAt {
					cancel()
				}
				if r.URL.Path == tc.deadlineAt {
					<-r.Context().Done()
				}
				body, err := tc.primary, tc.primaryErr
				if r.URL.Path == "/ocm-provider" {
					body, err = tc.legacy, tc.legacyErr
				}
				if err != nil {
					return nil, err
				}
				responses++
				status := tc.status
				if status == 0 {
					status = http.StatusOK
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			tracker := trackClientBodies(c)
			disco, err := c.Discover(ctx, "https://peer.example:0443")
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error %v, want %v", err, tc.wantErr)
				}
			case tc.wantTimeout:
				var timeout interface{ Timeout() bool }
				if !errors.As(err, &timeout) || !timeout.Timeout() {
					t.Fatalf("error %v, want timeout", err)
				}
			case tc.wantMessage != "":
				if _, ok := err.(errtypes.InternalError); !ok || !strings.Contains(err.Error(), tc.wantMessage) {
					t.Fatalf("error %v, want InternalError %s", err, tc.wantMessage)
				}
			default:
				if err != nil || disco == nil || !disco.Enabled {
					t.Fatalf("discovery %v error %v", disco, err)
				}
			}
			wantPaths := []string{"/.well-known/ocm"}
			if tc.calls == 2 {
				wantPaths = append(wantPaths, "/ocm-provider")
			}
			if strings.Join(paths, ",") != strings.Join(wantPaths, ",") {
				t.Fatalf("paths %v, want %v", paths, wantPaths)
			}
			if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), marker) {
				t.Fatal("discovery response body appeared in the error")
			}
			events := json.NewDecoder(&logs)
			for i, path := range wantPaths {
				if path == tc.cancelAt || path == tc.deadlineAt {
					break
				}
				var event map[string]any
				if err := events.Decode(&event); err != nil {
					t.Fatal(err)
				}
				if event["remote"] != "https://peer.example:0443"+path {
					t.Errorf("missing discovery URL for %s: %v", path, event)
				}
				body := []string{tc.primary, tc.legacy}[i]
				if body == valid {
					if _, ok := event["response"]; ok || strings.Contains(fmt.Sprint(event), marker) {
						t.Errorf("unexpected discovery body on success: %v", event)
					}
				} else if event["response"] != body || event["length"] != float64(len(body)) {
					t.Errorf("wrong discovery response for %s: %v", path, event)
				}
				if tc.status != 0 && (event["status"] != float64(tc.status) || event["error"] == nil) {
					t.Errorf("missing failure status or error for %s: %v", path, event)
				}
				cause := []error{tc.primaryErr, tc.legacyErr}[i]
				if cause != nil && !strings.Contains(fmt.Sprint(event["error"]), cause.Error()) {
					t.Errorf("missing discovery error %v: %v", cause, event)
				}
				if event["message"] == "malformed OCM discovery response" && event["error"] == nil {
					t.Errorf("missing JSON error: %v", event)
				}
			}
			if responses != 0 {
				tracker.assertClosed(t)
			}
		})
	}
}
