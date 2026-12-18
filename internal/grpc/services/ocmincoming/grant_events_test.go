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

package ocmincoming

import (
	"context"
	"path/filepath"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/internal/ocmnotify"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/notifications"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	revaservice "github.com/cs3org/reva/v3/pkg/service"
	sqlrepo "github.com/cs3org/reva/v3/pkg/share/manager/sql"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type grantEventGateway struct {
	gateway.GatewayAPIClient
	events []*gateway.Event
}

func (g *grantEventGateway) PublishEvent(ctx context.Context, req *gateway.PublishEventRequest, _ ...grpc.CallOption) (*gateway.PublishEventResponse, error) {
	g.events = append(g.events, req.GetEvent())
	return &gateway.PublishEventResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

type eventClients struct {
	revaservice.Clients
	gw *grantEventGateway
}

func (c eventClients) Gateway(context.Context) (gateway.GatewayAPIClient, error) { return c.gw, nil }

func grantEventService(t *testing.T, repo share.Repository) (*service, context.Context, *userpb.UserId, *grantEventGateway) {
	t.Helper()
	id := &userpb.UserId{OpaqueId: "local-recipient", Type: userpb.UserType_USER_TYPE_PRIMARY, TenantId: "tenant"}
	gw := &grantEventGateway{}
	*testRecipientDirectory = recipientDirectory{
		Clients:  eventClients{gw: gw},
		response: &userpb.GetUserByClaimResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: proto.CloneOf(id), Mail: " local@example.org "}},
	}
	revaservice.SetGlobal(testRecipientDirectory)
	t.Cleanup(func() { *testRecipientDirectory = recipientDirectory{} })
	s := &service{repo: repo}
	s.conf.AllowVerifiedEmptyRecipientIdp = true
	s.conf.UserEvents.SharePermissionsChanged = "rights"
	s.conf.UserEvents.ShareWithdrawn = "withdrawn"
	ctx := appctx.ContextSetScopes(t.Context(), map[string]*authpb.Scope{scope.MachineScope: {}})
	return s, ctx, id, gw
}

func TestBlankRecipientGrantEvents(t *testing.T) {
	repo, err := sqlrepo.NewOCMShareManager(t.Context(), map[string]any{"db_engine": "sqlite", "db_name": filepath.Join(t.TempDir(), "grants.sqlite")})
	require.NoError(t, err)
	s, ctx, id, gw := grantEventService(t, repo)
	sender := &userpb.UserId{OpaqueId: "owner", Idp: "sender.example", Type: userpb.UserType_USER_TYPE_FEDERATED}
	req := &incoming.CreateOCMIncomingShareRequest{
		Name: "file.txt", ResourceId: "42", Sender: sender, Owner: sender, ShareWith: id,
		SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE, RecipientType: ocm.RecipientType_RECIPIENT_TYPE_USER,
		Protocols: []*ocm.Protocol{share.NewWebDAVProtocol("https://sender.example/dav/42", "fixture", &ocm.SharePermissions{Permissions: permissions.NewViewerRole().CS3ResourcePermissions()}, nil, nil)},
	}
	created, err := s.CreateOCMIncomingShare(ctx, req)
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, created.GetStatus().GetCode())
	require.Equal(t, 1, testRecipientDirectory.calls)
	changed, err := share.ParseWebDAVPermissionsForResource(req.SharedResourceType, []string{"read", "update"})
	require.NoError(t, err)
	update := &incoming.UpdateOCMIncomingShareRequest{NotificationType: incoming.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION,
		SenderDomain: sender.Idp, ProviderId: req.ResourceId, SharedResourceType: req.SharedResourceType, RecipientType: req.RecipientType,
		Permissions: changed.Permissions}
	for range 2 {
		res, err := s.UpdateOCMIncomingShare(ctx, update)
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
		require.Len(t, gw.events, 1)
	}
	withdraw := &incoming.DeleteOCMIncomingShareRequest{SenderDomain: sender.Idp, ProviderId: req.ResourceId, SharedResourceType: req.SharedResourceType, RecipientType: req.RecipientType}
	for range 2 {
		res, err := s.DeleteOCMIncomingShare(ctx, withdraw)
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
		require.Len(t, gw.events, 2)
	}
	require.Equal(t, 3, testRecipientDirectory.calls)
	for i, want := range []string{"rights", "withdrawn"} {
		require.Equal(t, want, gw.events[i].Type)
		users, _, err := notifications.DecodeEvent(gw.events[i])
		require.NoError(t, err)
		require.Len(t, users, 1)
		require.True(t, proto.Equal(id, users[0].Id))
		require.Equal(t, "local@example.org", users[0].Mail)
	}
}

type eventGrantStore struct {
	share.Repository
	receipt *share.ReceivedGrantChangeReceipt
	err     error
}

func (g *eventGrantStore) WithdrawReceivedGrant(context.Context, *share.GrantWithdrawal) (*share.GrantWithdrawalReceipt, error) {
	return g.receipt, g.err
}

func TestEmbeddedWithdrawalConflict(t *testing.T) {
	s, ctx, _, gw := grantEventService(t, &eventGrantStore{err: share.ErrTransferInProgress})
	res, err := s.DeleteOCMIncomingShare(ctx, &incoming.DeleteOCMIncomingShareRequest{
		SenderDomain: "sender.example", ProviderId: "42", SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED,
	})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_ABORTED, res.GetStatus().GetCode())
	require.Empty(t, gw.events)
}

func TestGrantEventRecipientGuards(t *testing.T) {
	for _, name := range []string{"off", "no change", "commit unknown", "contact", "absent scope", "group", "untyped", "nonprimary", "ambiguous", "missing status", "lookup error", "other tenant", "other user", "other provider", "no mail", "duplicate"} {
		t.Run(name, func(t *testing.T) {
			store := &eventGrantStore{}
			s, ctx, id, gw := grantEventService(t, store)
			store.receipt = &share.ReceivedGrantChangeReceipt{Changed: true, Recipients: []*userpb.UserId{id}}
			directory := testRecipientDirectory
			req := &incoming.DeleteOCMIncomingShareRequest{SenderDomain: "sender.example", ProviderId: "42", SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE, RecipientType: ocm.RecipientType_RECIPIENT_TYPE_USER}
			switch name {
			case "off":
				s.conf.AllowVerifiedEmptyRecipientIdp = false
			case "no change":
				store.receipt.Changed = false
			case "commit unknown":
				store.err = share.ErrCommitUnknown
			case "contact":
				ocmnotify.Publish(ctx, "contact", store.receipt.Recipients)
			case "absent scope":
				ctx = t.Context()
			case "group":
				req.RecipientType = ocm.RecipientType_RECIPIENT_TYPE_GROUP
			case "untyped":
				id.Type = 0
			case "nonprimary":
				id.Type = userpb.UserType_USER_TYPE_FEDERATED
			case "ambiguous":
				directory.response.Status.Code = rpc.Code_CODE_ABORTED
			case "missing status":
				directory.response.Status = nil
			case "lookup error":
				directory.err = context.DeadlineExceeded
			case "other tenant":
				directory.response.User.Id.TenantId = "other"
			case "other user":
				directory.response.User.Id.OpaqueId = "other"
			case "other provider":
				directory.response.User.Id.Idp = "other.example"
			case "no mail":
				directory.response.User.Mail = " "
			case "duplicate":
				store.receipt.Recipients = append(store.receipt.Recipients, proto.CloneOf(id))
			}
			if name != "contact" {
				res, err := s.DeleteOCMIncomingShare(ctx, req)
				require.NoError(t, err)
				want := rpc.Code_CODE_OK
				if name == "commit unknown" {
					want = rpc.Code_CODE_UNKNOWN
				}
				if name == "absent scope" {
					want = rpc.Code_CODE_PERMISSION_DENIED
				}
				require.Equal(t, want, res.GetStatus().GetCode())
			}
			if name == "duplicate" {
				require.Len(t, gw.events, 1)
				users, _, err := notifications.DecodeEvent(gw.events[0])
				require.NoError(t, err)
				require.Len(t, users, 1)
			} else {
				require.Empty(t, gw.events)
			}
			switch name {
			case "off", "no change", "commit unknown", "contact", "absent scope", "group", "untyped", "nonprimary":
				require.Zero(t, directory.calls)
			default:
				require.Equal(t, 1, directory.calls)
				require.Equal(t, "userid", directory.request.GetClaim())
				require.Equal(t, id.OpaqueId, directory.request.GetValue())
				require.True(t, directory.request.GetSkipFetchingUserGroups())
			}
		})
	}
}
