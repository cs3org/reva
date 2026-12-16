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
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	gatewaypb "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocmincoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/reqres"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
)

type policyStatusGateway struct {
	sharesMockGW
	providerCode      rpc.Code
	providerErr       error
	contactCode       rpc.Code
	contactErr        error
	registrationCalls int
}

func (g *policyStatusGateway) IsProviderAllowed(
	context.Context,
	*ocmprovider.IsProviderAllowedRequest,
	...grpc.CallOption,
) (*ocmprovider.IsProviderAllowedResponse, error) {
	if g.providerErr != nil {
		return nil, g.providerErr
	}
	return &ocmprovider.IsProviderAllowedResponse{Status: &rpc.Status{Code: g.providerCode}}, nil
}

func (g *policyStatusGateway) GetAcceptedUser(
	ctx context.Context,
	req *invitepb.GetAcceptedUserRequest,
	opts ...grpc.CallOption,
) (*invitepb.GetAcceptedUserResponse, error) {
	if g.contactErr != nil {
		return nil, g.contactErr
	}
	if g.contactCode == rpc.Code_CODE_INVALID {
		return g.sharesMockGW.GetAcceptedUser(ctx, req, opts...)
	}
	return &invitepb.GetAcceptedUserResponse{Status: &rpc.Status{Code: g.contactCode}}, nil
}

func (g *policyStatusGateway) Authenticate(
	context.Context,
	*gatewaypb.AuthenticateRequest,
	...grpc.CallOption,
) (*gatewaypb.AuthenticateResponse, error) {
	g.registrationCalls++
	return nil, errors.New("fixture stops after the registration attempt")
}

func TestCreateSharePolicyStatus(t *testing.T) {
	const payload = `{
	  "shareWith": "recipient@receiver.example.test",
	  "name": "document.txt",
	  "providerId": "fixture-resource",
	  "owner": "owner@sender.example.test",
	  "sender": "owner@sender.example.test",
	  "shareType": "user",
	  "resourceType": "file",
	  "protocol": {"webdav": {"sharedSecret": "fixture-placeholder", "permissions": ["read"],
	                          "uri": "https://sender.example.test/ocm/file"}}
	}`
	for _, tc := range []struct {
		name         string
		providerCode rpc.Code
		providerErr  error
		contactCode  rpc.Code
		contactErr   error
		autoAllowed  bool
		wantStatus   int
		wantCode     reqres.APIErrorCode
	}{
		{
			name: "provider not listed", providerCode: rpc.Code_CODE_NOT_FOUND,
			wantStatus: http.StatusForbidden, wantCode: reqres.APIErrorUntrustedService,
		},
		{
			name: "provider denied", providerCode: rpc.Code_CODE_PERMISSION_DENIED,
			wantStatus: http.StatusForbidden, wantCode: reqres.APIErrorUntrustedService,
		},
		{
			name: "mentix rejects sender address", providerCode: rpc.Code_CODE_INVALID_ARGUMENT,
			wantStatus: http.StatusForbidden, wantCode: reqres.APIErrorUntrustedService,
		},
		{
			name: "contact missing without auto-accept", providerCode: rpc.Code_CODE_OK,
			contactCode: rpc.Code_CODE_NOT_FOUND,
			wantStatus:  http.StatusForbidden, wantCode: reqres.APIErrorUntrustedService,
		},
		{
			name: "provider internal failure", providerCode: rpc.Code_CODE_INTERNAL,
			wantStatus: http.StatusInternalServerError, wantCode: reqres.APIErrorServerError,
		},
		{
			name: "provider unavailable", providerCode: rpc.Code_CODE_UNAVAILABLE,
			wantStatus: http.StatusInternalServerError, wantCode: reqres.APIErrorServerError,
		},
		{
			name: "provider RPC failure", providerErr: errors.New("fixture provider RPC failure"),
			wantStatus: http.StatusInternalServerError, wantCode: reqres.APIErrorServerError,
		},
		{
			name: "contact RPC failure", providerCode: rpc.Code_CODE_OK,
			contactErr: errors.New("fixture contact RPC failure"),
			wantStatus: http.StatusInternalServerError, wantCode: reqres.APIErrorServerError,
		},
		{
			name: "contact internal failure", providerCode: rpc.Code_CODE_OK,
			contactCode: rpc.Code_CODE_INTERNAL,
			wantStatus:  http.StatusInternalServerError, wantCode: reqres.APIErrorServerError,
		},
		{
			name: "contact unavailable", providerCode: rpc.Code_CODE_OK,
			contactCode: rpc.Code_CODE_UNAVAILABLE,
			wantStatus:  http.StatusInternalServerError, wantCode: reqres.APIErrorServerError,
		},
		{
			name:         "whitelisted sender can share during contact outage",
			providerCode: rpc.Code_CODE_OK, contactCode: rpc.Code_CODE_INTERNAL, autoAllowed: true,
			wantStatus: http.StatusCreated,
		},
		{
			name: "signature missing", providerCode: rpc.Code_CODE_OK,
			wantStatus: http.StatusUnauthorized, wantCode: reqres.APIErrorUnauthenticated,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := &policyStatusGateway{
				sharesMockGW: sharesMockGW{createResp: &ocmincoming.CreateOCMIncomingShareResponse{
					Status: &rpc.Status{Code: rpc.Code_CODE_OK},
				}},
				providerCode: tc.providerCode,
				providerErr:  tc.providerErr,
				contactCode:  tc.contactCode,
				contactErr:   tc.contactErr,
			}
			stampGateway(gateway)
			handler := &sharesHandler{
				strictHTTPSig: !tc.autoAllowed,
				endpoint:      "https://receiver.example.test",
				ocmClient: &OCMClient{client: &http.Client{Transport: roundTripperFunc(
					func(r *http.Request) (*http.Response, error) {
						if tc.wantStatus != http.StatusUnauthorized && !tc.autoAllowed {
							t.Fatal("policy or RPC decision should stop before discovery")
						}
						if r.URL.String() != "https://sender.example.test/.well-known/ocm" {
							t.Fatalf("unexpected discovery URL %s", r.URL)
						}
						discovery := `{"capabilities":["http-sig"]}`
						if tc.autoAllowed {
							discovery = `{"resourceTypes":[{"name":"file","protocols":{"webdav":"/ocm/"}}]}`
						}
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(discovery))}, nil
					},
				)}},
			}
			if tc.autoAllowed {
				handler.autoAcceptProviders = []*regexp.Regexp{regexp.MustCompile(`^sender\.example\.test$`)}
			}

			request := httptest.NewRequest(http.MethodPost, "/ocm/shares", strings.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			var logs strings.Builder
			logger := zerolog.New(&logs)
			request = request.WithContext(appctx.WithLogger(request.Context(), &logger))
			response := httptest.NewRecorder()
			handler.CreateShare(response, request)
			if tc.autoAllowed && !strings.Contains(logs.String(), `"sender":"sender.example.test"`) {
				t.Error("contact lookup warning lacks the sender provider")
			}

			var received reqres.APIError
			if err := json.NewDecoder(response.Body).Decode(&received); err != nil {
				t.Fatal(err)
			}
			if response.Code != tc.wantStatus || received.Code != tc.wantCode {
				t.Errorf("status and code = %d %s, want %d %s",
					response.Code, received.Code, tc.wantStatus, tc.wantCode)
			}
			wantSideEffects := 0
			if tc.wantStatus == http.StatusCreated {
				wantSideEffects = 1
			}
			if gateway.createCalls != wantSideEffects || gateway.registrationCalls != wantSideEffects {
				t.Errorf("create/registration calls = %d/%d, want %d/%d",
					gateway.createCalls, gateway.registrationCalls, wantSideEffects, wantSideEffects)
			}
		})
	}
}

func TestCreateShareSignature(t *testing.T) {
	for _, tc := range []struct {
		name              string
		wrongKey, altered bool
		wantStatus        int
		wantCreated       int
	}{
		{name: "valid", wantStatus: http.StatusCreated, wantCreated: 1},
		{name: "wrong key", wrongKey: true, wantStatus: http.StatusUnauthorized},
		{name: "altered body", altered: true, wantStatus: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := newSigningKey(t)
			peer := signingServer(t, key)
			t.Cleanup(peer.Close)
			sender := peer.Listener.Addr().String()
			gateway := &sharesMockGW{createResp: &ocmincoming.CreateOCMIncomingShareResponse{
				Status: &rpc.Status{Code: rpc.Code_CODE_OK},
			}}
			stampGateway(gateway)
			handler := initSharesHandler(t, &config{
				AllowLoopbackFederation: true,
				HTTPSigMode:             "strict",
				Endpoint:                "https://receiver.example.test",
			})

			body := `{
			  "shareWith": "recipient@receiver.example.test",
			  "name": "document.txt",
			  "providerId": "fixture-resource",
			  "owner": "owner@` + sender + `",
			  "sender": "owner@` + sender + `",
			  "shareType": "user",
			  "resourceType": "file",
			  "protocol": {"webdav": {"sharedSecret": "fixture-placeholder", "permissions": ["read"],
			                          "uri": "http://` + sender + `/ocm/file"}}
			}`
			sent := body
			if tc.altered {
				sent = strings.Replace(body, "document.txt", "other.txt", 1)
			}
			request := httptest.NewRequest(http.MethodPost, "https://receiver.example.test/ocm/shares", strings.NewReader(sent))
			request.Header.Set("Content-Type", "application/json")
			signer := key
			if tc.wrongKey {
				signer = newSigningKey(t)
			}
			if err := signer.Sign(request, []byte(body)); err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			handler.CreateShare(response, request)

			if response.Code != tc.wantStatus || gateway.createCalls != tc.wantCreated {
				t.Errorf("status = %d, created = %d, want %d and %d",
					response.Code, gateway.createCalls, tc.wantStatus, tc.wantCreated)
			}
		})
	}
}
