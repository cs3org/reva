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

package ocmsharecode

import (
	"context"
	"errors"
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
)

func TestAuthenticateResponseAndGranteeGuards(t *testing.T) {
	tests := []struct {
		name         string
		mutate       func(*ocm.Share)
		nilResponse  bool
		nilStatus    bool
		nilShare     bool
		statusCode   rpc.Code
		statusMsg    string
		gatewayErr   error
		wantClass    string
		wantMessage  string
		wantShareHit int
	}{
		{
			name:         "gateway error before nil response",
			gatewayErr:   errors.New("gateway down"),
			nilResponse:  true,
			wantClass:    "plain",
			wantMessage:  "gateway down",
			wantShareHit: 1,
		},
		{
			name:         "nil response",
			nilResponse:  true,
			wantClass:    "internal",
			wantMessage:  "missing ocm share response",
			wantShareHit: 1,
		},
		{
			name:         "nil status",
			nilStatus:    true,
			wantClass:    "internal",
			wantMessage:  "missing ocm share response",
			wantShareHit: 1,
		},
		{
			name:         "unknown share status",
			statusCode:   rpc.Code_CODE_INTERNAL,
			statusMsg:    "share lookup failed",
			wantClass:    "internal",
			wantMessage:  "share lookup failed",
			wantShareHit: 1,
		},
		{
			name:         "nil grantee",
			mutate:       mutateNilGrantee,
			wantClass:    "credentials",
			wantMessage:  "ocm share is missing grantee",
			wantShareHit: 1,
		},
		{
			name:         "absent grantee id",
			mutate:       mutateAbsentGranteeID,
			wantClass:    "credentials",
			wantMessage:  "ocm share is missing grantee",
			wantShareHit: 1,
		},
		{
			name:         "group grantee",
			mutate:       mutateGroupGrantee,
			wantClass:    "credentials",
			wantMessage:  "ocm share is missing grantee",
			wantShareHit: 1,
		},
		{
			name:         "nil user payload",
			mutate:       mutateNilUserPayload,
			wantClass:    "credentials",
			wantMessage:  "ocm share is missing grantee",
			wantShareHit: 1,
		},
		{
			name:         "missing opaque id before grantee",
			mutate:       mutateMissingOpaqueAndGrantee,
			wantClass:    "credentials",
			wantMessage:  "ocm share is missing provider id",
			wantShareHit: 1,
		},
		{
			name:         "blank opaque id before recipient check",
			mutate:       mutateBlankOpaqueID,
			wantClass:    "credentials",
			wantMessage:  "ocm share is missing provider id",
			wantShareHit: 1,
		},
		{
			name:         "nil share id",
			mutate:       mutateMissingOpaqueID,
			wantClass:    "credentials",
			wantMessage:  "ocm share is missing provider id",
			wantShareHit: 1,
		},
		{
			name:         "no access methods",
			mutate:       func(s *ocm.Share) { s.AccessMethods = nil },
			wantClass:    "credentials",
			wantMessage:  "ocm share has no access methods",
			wantShareHit: 1,
		},
		{
			name:         "malformed second method",
			mutate:       func(s *ocm.Share) { s.AccessMethods = append(s.AccessMethods, &ocm.AccessMethod{}) },
			wantClass:    "credentials",
			wantMessage:  "malformed ocm share access method",
			wantShareHit: 1,
		},
		{
			name:         "nil share",
			nilShare:     true,
			wantClass:    "credentials",
			wantMessage:  "ocm share is missing provider id",
			wantShareHit: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var share *ocm.Share
			if !tt.nilShare {
				share = testShare("share-abc", "code123")
				if tt.mutate != nil {
					tt.mutate(share)
				}
			}
			shareCode := tt.statusCode
			if shareCode == 0 {
				shareCode = rpc.Code_CODE_OK
			}
			gw := &mockGW{
				share:    share,
				shareErr: shareCode,
				shareMsg: tt.statusMsg,

				shareRPCErr: tt.gatewayErr,
				nilResponse: tt.nilResponse,
				nilStatus:   tt.nilStatus,
			}
			stampGateway(gw)
			mgr := &manager{c: &config{}}

			user, scopes, err := mgr.Authenticate(context.Background(), "remote.example.com", "code123")
			if user != nil || scopes != nil {
				t.Fatalf("auth result: user=%v scopes=%v, want no token inputs", user, scopes)
			}
			if gw.shareCalls != tt.wantShareHit {
				t.Fatalf("calls: share=%d, want share=%d", gw.shareCalls, tt.wantShareHit)
			}
			assertAuthError(t, err, tt.wantClass, tt.wantMessage)
		})
	}
}

func assertAuthError(t *testing.T, err error, class, message string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
	switch class {
	case "internal":
		got, ok := err.(errtypes.InternalError)
		if !ok || string(got) != message {
			t.Fatalf("error: got %T %v, want InternalError %q", err, err, message)
		}
	case "credentials":
		got, ok := err.(errtypes.InvalidCredentials)
		if !ok || string(got) != message {
			t.Fatalf("error: got %T %v, want InvalidCredentials %q", err, err, message)
		}
	case "plain":
		if _, ok := err.(errtypes.InternalError); ok {
			t.Fatalf("gateway error was replaced: %v", err)
		}
		if _, ok := err.(errtypes.InvalidCredentials); ok {
			t.Fatalf("gateway error was replaced: %v", err)
		}
		if err.Error() != message {
			t.Fatalf("error: got %v, want %q", err, message)
		}
	default:
		t.Fatalf("unknown class %q", class)
	}
}
