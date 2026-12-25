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

package ocmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gatewaypb "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/reqres"
	"google.golang.org/grpc"
)

type inviteProviderGateway struct {
	gatewaypb.GatewayAPIClient
	code rpc.Code
	err  error
}

func (g *inviteProviderGateway) IsProviderAllowed(
	context.Context,
	*ocmprovider.IsProviderAllowedRequest,
	...grpc.CallOption,
) (*ocmprovider.IsProviderAllowedResponse, error) {
	if g.err != nil {
		return nil, g.err
	}
	return &ocmprovider.IsProviderAllowedResponse{Status: &rpc.Status{Code: g.code}}, nil
}

// A refused provider is a 403. A failed provider check is a server error.
func TestAcceptInviteProviderStatus(t *testing.T) {
	const payload = `{"token": "fixture-token", "userID": "recipient@peer.example.test",
	  "recipientProvider": "peer.example.test", "name": "Recipient"}`
	for _, tc := range []struct {
		name       string
		code       rpc.Code
		err        error
		wantStatus int
		wantCode   reqres.APIErrorCode
		discovery  bool
	}{
		{name: "provider not listed", code: rpc.Code_CODE_NOT_FOUND, wantStatus: http.StatusForbidden, wantCode: reqres.APIErrorUntrustedService},
		{name: "provider denied", code: rpc.Code_CODE_PERMISSION_DENIED, wantStatus: http.StatusForbidden, wantCode: reqres.APIErrorUntrustedService},
		{name: "mentix rejects address", code: rpc.Code_CODE_INVALID_ARGUMENT, wantStatus: http.StatusForbidden, wantCode: reqres.APIErrorUntrustedService},
		{name: "provider internal failure", code: rpc.Code_CODE_INTERNAL, wantStatus: http.StatusInternalServerError, wantCode: reqres.APIErrorServerError},
		{name: "provider unavailable", code: rpc.Code_CODE_UNAVAILABLE, wantStatus: http.StatusInternalServerError, wantCode: reqres.APIErrorServerError},
		{name: "provider RPC failure", err: errors.New("fixture provider RPC failure"), wantStatus: http.StatusInternalServerError, wantCode: reqres.APIErrorServerError},
		{name: "provider allowed goes on to discovery", code: rpc.Code_CODE_OK, wantStatus: http.StatusForbidden, wantCode: reqres.APIErrorUntrustedService, discovery: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stampGateway(&inviteProviderGateway{code: tc.code, err: tc.err})
			discoveries := 0
			handler := &invitesHandler{
				endpoint: "https://receiver.example.test",
				ocmClient: &OCMClient{client: &http.Client{Transport: roundTripperFunc(
					func(*http.Request) (*http.Response, error) {
						discoveries++
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(""))}, nil
					},
				)}},
			}
			request := httptest.NewRequest(http.MethodPost, "/ocm/invite-accepted", strings.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.AcceptInvite(response, request)

			var received reqres.APIError
			if err := json.NewDecoder(response.Body).Decode(&received); err != nil {
				t.Fatal(err)
			}
			if response.Code != tc.wantStatus || received.Code != tc.wantCode {
				t.Errorf("status and code = %d %s, want %d %s", response.Code, received.Code, tc.wantStatus, tc.wantCode)
			}
			if (discoveries > 0) != tc.discovery {
				t.Errorf("discovery requests = %d, want some = %v", discoveries, tc.discovery)
			}
		})
	}
}
