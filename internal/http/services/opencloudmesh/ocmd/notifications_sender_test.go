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
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cs3org/reva/v3/internal/http/services/wellknown"
	"github.com/cs3org/reva/v3/pkg/appctx"
	ocmclient "github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/cs3org/reva/v3/pkg/ocm/httpsig"
	"github.com/rs/zerolog"
)

// notificationPeer is an OCM server that records the notifications it gets.
type notificationPeer struct {
	*httptest.Server
	disco        wellknown.OcmDiscoveryData
	wellKnownOff bool
	answer       http.HandlerFunc // 201 if nil

	mu       sync.Mutex
	requests []string
	post     *http.Request
	body     []byte
}

func newNotificationPeer(t *testing.T) *notificationPeer {
	p := &notificationPeer{}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Server = httptest.NewServer(p)
	t.Cleanup(p.Close)
	p.disco = wellknown.OcmDiscoveryData{Enabled: true, Endpoint: p.URL + "/ocm", Capabilities: []string{"notifications"}}
	return p
}

func (p *notificationPeer) host() string { return strings.TrimPrefix(p.URL, "http://") }

func (p *notificationPeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, r.Method+" "+r.URL.Path)
	switch {
	case r.URL.Path == "/.well-known/ocm" && !p.wellKnownOff, r.URL.Path == "/ocm-provider":
		_ = json.NewEncoder(w).Encode(p.disco)
	case r.Method == http.MethodPost && r.URL.Path == "/ocm/notifications":
		p.post = r.Clone(context.Background())
		p.body, _ = io.ReadAll(r.Body)
		if p.answer != nil {
			p.answer(w, r)
			return
		}
		w.WriteHeader(http.StatusCreated)
	default:
		http.NotFound(w, r)
	}
}

func unshared(t *testing.T) *OutgoingNotification {
	t.Helper()
	n, err := ShareStateNotification{Type: NotificationShareUnshared, SenderDomain: "cernbox.example.org", ResourceType: "file", ProviderID: "42"}.Build()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func loopbackClient() *OCMClient {
	return NewPublicOnlyClientWithConfig(ocmclient.TransportConfig{Timeout: 5 * time.Second, AllowLoopback: true})
}

func TestNewNotificationTransportTable(t *testing.T) {
	const get, legacy, post = "GET /.well-known/ocm", "GET /ocm-provider", "POST /ocm/notifications"
	redirect := func(code int) func(*notificationPeer) {
		return func(p *notificationPeer) {
			p.answer = func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", code) }
		}
	}
	for _, tc := range []struct {
		name     string
		setup    func(p *notificationPeer)
		requests []string
		wantErr  string
		wantLog  string
	}{
		{name: "delivered", requests: []string{get, post}},
		{name: "legacy discovery", setup: func(p *notificationPeer) { p.wellKnownOff = true }, requests: []string{get, legacy, post}},
		{name: "no capability", setup: func(p *notificationPeer) { p.disco.Capabilities = []string{"invites"} }, requests: []string{get}},
		{name: "OCM disabled", setup: func(p *notificationPeer) { p.disco.Enabled = false }, requests: []string{get}},
		{name: "refused", setup: func(p *notificationPeer) {
			p.answer = func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, strings.Repeat("a", 5000), http.StatusBadRequest)
			}
		}, requests: []string{get, post}, wantErr: "400 Bad Request", wantLog: strings.Repeat("a", 4096) + "... (truncated)"},
		{name: "not implemented", setup: func(p *notificationPeer) {
			p.answer = func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "shares disabled", http.StatusNotImplemented)
			}
		}, requests: []string{get, post}, wantLog: `"response":"shares disabled\n","message":"peer does not implement this notification"`},
		{name: "302 is not followed", setup: redirect(http.StatusFound), requests: []string{get, post}, wantErr: "302"},
		{name: "307 is not followed", setup: redirect(http.StatusTemporaryRedirect), requests: []string{get, post}, wantErr: "307"},
		{name: "connection dropped", setup: func(p *notificationPeer) {
			p.answer = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
		}, requests: []string{get, post}, wantErr: "EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newNotificationPeer(t)
			if tc.setup != nil {
				p.mu.Lock()
				tc.setup(p)
				p.mu.Unlock()
			}
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			err := loopbackClient().NewNotification(appctx.WithLogger(t.Context(), &logger), p.host(), unshared(t), newSigningKey(t))
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error %v, want %q", err, tc.wantErr)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if !slices.Equal(p.requests, tc.requests) {
				t.Fatalf("requests %v, want %v", p.requests, tc.requests)
			}
			// The log must be enough to find out why a peer did not get the notice.
			want := []string{"SHARE_UNSHARED", p.host(), tc.wantLog}
			if slices.Contains(tc.requests, post) {
				want = append(want, p.URL+"/ocm/notifications")
			}
			if tc.wantErr != "" {
				want = append(want, tc.wantErr, `\"providerId\":\"42\"`)
			}
			// Only a failure is a warning with the payload.
			if tc.wantErr == "" && (strings.Contains(logs.String(), `"level":"warn"`) || strings.Contains(logs.String(), "providerId")) {
				t.Errorf("logged as a failure: %s", logs.String())
			}
			for _, s := range want {
				if !strings.Contains(logs.String(), s) {
					t.Errorf("%q not logged: %s", s, logs.String())
				}
			}
		})
	}
}

func TestShareStatePayloadFixtures(t *testing.T) {
	for _, tc := range []struct {
		in   ShareStateNotification
		want string
	}{
		{
			ShareStateNotification{Type: NotificationShareUnshared, SenderDomain: "Provider.Example.org:8443", ResourceType: "file", ProviderID: " grant@provider %2F "},
			`{"notificationType":"SHARE_UNSHARED","senderDomain":"provider.example.org:8443","resourceType":"file","shareType":"user","notification":{"file":{"providerId":" grant@provider %2F "}}}`,
		},
		{
			ShareStateNotification{Type: NotificationShareAccepted, SenderDomain: "recipient.example.org", ResourceType: "folder", ProviderID: "7"},
			`{"notificationType":"SHARE_ACCEPTED","senderDomain":"recipient.example.org","resourceType":"folder","shareType":"user","notification":{"file":{"providerId":"7"}}}`,
		},
		{
			ShareStateNotification{Type: NotificationShareDeclined, SenderDomain: "recipient.example.org", ResourceType: "file", ProviderID: "7"},
			`{"notificationType":"SHARE_DECLINED","senderDomain":"recipient.example.org","resourceType":"file","shareType":"user","notification":{"file":{"providerId":"7"}}}`,
		},
		{
			ShareStateNotification{Type: NotificationShareChangePermission, SenderDomain: "provider.example.org", ResourceType: "file", ProviderID: "42", Permissions: []string{"read", "write"}},
			`{"notificationType":"SHARE_CHANGE_PERMISSION","senderDomain":"provider.example.org","resourceType":"file","shareType":"user","notification":{"file":{"providerId":"42","permissions":["read","write"]}}}`,
		},
		{
			ShareStateNotification{Type: NotificationShareChangePermission, SenderDomain: "provider.example.org", ResourceType: "file", ProviderID: "42"},
			`{"notificationType":"SHARE_CHANGE_PERMISSION","senderDomain":"provider.example.org","resourceType":"file","shareType":"user","notification":{"file":{"providerId":"42"}}}`,
		},
	} {
		n, err := tc.in.Build()
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(n)
		if err != nil || string(got) != tc.want {
			t.Errorf("wire %s (%v), want %s", got, err, tc.want)
		}
		// Our own receiver must understand what we send.
		if _, err := NewNotificationRegistry().Parse(got); err != nil {
			t.Errorf("receiver refuses %s: %v", got, err)
		}
	}
}

func TestShareStateBuildRejectsInvalidPayloads(t *testing.T) {
	for _, s := range []ShareStateNotification{
		{Type: NotificationShareUnshared, SenderDomain: "a.example.org", ProviderID: "1"},
		{Type: NotificationShareUnshared, SenderDomain: "a.example.org", ResourceType: "file"},
		{Type: NotificationShareUnshared, SenderDomain: "https://a.example.org", ResourceType: "file", ProviderID: "1"},
	} {
		if _, err := s.Build(); err == nil {
			t.Errorf("%+v accepted", s)
		}
	}
}

func TestNotificationSigningBehavior(t *testing.T) {
	key := newSigningKey(t)
	jwks, err := key.JWKS()
	if err != nil {
		t.Fatal(err)
	}
	p := newNotificationPeer(t)
	c := loopbackClient()
	base := c.client.Transport
	var posts atomic.Int32
	c.client.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		return base.RoundTrip(r)
	})
	if err := c.NewNotification(t.Context(), p.host(), unshared(t), nil); err == nil || posts.Load() != 0 {
		t.Fatalf("sent without a key: %v", err)
	}
	if err := c.NewNotification(t.Context(), p.host(), unshared(t), key); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := httpsig.Verify(p.post, p.body, p.URL, func() ([]byte, error) { return jwks, nil }); err != nil {
		t.Fatalf("the signature does not match the bytes received: %v", err)
	}
	if ct := p.post.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
}

func TestNotificationToUnusableHostMakesNoRequest(t *testing.T) {
	var requests atomic.Int32
	c := NewClient(time.Second, false)
	c.client.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("no request expected")
	})
	for _, domain := range []string{"", "a.example.org:0", "a.example.org:bad", "a%2eexample.org", "https://a.example.org", "x@a.example.org", "a.example.org/path"} {
		if err := c.NewNotification(t.Context(), domain, unshared(t), nil); err == nil || requests.Load() != 0 {
			t.Errorf("%q: error %v, %d requests", domain, err, requests.Load())
		}
	}
}

func TestNotificationLogsNoCredentials(t *testing.T) {
	p := newNotificationPeer(t)
	for _, tc := range []struct{ domain, endpoint string }{
		{domain: "user:s3cret@" + p.host()},
		{domain: p.host(), endpoint: "https://user:s3cret@peer.example/ocm"},
		{domain: p.host(), endpoint: "https://user:s3cret@peer.example:bad/ocm"},
	} {
		p.mu.Lock()
		p.disco.Endpoint = tc.endpoint
		p.mu.Unlock()
		var logs bytes.Buffer
		logger := zerolog.New(&logs).Level(zerolog.InfoLevel) // the discovery document is a debug line
		err := loopbackClient().NewNotification(appctx.WithLogger(t.Context(), &logger), tc.domain, unshared(t), newSigningKey(t))
		if err == nil || strings.Contains(err.Error()+logs.String(), "s3cret") || !strings.Contains(logs.String(), p.host()) {
			t.Errorf("%+v: error %v, log %s", tc, err, logs.String())
		}
	}
}

// The peer chooses the endpoint, so the public-only policy must cover it too.
func TestNotificationGuardedTransport(t *testing.T) {
	for name, endpoint := range map[string]string{
		"private address": "https://192.168.1.1:8443/ocm",
		"plain http":      "http://203.0.113.1/ocm",
	} {
		t.Run(name, func(t *testing.T) {
			p := newNotificationPeer(t)
			p.mu.Lock()
			p.disco.Endpoint = endpoint
			p.mu.Unlock()
			err := loopbackClient().NewNotification(t.Context(), p.host(), unshared(t), newSigningKey(t))
			if !errors.Is(err, ocmclient.ErrPolicyViolation) {
				t.Fatalf("error %v, want a policy violation", err)
			}
		})
	}
}
