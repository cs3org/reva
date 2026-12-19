// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ocminvitemanager

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	providerpb "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocmpb "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	invitejson "github.com/cs3org/reva/v3/pkg/ocm/invite/repository/json"
	"github.com/cs3org/reva/v3/pkg/ocm/invite/repository/memory"
	invitesql "github.com/cs3org/reva/v3/pkg/ocm/invite/repository/sql"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestLocalUnlinkAfterAcceptance(t *testing.T) {
	for _, driver := range []string{"json", "memory", "sqlite"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			var repo invite.Repository
			var err error
			switch driver {
			case "json":
				repo, err = invitejson.New(ctx, map[string]any{"file": filepath.Join(t.TempDir(), "contacts.json")})
			case "memory":
				repo, err = memory.New(ctx, nil)
			case "sqlite":
				repo, err = invitesql.New(ctx, map[string]any{"db_engine": "sqlite", "db_name": filepath.Join(t.TempDir(), "contacts.db")})
			}
			require.NoError(t, err)
			svc, recorder := localContactService(t, repo)
			full := &userpb.UserId{OpaqueId: "alice", Idp: "directory", TenantId: "tenant", Type: userpb.UserType_USER_TYPE_PRIMARY}
			partial := &userpb.UserId{OpaqueId: full.OpaqueId}
			directory := &userpb.GetUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: full}}
			stampUserGateway(directory, nil)
			issued, err := svc.GenerateInviteToken(ctxWithUser(&userpb.User{Id: partial}), &invitepb.GenerateInviteTokenRequest{})
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_OK, issued.GetStatus().GetCode())
			peer := &userpb.UserId{OpaqueId: "peer", Idp: "peer.example", Type: userpb.UserType_USER_TYPE_FEDERATED}
			accepted, err := svc.AcceptInvite(ctx, &invitepb.AcceptInviteRequest{InviteToken: issued.InviteToken, RemoteUser: &userpb.User{Id: peer}})
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_OK, accepted.GetStatus().GetCode())
			require.True(t, invite.SameLocalUser(accepted.UserId, full))
			owners := repo.(invite.ContactIdentityRepository)
			owner, err := owners.GetContactIdentity(ctx, full, peer)
			require.NoError(t, err)
			require.True(t, invite.SameLocalUser(full, owner))
			other := &userpb.UserId{OpaqueId: "other", Idp: peer.Idp}
			require.NoError(t, repo.AddRemoteUser(ctx, full, &userpb.User{Id: other}))

			unlink := func(ctx context.Context, id *userpb.UserId) rpc.Code {
				t.Helper()
				res, err := svc.DeleteAcceptedUser(ctx, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: id})
				require.NoError(t, err)
				return res.GetStatus().GetCode()
			}
			login := ctxWithUser(&userpb.User{Id: proto.CloneOf(partial)})
			unavailable := stampUserGateway(nil, errors.New("directory unavailable"))
			require.NotEqual(t, rpc.Code_CODE_OK, unlink(login, peer))
			// A forwarded contact can be bound to the exact, partial context identity.
			forwarded, err := svc.ForwardInvite(login, forwardRequest())
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_OK, forwarded.GetStatus().GetCode())
			raw := forwarded.UserId
			owner, err = owners.GetContactIdentity(ctx, partial, raw)
			require.NoError(t, err)
			require.True(t, invite.SameLocalUser(partial, owner))
			before := unavailable.calls()
			require.Equal(t, rpc.Code_CODE_OK, unlink(login, raw))
			_, err = repo.GetRemoteUser(ctx, partial, raw)
			require.ErrorAs(t, err, new(errtypes.NotFound))
			require.Equal(t, before, unavailable.calls())
			require.Equal(t, []string{"bob@peer.example"}, recorder.targets)
			require.Equal(t, []string{"peer.example"}, recorder.hosts)
			require.Equal(t, []string{"alice@local.example"}, recorder.actors)

			changed := proto.CloneOf(directory)
			changed.User.Id.OpaqueId = "elsewhere"
			stampUserGateway(changed, nil)
			require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, unlink(login, peer))
			wrongTenant := proto.CloneOf(directory)
			wrongTenant.User.Id.TenantId = "different"
			stampUserGateway(wrongTenant, nil)
			require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, unlink(login, peer))
			for _, conflict := range []*userpb.UserId{
				{OpaqueId: partial.OpaqueId, Idp: "other"},
				{OpaqueId: partial.OpaqueId, Type: userpb.UserType_USER_TYPE_FEDERATED},
				{OpaqueId: partial.OpaqueId, TenantId: "other"},
			} {
				gw := stampUserGateway(directory, nil)
				require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, unlink(ctxWithUser(&userpb.User{Id: conflict}), peer))
				require.Zero(t, gw.calls(), "a supplied field conflicts with the stored owner")
			}
			gw := stampUserGateway(directory, nil)
			scopes, err := scope.AddOCMShareScope(&ocmpb.Share{Id: &ocmpb.ShareId{OpaqueId: "share"}}, authpb.Role_ROLE_VIEWER, nil)
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, unlink(appctx.ContextSetScopes(login, scopes), peer))
			require.Zero(t, gw.calls())
			owner, err = owners.GetContactIdentity(ctx, full, peer)
			require.NoError(t, err)
			require.True(t, invite.SameLocalUser(full, owner))
			require.Len(t, recorder.targets, 1)
			for range 2 {
				require.Equal(t, rpc.Code_CODE_OK, unlink(login, peer))
				_, err = repo.GetRemoteUser(ctx, full, peer)
				require.ErrorAs(t, err, new(errtypes.NotFound))
			}
			require.Equal(t, 1, gw.calls())
			require.Equal(t, []string{"bob@peer.example", "peer@peer.example"}, recorder.targets)
			owner, err = owners.GetContactIdentity(ctx, full, other)
			require.NoError(t, err)
			require.True(t, invite.SameLocalUser(owner, full))
			require.Equal(t, rpc.Code_CODE_OK, unlink(ctxWithUser(directory.User), other))
			require.Equal(t, 1, gw.calls())
		})
	}
}

type unknownContactCommit struct {
	*fakeRepo
	attempts int
}

func (r *unknownContactCommit) DeleteRemoteUserWithReceipt(context.Context, *userpb.UserId, *userpb.UserId) (*invite.RemoteUserRemoval, error) {
	r.attempts++
	return nil, invite.ErrContactCommitUnknown
}

func TestLocalUnlinkUnknownCommit(t *testing.T) {
	repo := &unknownContactCommit{fakeRepo: &fakeRepo{}}
	gw := stampUserGateway(okGetUserResponse(), nil)
	ctx := ctxWithUser(&userpb.User{Id: &userpb.UserId{OpaqueId: initiatorTokenID.OpaqueId}})
	svc, recorder := localContactService(t, repo)
	res, err := svc.DeleteAcceptedUser(ctx, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: &userpb.UserId{OpaqueId: "peer", Idp: "remote.example"}})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_UNKNOWN, res.GetStatus().GetCode())
	require.Equal(t, 1, repo.attempts)
	require.Zero(t, gw.calls())
	require.Empty(t, recorder.targets)
}

func TestLocalUnlinkProviderOmitted(t *testing.T) {
	for _, driver := range []string{"json", "memory"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			file := filepath.Join(t.TempDir(), "contacts.json")
			var repo invite.Repository
			var err error
			if driver == "json" {
				repo, err = invitejson.New(ctx, map[string]any{"file": file})
			} else {
				repo, err = memory.New(ctx, nil)
			}
			require.NoError(t, err)
			svc, recorder := localContactService(t, repo)
			local := &userpb.UserId{OpaqueId: "alice", Idp: "directory", TenantId: "home", Type: userpb.UserType_USER_TYPE_PRIMARY}
			wrong := proto.CloneOf(local)
			wrong.TenantId = "other"
			plain := &userpb.UserId{OpaqueId: "bob"}
			populated := &userpb.UserId{OpaqueId: "bob", Idp: "peer.example"}
			unlink := func(owner, remote *userpb.UserId) rpc.Code {
				res, err := svc.DeleteAcceptedUser(ctxWithUser(&userpb.User{Id: owner}), &invitepb.DeleteAcceptedUserRequest{RemoteUserId: remote})
				require.NoError(t, err)
				return res.GetStatus().GetCode()
			}
			for _, id := range []*userpb.UserId{populated, plain} {
				require.NoError(t, repo.AddRemoteUser(ctx, local, &userpb.User{Id: id}))
				require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, unlink(wrong, plain))
				for range 2 {
					require.Equal(t, rpc.Code_CODE_OK, unlink(local, plain))
					_, err := repo.GetRemoteUser(ctx, local, id)
					require.ErrorAs(t, err, new(errtypes.NotFound))
				}
			}
			for _, id := range []*userpb.UserId{plain, populated} {
				require.NoError(t, repo.AddRemoteUser(ctx, local, &userpb.User{Id: id}))
			}
			require.Equal(t, rpc.Code_CODE_INVALID_ARGUMENT, unlink(local, plain))
			require.ErrorAs(t, repo.DeleteRemoteUser(ctx, local, plain), new(errtypes.PermissionDenied))
			require.Empty(t, recorder.targets)
			users, err := repo.FindRemoteUsers(ctx, local, "")
			require.NoError(t, err)
			require.Len(t, users, 2)
			require.Equal(t, rpc.Code_CODE_OK, unlink(local, populated))
			require.Equal(t, rpc.Code_CODE_OK, unlink(local, plain))
			require.Equal(t, []string{"bob@peer.example"}, recorder.targets)
			require.Equal(t, []string{"peer.example"}, recorder.hosts)
			require.Equal(t, []string{"alice@local.example"}, recorder.actors)
			if driver == "json" {
				repo, err = invitejson.New(ctx, map[string]any{"file": file})
				require.NoError(t, err)
				users, err := repo.FindRemoteUsers(ctx, local, "")
				require.NoError(t, err)
				require.Empty(t, users)
			}
		})
	}
}

type invitePeer struct {
	requests int
	targets  []string
	hosts    []string
	actors   []string
}

func (p *invitePeer) NewNotification(_ context.Context, host string, n *ocmd.OutgoingNotification) ocmd.SendResult {
	p.targets = append(p.targets, n.User.TargetUserID)
	p.hosts = append(p.hosts, host)
	p.actors = append(p.actors, n.User.UserID)
	return ocmd.SendResult{}
}

func (p *invitePeer) Close() error { return nil }

func (p *invitePeer) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != "/invite-accepted" {
		return nil, errors.New("unexpected peer request")
	}
	p.requests++
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"userID":"bob","name":"new"}`))}, nil
}

func localContactService(t *testing.T, repo invite.Repository) (*service, *invitePeer) {
	t.Helper()
	svc := newTestService(repo)
	svc.conf.ProviderDomain = "local.example"
	svc.signingKey = contactSigningKey(t)
	svc.ocmClient = ocmd.NewClient(0, false)
	peer := &invitePeer{}
	svc.ocmClient.Transport().(*http.Transport).RegisterProtocol("https", peer)
	svc.notifier = peer
	return svc, peer
}

func forwardRequest() *invitepb.ForwardInviteRequest {
	return &invitepb.ForwardInviteRequest{
		InviteToken: &invitepb.InviteToken{Token: "token"},
		OriginSystemProvider: &providerpb.ProviderInfo{
			Domain: "PEER.example",
			Services: []*providerpb.Service{{Endpoint: &providerpb.ServiceEndpoint{
				Type: &providerpb.ServiceType{Name: "OCM"}, Path: "https://peer.example",
			}}},
		},
	}
}

func TestLocalUnlinkJSONAliases(t *testing.T) {
	file := filepath.Join(t.TempDir(), "contacts.json")
	const data = `{"accepted_users":{"alice":[
		{"id":{"opaque_id":"bob","idp":"Peer.example"}},
		{"id":{"opaque_id":"bob","idp":"peer.example"}}
	]}}`
	require.NoError(t, os.WriteFile(file, []byte(data), 0600))
	repo, err := invitejson.New(t.Context(), map[string]any{"file": file})
	require.NoError(t, err)
	svc, peer := localContactService(t, repo)
	owner := &userpb.UserId{OpaqueId: "alice"}
	ctx := ctxWithUser(&userpb.User{Id: owner})
	req := &invitepb.DeleteAcceptedUserRequest{RemoteUserId: &userpb.UserId{OpaqueId: "bob", Idp: "Peer.example"}}
	unlink := func() []*userpb.User {
		t.Helper()
		res, err := svc.DeleteAcceptedUser(ctx, req)
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
		users, err := repo.FindRemoteUsers(ctx, owner, "")
		require.NoError(t, err)
		return users
	}
	for range 2 {
		users := unlink()
		require.Len(t, users, 1)
		require.Equal(t, "peer.example", users[0].Id.Idp)
	}
	require.Empty(t, peer.targets)
	req.RemoteUserId.Idp = "peer.example"
	require.Empty(t, unlink())
	require.Equal(t, []string{"bob@peer.example"}, peer.targets)
}

func TestLocalAliasRemovalAndForwardRepeat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "contacts.db")
	repo, err := invitesql.New(t.Context(), map[string]any{"db_engine": "sqlite", "db_name": path})
	require.NoError(t, err)
	db, err := gorm.Open(sqlite.Open(path))
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	owner := proto.CloneOf(testCtxUser.Id)
	owner.TenantId = "home"
	ctx := ctxWithUser(&userpb.User{Id: owner})
	svc, peer := localContactService(t, repo)
	first := &userpb.UserId{OpaqueId: "bob", Idp: "Peer.example"}
	last := &userpb.UserId{OpaqueId: "bob", Idp: "peer.example"}
	binding, err := proto.Marshal(owner)
	require.NoError(t, err)
	for _, id := range []*userpb.UserId{first, last} {
		require.NoError(t, db.Create(&invitesql.OcmRemoteUser{Initiator: owner.OpaqueId, OpaqueUserID: id.OpaqueId, Idp: id.Idp, LocalPrincipal: binding, DisplayName: id.Idp}).Error)
		got, err := svc.GetAcceptedUser(ctx, &invitepb.GetAcceptedUserRequest{RemoteUserId: id})
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_OK, got.GetStatus().GetCode())
		require.Equal(t, id.Idp, got.RemoteUser.DisplayName)
	}
	third := &userpb.UserId{OpaqueId: first.OpaqueId, Idp: "PEER.example"}
	ambiguous, err := svc.DeleteAcceptedUser(ctx, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: third})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INVALID_ARGUMENT, ambiguous.GetStatus().GetCode())
	require.Empty(t, peer.targets)
	wrong := proto.CloneOf(owner)
	wrong.TenantId = "other"
	otherCtx := ctxWithUser(&userpb.User{Id: wrong})
	denied, err := svc.DeleteAcceptedUser(otherCtx, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: first})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, denied.GetStatus().GetCode())
	gotOther, err := svc.GetAcceptedUser(otherCtx, &invitepb.GetAcceptedUserRequest{RemoteUserId: first})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, gotOther.GetStatus().GetCode())
	require.Nil(t, gotOther.RemoteUser)
	unlink := func(id *userpb.UserId) {
		res, err := svc.DeleteAcceptedUser(ctx, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: id})
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	}
	blank := &userpb.UserId{OpaqueId: first.OpaqueId}
	require.NoError(t, repo.AddRemoteUser(ctx, owner, &userpb.User{Id: blank}))
	for range 2 {
		unlink(blank)
		_, err := repo.GetRemoteUser(ctx, owner, blank)
		require.ErrorAs(t, err, new(errtypes.NotFound))
	}
	for range 2 {
		unlink(first)
		remaining, err := repo.FindRemoteUsers(ctx, owner, "")
		require.NoError(t, err)
		require.Len(t, remaining, 1)
		require.Equal(t, last.Idp, remaining[0].Id.Idp)
	}
	require.Empty(t, peer.targets)
	for range 2 {
		res, err := svc.ForwardInvite(ctx, forwardRequest())
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	}
	require.Equal(t, 2, peer.requests)
	got, err := repo.GetRemoteUser(ctx, owner, last)
	require.NoError(t, err)
	require.Equal(t, last.Idp, got.DisplayName)
	stored, err := repo.(invite.ContactIdentityRepository).GetContactIdentity(ctx, owner, last)
	require.NoError(t, err)
	require.True(t, invite.SameLocalUser(owner, stored))
	unlink(last)
	require.Equal(t, []string{"bob@peer.example"}, peer.targets)
	require.Equal(t, []string{"peer.example"}, peer.hosts)
	require.Equal(t, []string{owner.OpaqueId + "@local.example"}, peer.actors)
	unlink(last)
	require.Equal(t, []string{"bob@peer.example"}, peer.targets)
	users, err := repo.FindRemoteUsers(ctx, owner, "")
	require.NoError(t, err)
	require.Empty(t, users)
}
