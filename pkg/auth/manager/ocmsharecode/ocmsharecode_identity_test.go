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
	"strings"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	ocminvite "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestAuthenticateRejectsMalformedClientID(t *testing.T) {
	tests := []struct {
		name     string
		clientID string
	}{
		{name: "empty", clientID: ""},
		{name: "scheme", clientID: "https://receiver.example"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := &mockGW{
				share:     testShare("share-abc", "code123"),
				shareErr:  rpc.Code_CODE_OK,
				remoteErr: rpc.Code_CODE_OK,
			}
			stampGateway(gw)
			mgr := &manager{c: &config{}}

			user, scopes, err := mgr.Authenticate(context.Background(), tt.clientID, "code123")
			if user != nil || scopes != nil {
				t.Fatalf("auth result: user=%v scopes=%v, want no token inputs", user, scopes)
			}
			if gw.shareCalls != 0 || gw.acceptedCalls != 0 {
				t.Fatalf("calls: share=%d accepted=%d, want 0", gw.shareCalls, gw.acceptedCalls)
			}
			cred, ok := err.(errtypes.InvalidCredentials)
			if !ok || string(cred) != "invalid ocm client_id" {
				t.Fatalf("error: got %T %v, want InvalidCredentials invalid ocm client_id", err, err)
			}
			if tt.clientID != "" && strings.Contains(err.Error(), tt.clientID) {
				t.Fatalf("error echoed rejected input: %v", err)
			}
		})
	}
}

func TestAuthenticateBindsStoredRecipient(t *testing.T) {
	minter := newTestMinter(t)
	matched := applyShareMutators(
		testShare("share-alpha", "code-alpha"),
		mutateRecipient("Receiver-A.Example"),
		mutateCreator("sender-alpha.example"),
		mutateOwner("owner-alpha.example"),
	)
	got := mintAuthenticatedShare(t, minter, matched, "receiver-a.example")
	if got != "share-alpha" {
		t.Fatalf("client_id: got %q, want share-alpha", got)
	}

	tests := []struct {
		name     string
		mutate   func(*ocm.Share)
		clientID string
	}{
		{name: "different valid receiver", clientID: "receiver-b.example"},
		{name: "sender domain is not the recipient", clientID: "sender-alpha.example"},
		{name: "owner domain is not the recipient", clientID: "owner-alpha.example"},
		{
			name:     "empty stored idp",
			mutate:   mutateEmptyRecipient,
			clientID: "receiver-a.example",
		},
		{
			name:     "invalid stored idp",
			mutate:   mutateInvalidRecipient,
			clientID: "receiver-a.example",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			share := applyShareMutators(
				testShare("share-alpha", "code-alpha"),
				mutateRecipient("receiver-a.example"),
				mutateCreator("sender-alpha.example"),
				mutateOwner("owner-alpha.example"),
			)
			if tt.mutate != nil {
				tt.mutate(share)
			}
			gw := &mockGW{share: share, shareErr: rpc.Code_CODE_OK, remoteErr: rpc.Code_CODE_OK}
			stampGateway(gw)
			mgr := &manager{c: &config{}}

			user, scopes, err := mgr.Authenticate(context.Background(), tt.clientID, share.Token)
			if user != nil || scopes != nil {
				t.Fatalf("auth result: user=%v scopes=%v, want no token inputs", user, scopes)
			}
			if gw.shareCalls != 1 || gw.acceptedCalls != 0 {
				t.Fatalf("calls: share=%d accepted=%d", gw.shareCalls, gw.acceptedCalls)
			}
			cred, ok := err.(errtypes.InvalidCredentials)
			if !ok || string(cred) != "ocm share receiver does not match client_id" {
				t.Fatalf("error: got %T %v", err, err)
			}
			if strings.Contains(err.Error(), tt.clientID) {
				t.Fatalf("error echoed rejected input: %v", err)
			}
		})
	}
}

func TestAuthenticateNamesShareInUserOpaque(t *testing.T) {
	share := applyShareMutators(
		testShare("share-alpha", "code-alpha"),
		mutateRecipient("receiver-a.example"),
		mutateCreator("sender-alpha.example"),
		mutateOwner("owner-alpha.example"),
	)
	stampGateway(&mockGW{share: share, shareErr: rpc.Code_CODE_OK, remoteErr: rpc.Code_CODE_OK})

	user, _, err := (&manager{c: &config{}}).Authenticate(context.Background(), "receiver-a.example", share.Token)
	if err != nil {
		t.Fatal(err)
	}
	// The webapp launch request carries only the token and finds the share here.
	if got := string(user.GetOpaque().GetMap()["ocm-share-id"].GetValue()); got != "share-alpha" {
		t.Fatalf("ocm-share-id = %q, want share-alpha", got)
	}
}

// recipientGW gives the recipient itself as the accepted user, as the invite store does.
type recipientGW struct {
	*mockGW
}

func (m *recipientGW) GetAcceptedUser(ctx context.Context, req *ocminvite.GetAcceptedUserRequest, opts ...grpc.CallOption) (*ocminvite.GetAcceptedUserResponse, error) {
	res, err := m.mockGW.GetAcceptedUser(ctx, req, opts...)
	res.RemoteUser.Id = req.GetRemoteUserId()
	return res, err
}

func TestAuthenticateIssuesForStoredRecipient(t *testing.T) {
	for _, tt := range []struct {
		name     string
		stored   string
		clientID string
		refuse   bool
	}{
		{name: "same provider", stored: "Receiver-A.Example", clientID: "receiver-a.example"},
		{name: "other provider", stored: "Receiver-A.Example", clientID: "receiver-b.example", refuse: true},
		{name: "share id is not a provider", stored: "Receiver-A.Example", clientID: "share-alpha", refuse: true},
		// The code flow accepts only a host without a port, see providerdomain.Validate.
		{name: "same provider with port", stored: "receiver-a.example:8443", clientID: "receiver-a.example:8443", refuse: true},
		{name: "port only on the share", stored: "receiver-a.example:8443", clientID: "receiver-a.example", refuse: true},
		{name: "port only on the client", stored: "receiver-a.example", clientID: "receiver-a.example:8443", refuse: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			share := applyShareMutators(testShare("share-alpha", "code-alpha"), mutateRecipient(tt.stored))
			gw := &recipientGW{&mockGW{share: share, shareErr: rpc.Code_CODE_OK, remoteErr: rpc.Code_CODE_OK}}
			stampGateway(gw)

			user, scopes, err := (&manager{c: &config{}}).Authenticate(context.Background(), tt.clientID, share.Token)
			if tt.refuse {
				if _, ok := err.(errtypes.InvalidCredentials); !ok || user != nil || scopes != nil {
					t.Errorf("binding check: got error %T, user %t and %d scopes, want only InvalidCredentials", err, user != nil, len(scopes))
				}
				if gw.acceptedCalls != 0 {
					t.Errorf("binding check: got %d accepted user lookups, want none", gw.acceptedCalls)
				}
				return
			}
			if err != nil {
				t.Fatalf("binding check: got error %T, want access", err)
			}
			if !proto.Equal(user.GetId(), share.GetGrantee().GetUserId()) || gw.acceptedCalls != 1 {
				t.Errorf("binding check: the user must be the stored recipient, looked up once, got %d lookups", gw.acceptedCalls)
			}
			opaque := user.GetOpaque().GetMap()
			if role, id := string(opaque["ocm-share-role"].GetValue()), string(opaque["ocm-share-id"].GetValue()); role != "viewer" || id != "share-alpha" {
				t.Errorf("role check: got role %q for share %q, want viewer for share-alpha", role, id)
			}
			shares, err := scope.GetOCMSharesFromScopes(scopes)
			if err != nil || len(scopes) != 1 || len(shares) != 1 {
				t.Fatalf("grant check: got %d scopes with %d shares (%v), want one", len(scopes), len(shares), err)
			}
			if scopes["ocmshare:share-alpha"].GetRole() != authpb.Role_ROLE_VIEWER || shares[0].GetToken() != "" {
				t.Error("grant check: want a viewer scope on share-alpha without the secret")
			}
		})
	}
}
