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

package ocmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/reqres"
	"github.com/cs3org/reva/v3/internal/http/services/wellknown"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
)

type notificationPolicyTrace struct {
	gateway.GatewayAPIClient
	record   func(string)
	deny     bool
	missing  string
	provider *ocmprovider.ProviderInfo
}

const policyErrorMarker = "policy-detail-marker"

func (g *notificationPolicyTrace) IsProviderAllowed(_ context.Context, req *ocmprovider.IsProviderAllowedRequest, _ ...grpc.CallOption) (*ocmprovider.IsProviderAllowedResponse, error) {
	g.record("policy")
	g.provider = req.GetProvider()
	if g.missing == "response" {
		return nil, nil
	}
	if g.missing == "status" {
		return &ocmprovider.IsProviderAllowedResponse{}, nil
	}
	if g.missing == "error" {
		return nil, errors.New(policyErrorMarker)
	}
	if g.missing == "internal" {
		return &ocmprovider.IsProviderAllowedResponse{Status: &rpc.Status{Code: rpc.Code_CODE_INTERNAL, Message: policyErrorMarker}}, nil
	}
	code := rpc.Code_CODE_OK
	if g.deny {
		code = rpc.Code_CODE_PERMISSION_DENIED
	}
	if g.missing == "unauthenticated" {
		code = rpc.Code_CODE_UNAUTHENTICATED
	}
	return &ocmprovider.IsProviderAllowedResponse{Status: &rpc.Status{Code: code}}, nil
}

func TestNotificationsIngressOrder(t *testing.T) {
	for _, tc := range []struct {
		name, kind        string
		want              int
		sequence          string
		trustForwardedFor bool
	}{
		{"malformed", "malformed", http.StatusBadRequest, "", false},
		{"denied", "denied", http.StatusForbidden, "policy", false},
		{"unauthenticated provider with forwarding enabled", "unauthenticated", http.StatusForbidden, "policy", true},
		{"policy backend failure", "internal", http.StatusInternalServerError, "policy", false},
		{"nil response", "response", http.StatusInternalServerError, "policy", false},
		{"nil status", "status", http.StatusInternalServerError, "policy", false},
		{"policy error", "error", http.StatusInternalServerError, "policy", false},
		{"unsigned", "unsigned", http.StatusUnauthorized, "policy,discovery", false},
		{"signed", "signed", http.StatusCreated, "policy,discovery,jwks,dispatch", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var events []string
			record := func(event string) { mu.Lock(); defer mu.Unlock(); events = append(events, event) }
			key := newSigningKey(t)
			jwks, err := key.JWKS()
			if err != nil {
				t.Fatal(err)
			}
			var senderHost string
			mux := http.NewServeMux()
			mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
				if r.Host != senderHost {
					t.Errorf("discovery host %q, want %q", r.Host, senderHost)
				}
				record("discovery")
				_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{Endpoint: "http://" + r.Host, Capabilities: []string{"http-sig"}, JwksURI: "http://" + r.Host + "/jwks"})
			})
			mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) { record("jwks"); _, _ = w.Write(jwks) })
			peer := httptest.NewServer(mux)
			t.Cleanup(peer.Close)
			sender := peer.Listener.Addr().String()
			if tc.kind == "denied" {
				sender = "PEER.EXAMPLE:8443"
			}
			senderHost = strings.ToLower(sender)
			policy := &notificationPolicyTrace{record: record, deny: tc.kind == "denied", missing: tc.kind}
			sv := newNotificationTestService(t, "strict", policy)
			if tc.trustForwardedFor {
				sv.Conf.TrustForwardedFor = true
				sv.notifications.init(sv.Conf)
			}
			if err := sv.notifications.registry.SetHandler(NotificationShareUnshared, TypeHandlerFunc(func(context.Context, *Notification) error { record("dispatch"); return nil })); err != nil {
				t.Fatal(err)
			}
			body := `{"notificationType":"SHARE_UNSHARED","senderDomain":"` + sender + `","resourceType":"file","notification":{"file":{"providerId":"42"}}}`
			if tc.kind == "malformed" {
				body = "{"
			}
			req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, body)
			req.Header.Set("Content-Type", "application/json")
			remoteIP := fmt.Sprintf("2001:db8:%x::1", clientSeq.Add(1))
			req.RemoteAddr = "[" + remoteIP + "]:1000"
			const forwardedIP = "198.51.100.2"
			req.Header.Set("X-Forwarded-For", "198.51.100.1, "+forwardedIP)
			if tc.kind == "signed" || tc.want == http.StatusForbidden {
				if err := key.Sign(req, []byte(body)); err != nil {
					t.Fatal(err)
				}
			}
			rr := httptest.NewRecorder()
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			req = req.WithContext(appctx.WithLogger(req.Context(), &logger))
			handlerFor(sv).ServeHTTP(rr, req)
			mu.Lock()
			got := strings.Join(events, ",")
			mu.Unlock()
			if rr.Code != tc.want || got != tc.sequence {
				t.Fatalf("status %d, sequence %q; want %d, %q", rr.Code, got, tc.want, tc.sequence)
			}
			if tc.kind != "malformed" {
				wantIP := remoteIP
				if tc.trustForwardedFor {
					wantIP = forwardedIP
				}
				if got := policy.provider.GetDomain(); got != senderHost {
					t.Errorf("policy sender %q, want %q", got, senderHost)
				}
				services := policy.provider.GetServices()
				if len(services) != 1 || services[0].GetHost() != wantIP {
					t.Errorf("policy services %v, want one service with host %q", services, wantIP)
				}
			}
			if tc.kind == "response" || tc.kind == "status" {
				checkResponse(t, rr, 500, reqres.APIErrorServerError)
				var apiErr reqres.APIError
				if err := json.Unmarshal(rr.Body.Bytes(), &apiErr); err != nil || apiErr.Message != "invalid provider policy response" {
					t.Fatalf("unexpected dependency response: %s", rr.Body.String())
				}
			}
			if tc.want == http.StatusForbidden {
				checkResponse(t, rr, http.StatusForbidden, reqres.APIErrorUntrustedService)
			}
			if tc.kind == "internal" {
				checkResponse(t, rr, http.StatusInternalServerError, reqres.APIErrorServerError)
			}
			if strings.Contains(logs.String()+rr.Body.String(), policyErrorMarker) {
				t.Fatal("provider policy error detail appeared in the response or logs")
			}
		})
	}
}

func TestNotificationsSignatureRejectsTampering(t *testing.T) {
	const marker = "untrusted-key-marker"
	for _, tc := range []struct {
		name string
		kind string
		want int
	}{
		{"valid", "valid", http.StatusCreated},
		{"different method", "method", http.StatusUnauthorized},
		{"different public port", "port", http.StatusUnauthorized},
		{"missing signed length", "length", http.StatusUnauthorized},
		{"wrong key", "key", http.StatusUnauthorized},
		{"expired signature", "expired", http.StatusUnauthorized},
		{"future signature", "future", http.StatusUnauthorized},
		{"unknown key id", "keyid", http.StatusUnauthorized},
		{"malformed signature", "signature", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := newSigningKey(t)
			peer := signingServer(t, key)
			t.Cleanup(peer.Close)
			sv := newNotificationTestService(t, "strict", &notificationsMockGW{})
			handled := &recordingHandler{}
			if err := sv.notifications.registry.SetHandler(NotificationShareUnshared, handled); err != nil {
				t.Fatal(err)
			}
			body := `{"notificationType":"SHARE_UNSHARED","senderDomain":"` + peer.Listener.Addr().String() + `","resourceType":"file","notification":{"file":{"providerId":"42"}}}`
			signEndpoint := notificationTestEndpoint
			method := http.MethodPost
			if tc.kind == "method" {
				method = http.MethodGet
			}
			if tc.kind == "port" {
				signEndpoint = "https://receiver.example.org:9443"
			}
			req := newNotificationTestRequest(method, signEndpoint, body)
			req.Header.Set("Content-Type", "application/json")
			signer := key
			if tc.kind == "key" {
				signer = newSigningKey(t)
			}
			if tc.kind == "expired" || tc.kind == "future" {
				when := time.Now().Add(-10 * time.Minute)
				if tc.kind == "future" {
					when = time.Now().Add(10 * time.Minute)
				}
				synctest.Test(t, func(t *testing.T) {
					time.Sleep(time.Until(when))
					if err := signer.Sign(req, []byte(body)); err != nil {
						t.Fatal(err)
					}
				})
			} else if err := signer.Sign(req, []byte(body)); err != nil {
				t.Fatal(err)
			}
			req.Method = http.MethodPost
			if tc.kind != "port" {
				req.Host = "localhost:9143"
			}
			if tc.kind == "length" {
				req.Header.Del("Content-Length")
			}
			if tc.kind == "keyid" {
				req.Header.Set("Signature-Input", strings.Replace(req.Header.Get("Signature-Input"), key.ID, marker, 1))
			}
			if tc.kind == "signature" {
				req.Header.Set("Signature", marker)
			}
			req.RemoteAddr = fmt.Sprintf("[2001:db8:%x::1]:1000", clientSeq.Add(1))
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			req = req.WithContext(appctx.WithLogger(req.Context(), &logger))
			rr := httptest.NewRecorder()
			handlerFor(sv).ServeHTTP(rr, req)
			if rr.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rr.Code, tc.want, rr.Body.String())
			}
			if tc.want != http.StatusCreated && len(handled.seen) != 0 {
				t.Fatal("rejected request reached the notification handler")
			}
			if tc.want == http.StatusCreated && len(handled.seen) != 1 {
				t.Fatal("valid signed request did not reach the notification handler")
			}
			if strings.Contains(rr.Body.String(), marker) || strings.Contains(logs.String(), marker) {
				t.Fatal("untrusted signature input appeared in response or logs")
			}
			if tc.want == http.StatusUnauthorized && !strings.Contains(logs.String(), `"peer":"`+peer.Listener.Addr().String()+`"`) {
				t.Error("signature failure log lacks the peer")
			}
		})
	}
}

func TestNotificationsUnimplementedRequestAuthenticatesFirst(t *testing.T) {
	key := newSigningKey(t)
	peer := signingServer(t, key)
	t.Cleanup(peer.Close)
	sv := newNotificationTestService(t, "strict", &notificationsMockGW{})
	body := `{"notificationType":"REQUEST_RESHARE","senderDomain":"` + peer.Listener.Addr().String() + `","resourceType":"file","notification":{"file":{"providerId":"42","shareWith":"b@b.example.org"}}}`
	for _, signature := range []string{"unsigned", "valid", "tampered"} {
		t.Run(signature, func(t *testing.T) {
			req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, body)
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = fmt.Sprintf("[2001:db8:%x::1]:1000", clientSeq.Add(1))
			if signature != "unsigned" {
				if err := key.Sign(req, []byte(body)); err != nil {
					t.Fatal(err)
				}
			}
			if signature == "tampered" {
				req.Header.Set("Signature", "invalid-signature")
			}
			rr := httptest.NewRecorder()
			handlerFor(sv).ServeHTTP(rr, req)
			want, code := http.StatusUnauthorized, reqres.APIErrorUnauthenticated
			if signature == "valid" {
				want, code = http.StatusNotImplemented, reqres.APIErrorUnimplemented
			}
			checkResponse(t, rr, want, code)
		})
	}
}

func TestNotificationDiscoveryDoesNotLogPeerResponse(t *testing.T) {
	const marker = "untrusted-discovery-marker"
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(marker))
	}))
	t.Cleanup(peer.Close)
	sv := newNotificationTestService(t, "strict", &notificationsMockGW{})
	body := `{"notificationType":"SHARE_UNSHARED","senderDomain":"` + peer.Listener.Addr().String() + `","resourceType":"file","notification":{"file":{"providerId":"42"}}}`
	req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, body)
	req.Header.Set("Content-Type", "application/json")
	var logs bytes.Buffer
	logger := zerolog.New(&logs).Level(zerolog.DebugLevel)
	req = req.WithContext(appctx.WithLogger(req.Context(), &logger))
	rr := httptest.NewRecorder()
	handlerFor(sv).ServeHTTP(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", rr.Code)
	}
	if strings.Contains(logs.String(), marker) || strings.Contains(rr.Body.String(), marker) {
		t.Fatal("discovery response appeared in the notification logs or response")
	}
	if strings.Contains(logs.String(), "malformed OCM discovery response") {
		t.Fatal("shared discovery diagnostics appeared in notification logs")
	}
}

func TestNotificationDiscoveryUsesNetworkPolicy(t *testing.T) {
	key := newSigningKey(t)
	peer := signingServer(t, key)
	t.Cleanup(peer.Close)
	sv := newNotificationTestService(t, "strict", &notificationsMockGW{})
	body := unsupportedReshareNotice(peer.Listener.Addr().String())
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowLoopback=%t", allow), func(t *testing.T) {
			sv.notifications.ocmClient = NewPublicOnlyClientWithConfig(client.TransportConfig{AllowLoopback: allow})
			req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, body)
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = fmt.Sprintf("[2001:db8:%x::1]:1000", clientSeq.Add(1))
			if err := key.Sign(req, []byte(body)); err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			handlerFor(sv).ServeHTTP(rr, req)
			want := http.StatusInternalServerError
			if allow {
				want = http.StatusNotImplemented
			}
			if rr.Code != want {
				t.Fatalf("status %d, want %d: %s", rr.Code, want, rr.Body.String())
			}
		})
	}
}

type discoveryURLRecorder struct {
	mu   sync.Mutex
	urls []string
}

func (d *discoveryURLRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.urls = append(d.urls, r.URL.String())
	return nil, errors.New("recorded")
}

func TestNotificationDiscoveryUsesExactSenderHost(t *testing.T) {
	for _, tc := range []struct{ sender, want string }{
		{"localhost.example.org", "https://localhost.example.org/.well-known/ocm"},
		{"127.0.0.1.example.org:8443", "https://127.0.0.1.example.org:8443/.well-known/ocm"},
		{"[2001:db8::1]:8443", "https://[2001:db8::1]:8443/.well-known/ocm"},
		{"localhost:8443", "http://localhost:8443/.well-known/ocm"},
		{"127.0.0.1", "http://127.0.0.1/.well-known/ocm"},
	} {
		t.Run(tc.sender, func(t *testing.T) {
			sv := newNotificationTestService(t, "strict", &notificationsMockGW{})
			rec := &discoveryURLRecorder{}
			sv.notifications.ocmClient = &OCMClient{client: &http.Client{Transport: rec}}
			body := `{"notificationType":"SHARE_UNSHARED","senderDomain":"` + tc.sender + `","resourceType":"file","notification":{"file":{"providerId":"42"}}}`
			rr, logs := postNotification(t, handlerFor(sv), "application/json", body)
			checkResponse(t, rr, http.StatusInternalServerError, reqres.APIErrorServerError)
			if !strings.Contains(logs, `"peer":"`+tc.sender+`"`) || !strings.Contains(logs, `"error":"`) {
				t.Error("discovery failure log lacks the peer or cause")
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if len(rec.urls) == 0 || rec.urls[0] != tc.want {
				t.Fatalf("discovery requests %q, want first %q", rec.urls, tc.want)
			}
		})
	}
}
