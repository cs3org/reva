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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/reqres"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
)

const notificationTestEndpoint = "https://receiver.example.org:8443"

func newNotificationTestService(t *testing.T, mode string, gw gateway.GatewayAPIClient) *svc {
	t.Helper()
	stampGateway(gw)
	s, err := New(context.Background(), map[string]any{
		"gatewaysvc":     "localhost:0",
		"token_managers": map[string]any{"jwt": map[string]any{"secret": "test-only-jwt-secret"}},
		"http_sig_mode":  mode,
		"endpoint":       notificationTestEndpoint,
	})
	if err != nil {
		t.Fatalf("ocmd service: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	sv := s.(*svc)
	sv.notifications.ocmClient = NewPublicOnlyClientWithConfig(client.TransportConfig{AllowLoopback: true})
	return sv
}

func newNotificationsService(t *testing.T) (*svc, string) {
	t.Helper()
	disco := ocmDiscoveryServer(t, "webdav", "file")
	t.Cleanup(disco.Close)
	return newNotificationTestService(t, "permissive", &notificationsMockGW{}), disco.Listener.Addr().String()
}

type notificationsMockGW struct {
	gateway.GatewayAPIClient
}

func (m *notificationsMockGW) IsProviderAllowed(context.Context, *ocmprovider.IsProviderAllowedRequest, ...grpc.CallOption) (*ocmprovider.IsProviderAllowedResponse, error) {
	return &ocmprovider.IsProviderAllowedResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}, nil
}

func handlerFor(s *svc) http.Handler {
	r := router.New()
	s.Routes(r.Service("ocmd"))
	return r
}

var clientSeq atomic.Uint32

func newNotificationTestRequest(method, endpoint, body string) *http.Request {
	req := httptest.NewRequest(method, endpoint+mount+notificationsPath, strings.NewReader(body))
	req.RequestURI = req.URL.RequestURI()
	return req
}

func postNotification(t *testing.T, h http.Handler, contentType, body string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var logs bytes.Buffer
	logger := zerolog.New(&logs).Level(zerolog.DebugLevel)
	req := httptest.NewRequest(http.MethodPost, "/ocm/notifications", strings.NewReader(body))
	// Use separate clients so these requests do not exhaust one rate limit bucket.
	req.RemoteAddr = fmt.Sprintf("[2001:db8:%x::1]:1000", clientSeq.Add(1))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req = req.WithContext(appctx.WithLogger(req.Context(), &logger))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr, logs.String()
}

func checkResponse(t *testing.T, rr *httptest.ResponseRecorder, status int, apiCode reqres.APIErrorCode) {
	t.Helper()
	if rr.Code != status {
		t.Fatalf("status %d, want %d; body %s", rr.Code, status, rr.Body.String())
	}
	if status == http.StatusCreated {
		if rr.Body.Len() != 0 {
			t.Fatalf("201 has a body: %q", rr.Body.String())
		}
		return
	}
	var apiErr reqres.APIError
	if err := json.Unmarshal(rr.Body.Bytes(), &apiErr); err != nil || apiErr.Code != apiCode {
		t.Fatalf("error body %q", rr.Body.String())
	}
}

type grantGW struct {
	notificationsMockGW
	request *incoming.DeleteOCMIncomingShareRequest
	status  *rpc.Status
	err     error
}

func (g *grantGW) DeleteOCMIncomingShare(_ context.Context, req *incoming.DeleteOCMIncomingShareRequest, _ ...grpc.CallOption) (*incoming.DeleteOCMIncomingShareResponse, error) {
	g.request = req
	return &incoming.DeleteOCMIncomingShareResponse{Status: g.status}, g.err
}

func TestFailedShareChangeIsAServerError(t *testing.T) {
	key := newSigningKey(t)
	peer := signingServer(t, key)
	t.Cleanup(peer.Close)
	body := `{"notificationType":"SHARE_UNSHARED","senderDomain":"` + peer.Listener.Addr().String() + `","resourceType":"file","notification":{"file":{"providerId":"42"}}}`
	for name, gw := range map[string]*grantGW{
		"refused":       {status: &rpc.Status{Code: rpc.Code_CODE_PERMISSION_DENIED}},
		"gateway error": {status: &rpc.Status{Code: rpc.Code_CODE_OK}, err: errors.New("gateway error")},
	} {
		t.Run(name, func(t *testing.T) {
			req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, body)
			req.Header.Set("Content-Type", "application/json")
			if err := key.Sign(req, []byte(body)); err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			handlerFor(newNotificationTestService(t, "permissive", gw)).ServeHTTP(rr, req)
			checkResponse(t, rr, http.StatusInternalServerError, reqres.APIErrorServerError)
			if gw.request == nil || gw.request.RecipientType != 0 {
				t.Fatalf("expected withdrawal without a recipient filter, got %v", gw.request)
			}
		})
	}
}

func TestNotificationsReceiverMatrix(t *testing.T) {
	s, host := newNotificationsService(t)
	h := handlerFor(s)
	calls := 0
	for _, typ := range []string{NotificationShareAccepted, NotificationUserRemoved} {
		if err := s.notifications.registry.SetHandler(typ, TypeHandlerFunc(func(context.Context, *Notification) error { calls++; return nil })); err != nil {
			t.Fatal(err)
		}
	}
	envelope := `"senderDomain":"` + host + `","resourceType":"file"`
	valid := `{"notificationType":"SHARE_ACCEPTED",` + envelope + `,"notification":{"file":{"providerId":"42"}}}`
	for _, tc := range []struct {
		name, contentType, body string
		status, calls           int
		apiCode                 reqres.APIErrorCode
		ignored                 bool
	}{
		{"known", "application/json", valid, 201, 1, "", false},
		{"charset", "application/json; charset=utf-8", valid, 201, 1, "", false},
		{"unknown", "application/json", `{"notificationType":"FUTURE",` + envelope + `}`, 201, 0, "", true},
		{"padded", "application/json", `{"notificationType":" SHARE_ACCEPTED ",` + envelope + `}`, 201, 0, "", true},
		{"whitespace", "application/json", `{"notificationType":" \t",` + envelope + `}`, 201, 0, "", true},
		{"known unhandled", "application/json", `{"notificationType":"SHARE_DECLINED",` + envelope + `,"notification":{"file":{"providerId":"42"}}}`, 501, 0, reqres.APIErrorUnimplemented, false},
		{"malformed JSON", "application/json", `{`, 400, 0, reqres.APIErrorInvalidParameter, false},
		{"invalid envelope", "application/json", `{"notificationType":"FUTURE","resourceType":"file"}`, 400, 0, reqres.APIErrorInvalidParameter, false},
		{"invalid known payload", "application/json", `{"notificationType":"USER_REMOVED","senderDomain":"` + host + `","shareType":"user","notification":{"user":{"userId":"invalid"}}}`, 400, 0, reqres.APIErrorInvalidParameter, false},
		{"invalid request", "application/json", `{"notificationType":"REQUEST_RESHARE",` + envelope + `,"notification":{"file":{"shareWith":"b@peer.example"}}}`, 400, 0, reqres.APIErrorInvalidParameter, false},
		{"non JSON", "text/plain", valid, 400, 0, reqres.APIErrorInvalidParameter, false},
		{"missing content type", "", valid, 400, 0, reqres.APIErrorInvalidParameter, false},
		{"oversized", "application/json", valid + strings.Repeat(" ", maxRequestBody), 400, 0, reqres.APIErrorInvalidParameter, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls
			rr, logs := postNotification(t, h, tc.contentType, tc.body)
			checkResponse(t, rr, tc.status, tc.apiCode)
			if tc.status == http.StatusCreated && rr.Header().Get("Content-Type") != "" {
				t.Fatalf("201 has content-type %q", rr.Header().Get("Content-Type"))
			}
			if calls-before != tc.calls {
				t.Fatalf("handler calls %d, want %d", calls-before, tc.calls)
			}
			if tc.ignored && !strings.Contains(logs, `"outcome":"ignored"`) {
				t.Fatalf("incorrect ignored diagnostic: %s", logs)
			}
		})
	}
}

func TestNotificationsLogsWithoutPayload(t *testing.T) {
	s, host := newNotificationsService(t)
	for _, tc := range []struct {
		name, typ, payload string
		status             int
	}{
		{"unsupported", "SHARE_ACCEPTED", `,"file":{"providerId":"42"}`, 501},
		{"schema", "SHARE_ACCEPTED", "", 400},
		{"unknown", "caller-type-marker", "", 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"notificationType":"` + tc.typ + `","senderDomain":"` + host + `","resourceType":"file","sharedSecret":"secret-marker","notification":{"message":"payload-marker"` + tc.payload + `}}`
			rr, logs := postNotification(t, handlerFor(s), "application/json", body)
			if rr.Code != tc.status {
				t.Fatalf("status %d, want %d", rr.Code, tc.status)
			}
			for _, marker := range []string{"secret-marker", "payload-marker", "has_shared_secret", "caller-type-marker"} {
				if strings.Contains(logs+rr.Body.String(), marker) {
					t.Fatalf("confidential or retired field in diagnostics: %s %s", rr.Body.String(), logs)
				}
			}
		})
	}
}

func TestNotificationsDefaultHandlersMakeNoEffectCalls(t *testing.T) {
	unrelatedPeer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected outbound request %s %s", r.Method, r.URL)
	}))
	t.Cleanup(unrelatedPeer.Close)
	s, host := newNotificationsService(t)
	h := handlerFor(s)
	for _, typ := range []string{"SHARE_ACCEPTED", "SHARE_DECLINED"} {
		rr, _ := postNotification(t, h, "application/json", `{"notificationType":"`+typ+`","senderDomain":"`+host+`","resourceType":"file","notification":{"file":{"providerId":"42"}}}`)
		checkResponse(t, rr, http.StatusNotImplemented, reqres.APIErrorUnimplemented)
	}
	userHost := strings.TrimPrefix(unrelatedPeer.URL, "http://")
	rr, _ := postNotification(t, h, "application/json", `{"notificationType":"USER_REMOVED","senderDomain":"`+host+`","shareType":"user","notification":{"user":{"userId":"alice@`+userHost+`"}}}`)
	checkResponse(t, rr, http.StatusNotImplemented, reqres.APIErrorUnimplemented)
}

func TestNotificationsDiagnosticsCarryNoCallerText(t *testing.T) {
	s, host := newNotificationsService(t)
	key := "key-marker-" + strings.Repeat("k", 108)
	const value = "secret-value-marker-0b5e"
	for _, tc := range []struct {
		name, extra, payload string
		status               int
		apiCode              reqres.APIErrorCode
	}{
		{"malformed", `"` + key + `":"` + value + `",`, `"` + key + `":"` + value + `"`, 400, reqres.APIErrorInvalidParameter},
		{"opaque envelope string", `"sharedSecret":"` + value + `","` + key + `":42,`, `"file":{"providerId":"42"}`, 501, reqres.APIErrorUnimplemented},
		{"opaque envelope number", `"sharedSecret":42,`, `"file":{"providerId":"42"},"` + key + `":{"value":"` + value + `"}`, 501, reqres.APIErrorUnimplemented},
		{"opaque envelope object", `"sharedSecret":{"value":"` + value + `"},`, `"file":{"providerId":"42"}`, 501, reqres.APIErrorUnimplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"notificationType":"SHARE_ACCEPTED","senderDomain":"` + host + `","resourceType":"file",` + tc.extra + `"notification":{` + tc.payload + `}}`
			rr, logs := postNotification(t, handlerFor(s), "application/json", body)
			checkResponse(t, rr, tc.status, tc.apiCode)
			if strings.Contains(rr.Body.String()+logs, key) || strings.Contains(rr.Body.String()+logs, value) {
				t.Fatalf("caller text in diagnostics: %s %s", rr.Body.String(), logs)
			}
		})
	}
}

func TestNotificationsHandlerFailure(t *testing.T) {
	s, host := newNotificationsService(t)
	body := `{"notificationType":"SHARE_ACCEPTED","senderDomain":"` + host + `","resourceType":"file","notification":{"message":"payload-marker","file":{"providerId":"payload-marker"}}}`
	for _, fail := range []bool{true, false} {
		t.Run(fmt.Sprintf("fail=%t", fail), func(t *testing.T) {
			calls := 0
			if err := s.notifications.registry.SetHandler(NotificationShareAccepted, TypeHandlerFunc(func(context.Context, *Notification) error {
				calls++
				if fail {
					return errors.New("handler-error-marker payload-marker")
				}
				return nil
			})); err != nil {
				t.Fatal(err)
			}
			rr, logs := postNotification(t, handlerFor(s), "application/json", body)
			if calls != 1 {
				t.Fatalf("handler calls %d, want 1", calls)
			}
			if strings.Contains(logs+rr.Body.String(), "handler-error-marker") || strings.Contains(logs+rr.Body.String(), "payload-marker") {
				t.Fatal("handler error or payload appeared in diagnostics")
			}
			if fail {
				if !strings.Contains(logs, `"type":"SHARE_ACCEPTED"`) {
					t.Fatal("missing notification type in failure log")
				}
				checkResponse(t, rr, 500, reqres.APIErrorServerError)
				var apiErr reqres.APIError
				if err := json.Unmarshal(rr.Body.Bytes(), &apiErr); err != nil || apiErr.Message != "error handling OCM notification" {
					t.Fatalf("unexpected failure response: %s", rr.Body.String())
				}
			} else {
				checkResponse(t, rr, 201, "")
			}
		})
	}
}

type notificationsDenyGW struct {
	gateway.GatewayAPIClient
}

func (m *notificationsDenyGW) IsProviderAllowed(context.Context, *ocmprovider.IsProviderAllowedRequest, ...grpc.CallOption) (*ocmprovider.IsProviderAllowedResponse, error) {
	return &ocmprovider.IsProviderAllowedResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_PERMISSION_DENIED, Message: "policy denial"},
	}, nil
}

func TestNotificationsSignatureModeMatrix(t *testing.T) {
	body := func(domain string) string {
		return `{"notificationType":"SHARE_ACCEPTED","senderDomain":"` + domain + `","resourceType":"file","notification":{"file":{"providerId":"42"}}}`
	}

	t.Run("permissive unsigned advertiser rejected", func(t *testing.T) {
		key := newSigningKey(t)
		peer := signingServer(t, key)
		t.Cleanup(peer.Close)
		h := handlerFor(newNotificationTestService(t, "permissive", &notificationsMockGW{}))
		rr, _ := postNotification(t, h, "application/json", body(peer.Listener.Addr().String()))
		checkResponse(t, rr, http.StatusUnauthorized, reqres.APIErrorUnauthenticated)
	})

	t.Run("strict unsigned nonadvertiser rejected", func(t *testing.T) {
		peer := ocmDiscoveryServer(t, "webdav", "file")
		t.Cleanup(peer.Close)
		h := handlerFor(newNotificationTestService(t, "strict", &notificationsMockGW{}))
		rr, _ := postNotification(t, h, "application/json", body(peer.Listener.Addr().String()))
		checkResponse(t, rr, http.StatusUnauthorized, reqres.APIErrorUnauthenticated)
	})

	t.Run("permissive unsigned nonadvertiser accepted", func(t *testing.T) {
		peer := ocmDiscoveryServer(t, "webdav", "file")
		t.Cleanup(peer.Close)
		h := handlerFor(newNotificationTestService(t, "permissive", &notificationsMockGW{}))
		rr, _ := postNotification(t, h, "application/json", body(peer.Listener.Addr().String()))
		checkResponse(t, rr, http.StatusNotImplemented, reqres.APIErrorUnimplemented)
	})

	t.Run("valid signature accepted in strict mode", func(t *testing.T) {
		key := newSigningKey(t)
		peer := signingServer(t, key)
		t.Cleanup(peer.Close)
		h := handlerFor(newNotificationTestService(t, "strict", &notificationsMockGW{}))
		payload := body(peer.Listener.Addr().String())
		req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, payload)
		req.Header.Set("Content-Type", "application/json")
		if err := key.Sign(req, []byte(payload)); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		checkResponse(t, rr, http.StatusNotImplemented, reqres.APIErrorUnimplemented)
	})

	t.Run("tampered body rejected in both modes", func(t *testing.T) {
		for _, mode := range []string{"permissive", "strict"} {
			t.Run(mode, func(t *testing.T) {
				key := newSigningKey(t)
				peer := signingServer(t, key)
				t.Cleanup(peer.Close)
				h := handlerFor(newNotificationTestService(t, mode, &notificationsMockGW{}))
				payload := body(peer.Listener.Addr().String())
				req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, payload)
				req.Header.Set("Content-Type", "application/json")
				// Sign altered bytes but send the original body.
				other := strings.Replace(payload, `"42"`, `"43"`, 1)
				if err := key.Sign(req, []byte(other)); err != nil {
					t.Fatal(err)
				}
				tampered := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, payload)
				tampered.Header = req.Header
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, tampered)
				if rr.Code != http.StatusUnauthorized {
					t.Fatalf("tampered body: status %d, want 401", rr.Code)
				}
			})
		}
	})

	t.Run("policy denial rejects before any effect", func(t *testing.T) {
		key := newSigningKey(t)
		peer := signingServer(t, key)
		t.Cleanup(peer.Close)
		h := handlerFor(newNotificationTestService(t, "permissive", &notificationsDenyGW{}))
		payload := body(peer.Listener.Addr().String())
		req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, payload)
		req.Header.Set("Content-Type", "application/json")
		if err := key.Sign(req, []byte(payload)); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		checkResponse(t, rr, http.StatusForbidden, reqres.APIErrorUntrustedService)
	})

	t.Run("unknown valid type authenticates first", func(t *testing.T) {
		key := newSigningKey(t)
		peer := signingServer(t, key)
		t.Cleanup(peer.Close)
		h := handlerFor(newNotificationTestService(t, "strict", &notificationsMockGW{}))
		payload := `{"notificationType":"EXAMPLE_FUTURE","senderDomain":"` + peer.Listener.Addr().String() + `","resourceType":"file"}`
		req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, payload)
		req.Header.Set("Content-Type", "application/json")
		unsigned := httptest.NewRecorder()
		h.ServeHTTP(unsigned, req)
		checkResponse(t, unsigned, http.StatusUnauthorized, reqres.APIErrorUnauthenticated)
		req = newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, payload)
		req.Header.Set("Content-Type", "application/json")
		if err := key.Sign(req, []byte(payload)); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		checkResponse(t, rr, http.StatusCreated, "")
	})

	t.Run("malformed known type stays 400 with a valid signature", func(t *testing.T) {
		key := newSigningKey(t)
		peer := signingServer(t, key)
		t.Cleanup(peer.Close)
		h := handlerFor(newNotificationTestService(t, "strict", &notificationsMockGW{}))
		payload := `{"notificationType":"USER_REMOVED","senderDomain":"` + peer.Listener.Addr().String() + `","shareType":"group","notification":{"user":{"userId":"alice@` + peer.Listener.Addr().String() + `"}}}`
		req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, payload)
		req.Header.Set("Content-Type", "application/json")
		if err := key.Sign(req, []byte(payload)); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		checkResponse(t, rr, http.StatusBadRequest, reqres.APIErrorInvalidParameter)
	})

	t.Run("undiscoverable sender is a fixed dependency error", func(t *testing.T) {
		h := handlerFor(newNotificationTestService(t, "permissive", &notificationsMockGW{}))
		rr, _ := postNotification(t, h, "application/json", body("192.0.2.1"))
		checkResponse(t, rr, http.StatusInternalServerError, reqres.APIErrorServerError)
		if strings.Contains(rr.Body.String(), "192.0.2.1") {
			t.Fatalf("untrusted sender value leaked into the response")
		}
	})
}

func TestSignedCollectionNotification(t *testing.T) {
	key := newSigningKey(t)
	peer := signingServer(t, key)
	t.Cleanup(peer.Close)
	sender := peer.Listener.Addr().String()
	service := newNotificationTestService(t, "strict", &notificationsMockGW{})
	grants := &recordingHandler{}
	if err := service.notifications.registry.SetHandler(NotificationShareDeclined, grants); err != nil {
		t.Fatal(err)
	}
	h := handlerFor(service)
	const local = "owner@receiver.example.org:8443"
	const scope = `"resourceType":"collection","collectionId":"catalog-7"`
	const request = scope + `,"shareType":"user"`
	requester := "user@directory@" + sender
	collection := func(owner, recipient, permissions string) string {
		return fmt.Sprintf(`{"collection":{"owner":%q,"shareWith":%q,"permissions":%s}}`, owner, recipient, permissions)
	}
	for _, tc := range []struct {
		name, typ, address, payload string
		want                        int
	}{
		{"request", "REQUEST_SHARE", request, collection(local, requester, "[]"), 501},
		{"missing ID", "REQUEST_SHARE", `"resourceType":"collection","shareType":"user"`, collection(local, requester, "[]"), 400},
		{"missing share type", "REQUEST_SHARE", scope, collection(local, requester, "[]"), 400},
		{"wrong resource type", "REQUEST_SHARE", strings.Replace(request, `"collection"`, `"file"`, 1), collection(local, requester, "[]"), 400},
		{"creation size on request", "REQUEST_SHARE", request + `,"collectionSize":1`, collection(local, requester, "[]"), 400},
		{"missing permissions", "REQUEST_SHARE", request, fmt.Sprintf(`{"collection":{"owner":%q,"shareWith":%q}}`, local, requester), 400},
		{"unknown permission", "REQUEST_SHARE", request, collection(local, requester, `["unknown"]`), 400},
		{"malformed recipient", "REQUEST_SHARE", request, collection(local, "user", "[]"), 400},
		{"decline", "SHARE_DECLINED", scope, fmt.Sprintf(`{"collection":{"shareWith":%q},"file":{"providerId":"grant-1"}}`, local), 501},
		{"decline with collection size", "SHARE_DECLINED", scope + `,"collectionSize":1`, fmt.Sprintf(`{"collection":{"shareWith":%q}}`, local), 501},
		{"decline without target", "SHARE_DECLINED", scope, `{"file":{"providerId":"grant-1"}}`, 400},
		{"file decline", "SHARE_DECLINED", `"resourceType":"file"`, `{"file":{"providerId":"grant-1"}}`, 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"notificationType":%q,"senderDomain":%q,%s,"notification":%s}`, tc.typ, sender, tc.address, tc.payload)
			req := newNotificationTestRequest(http.MethodPost, notificationTestEndpoint, body)
			req.Header.Set("Content-Type", "application/json")
			if err := key.Sign(req, []byte(body)); err != nil {
				t.Fatal(err)
			}
			before := len(grants.seen)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.want {
				t.Errorf("status %d, want %d", rr.Code, tc.want)
			}
			// Only the ordinary file decline reaches the grant handler.
			want := 0
			if tc.want == http.StatusCreated {
				want = 1
			}
			if calls := len(grants.seen) - before; calls != want {
				t.Errorf("file grant handler calls %d, want %d", calls, want)
			}
		})
	}
}
