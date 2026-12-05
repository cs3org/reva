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

package ocmd_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	gatewaypb "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/grpc/services/ocminvitemanager"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	invitesql "github.com/cs3org/reva/v3/pkg/ocm/invite/repository/sql"
	"github.com/cs3org/reva/v3/pkg/registry"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/token/manager/jwt"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func mountContacts(t *testing.T, e *env, contactEvent string) (invite.Repository, string) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "contacts.sqlite")
	db := map[string]any{"db_engine": "sqlite", "db_name": dbPath}
	backend, err := ocminvitemanager.New(ctx, map[string]any{
		"driver": "sql", "signing_key": e.keyPath, "provider_domain": "receiver.example.org:8443", "gatewaysvc": "localhost:0",
		"drivers":     map[string]any{"sql": db},
		"ocm_timeout": 2, "user_events": map[string]any{"contact_removed": contactEvent},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	addContactService(t, e, service.NameOCMInvite, serve(t, backend))
	repo, err := invitesql.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	return repo, dbPath
}

func addContactService(t *testing.T, e *env, name, addr string) {
	t.Helper()
	ready := map[string]string{registry.MetaTransport: registry.TransportGRPC, registry.MetaState: registry.StateReady}
	if err := e.registry.Add(registry.NewService(name, []registry.Node{registry.NewNode(name, addr, ready)})); err != nil {
		t.Fatal(err)
	}
}

func contactUserContext(t *testing.T, id *userpb.UserId) context.Context {
	t.Helper()
	ctx := context.Background()
	scopes, err := scope.AddOwnerScope(nil)
	require.NoError(t, err)
	manager, err := jwt.New(map[string]any{"secret": testJWT})
	require.NoError(t, err)
	token, err := manager.MintToken(ctx, &userpb.User{Id: id}, scopes)
	require.NoError(t, err)
	return metadata.NewOutgoingContext(ctx, metadata.Pairs(appctx.TokenHeader, token))
}

func TestSignedContactRemovalIsContactOnly(t *testing.T) {
	e := newEnv(t, "sql")
	repo, dbPath := mountContacts(t, e, "")
	ctx := context.Background()
	local := &userpb.UserId{OpaqueId: "Alice@internal", Idp: "directory", TenantId: "tenant-a", Type: userpb.UserType_USER_TYPE_PRIMARY}
	other := &userpb.UserId{OpaqueId: "Alice@other", Idp: local.Idp, Type: local.Type}
	actor := &userpb.UserId{OpaqueId: "Peer ", Idp: e.origin, Type: userpb.UserType_USER_TYPE_FEDERATED}
	for _, owner := range []*userpb.UserId{local, other} {
		if err := repo.AddRemoteUser(ctx, owner, &userpb.User{Id: actor}); err != nil {
			t.Fatal(err)
		}
	}
	grant := e.store(t, "existing-recipient", e.origin, "42", "a-test-secret")
	request := func(target string) string {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"notificationType": "CONTACT_REMOVED", "senderDomain": e.origin, "shareType": "user",
			"notification": map[string]any{"user": map[string]string{"userId": actor.OpaqueId + "@" + e.origin, "targetUserId": target}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	// Contacts created before LocalPrincipal use the existing exact directory ID.
	legacyDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	require.NoError(t, err)
	connPool, err := legacyDB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = connPool.Close() })
	for _, record := range []struct {
		id     string
		status int
	}{
		{"alice-local", http.StatusCreated},
		{"missing-local", http.StatusUnauthorized},
	} {
		row := &invitesql.OcmRemoteUser{Initiator: record.id, OpaqueUserID: actor.OpaqueId, Idp: actor.Idp}
		require.NoError(t, legacyDB.Create(row).Error)
		require.Equal(t, record.status, e.notify(t, "127.0.0.1:31337", request(record.id+"@receiver.example.org:8443"), true))
		var count int64
		require.NoError(t, legacyDB.Model(row).Where("id = ?", row.ID).Count(&count).Error)
		require.Equal(t, record.status == http.StatusUnauthorized, count == 1, record.id)
	}
	valid := request(local.OpaqueId + "@receiver.example.org:8443")
	for _, test := range []struct {
		body   string
		ip     string
		signed bool
		want   int
	}{
		{valid, "127.0.0.1:31337", false, http.StatusUnauthorized},
		{valid, "192.0.2.1:31337", true, http.StatusForbidden},
		{request(local.OpaqueId + "@receiver.example.org:8444"), "127.0.0.1:31337", true, http.StatusBadRequest},
		{request("alice@internal@receiver.example.org:8443"), "127.0.0.1:31337", true, http.StatusCreated},
	} {
		if got := e.notify(t, test.ip, test.body, test.signed); got != test.want {
			t.Fatalf("contact notice from %s, signed=%t: status %d, want %d", test.ip, test.signed, got, test.want)
		}
	}
	if _, err := repo.GetRemoteUser(ctx, local, actor); err != nil {
		t.Fatalf("denied or nonmatching notice removed contact: %v", err)
	}
	conn, err := grpc.NewClient(e.gateway, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	gw := gatewaypb.NewGatewayAPIClient(conn)
	effect := &invitepb.DeleteAcceptedUserRequest{
		RemoteUserId: actor, LocalUserId: &userpb.UserId{OpaqueId: local.OpaqueId, Idp: "receiver.example.org:8443"},
		NotificationType: incoming.NotificationType_NOTIFICATION_TYPE_CONTACT_REMOVED,
	}
	if _, err := gw.DeleteAcceptedUser(ctx, effect); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("anonymous gateway contact effect: %v", err)
	}
	res, err := gw.DeleteAcceptedUser(contactUserContext(t, local), effect)
	if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_PERMISSION_DENIED {
		t.Fatalf("ordinary token could authorize effect: %v %v", res, err)
	}
	departure := strings.Replace(valid, "CONTACT_REMOVED", "USER_REMOVED", 1)
	departure = strings.Replace(departure, `"targetUserId":"`+local.OpaqueId+"@receiver.example.org:8443"+`",`, "", 1)
	require.Equal(t, http.StatusNotImplemented, e.notify(t, "127.0.0.1:31337", departure, true))
	_, err = repo.GetRemoteUser(ctx, local, actor)
	require.NoError(t, err)
	for range 2 {
		if got := e.notify(t, "127.0.0.1:31337", valid, true); got != http.StatusCreated {
			t.Fatalf("signed exact notice status %d", got)
		}
	}
	if _, err := repo.GetRemoteUser(ctx, local, actor); err == nil {
		t.Fatal("exact contact remains")
	}
	if _, err := repo.GetRemoteUser(ctx, other, actor); err != nil {
		t.Fatalf("unrelated contact changed: %v", err)
	}
	if got := e.get(t, "existing-recipient", grant); got.Id == nil || got.Hidden {
		t.Fatal("incoming grant changed")
	}
	require.NoError(t, repo.AddRemoteUser(ctx, local, &userpb.User{Id: actor, DisplayName: "Re-invited peer"}))
	revived, err := repo.GetRemoteUser(ctx, local, actor)
	require.NoError(t, err)
	require.Equal(t, "Re-invited peer", revived.GetDisplayName())

}
