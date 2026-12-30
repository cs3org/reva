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

package ocmd_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/cmd/revad/pkg/config"
	"github.com/cs3org/reva/v3/internal/grpc/interceptors/auth"
	"github.com/cs3org/reva/v3/internal/grpc/interceptors/token"
	"github.com/cs3org/reva/v3/internal/grpc/services/gateway"
	"github.com/cs3org/reva/v3/internal/grpc/services/ocmincoming"
	"github.com/cs3org/reva/v3/internal/grpc/services/ocminvitemanager"
	"github.com/cs3org/reva/v3/internal/grpc/services/ocmproviderauthorizer"
	"github.com/cs3org/reva/v3/internal/grpc/services/userprovider"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/ocm/httpsig"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	invitesql "github.com/cs3org/reva/v3/pkg/ocm/invite/repository/sql"
	_ "github.com/cs3org/reva/v3/pkg/ocm/provider/authorizer/json"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/cs3org/reva/v3/pkg/ocm/share/repository/json"
	"github.com/cs3org/reva/v3/pkg/registry"
	"github.com/cs3org/reva/v3/pkg/registry/memory"
	"github.com/cs3org/reva/v3/pkg/rgrpc"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/cs3org/reva/v3/pkg/service"
	_ "github.com/cs3org/reva/v3/pkg/share/cache/memory"
	sqlmgr "github.com/cs3org/reva/v3/pkg/share/manager/sql"
	"github.com/cs3org/reva/v3/pkg/sharedconf"
	"github.com/cs3org/reva/v3/pkg/token/manager/jwt"
	_ "github.com/cs3org/reva/v3/pkg/user/manager/json"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const (
	testJWT          = "test-only-jwt-secret"
	providerID       = "Ab%2F 1"
	unshared         = "SHARE_UNSHARED"
	changePermission = "SHARE_CHANGE_PERMISSION"
	fileFields       = `"resourceType":"file"`
)

func init() { sharedconf.Init(&config.Shared{JWTSecret: testJWT}) }

var alice = &userpb.User{Id: &userpb.UserId{OpaqueId: "alice", Idp: "local.example.org", Type: userpb.UserType_USER_TYPE_PRIMARY}, Username: "alice"}

// signer is another OCM server. It does not advertise that it signs.
type signer struct {
	host    string
	key     *httpsig.Key
	keyFile string
}

func newSigner(t *testing.T) signer {
	t.Helper()
	name := ocmd.NewSigningKeyFile(t)
	key, err := httpsig.LoadKey(name)
	require.NoError(t, err)
	server := ocmd.SigningServerWithCapabilities(t, key, "/dav")
	t.Cleanup(server.Close)
	return signer{server.Listener.Addr().String(), key, name}
}

type grantEnv struct {
	handler  http.Handler
	repo     share.Repository
	contacts invite.Repository
	a, b     signer
}

func newGrantEnv(t *testing.T, driver string) *grantEnv {
	ctx := t.Context()
	e := &grantEnv{a: newSigner(t), b: newSigner(t)}
	var providers []map[string]any
	for _, s := range []signer{e.a, e.b} {
		providers = append(providers, map[string]any{"domain": s.host, "services": []any{map[string]any{
			"endpoint": map[string]any{"type": map[string]any{"name": "OCM"}, "path": "http://" + s.host + "/ocm"}, "host": "127.0.0.1",
		}}})
	}
	file := func(name string, v any) string {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, b, 0o600))
		return path
	}
	store := filepath.Join(t.TempDir(), "ocm")
	conf, open := map[string]any{"db_engine": "sqlite", "db_name": store}, sqlmgr.NewOCMShareManager
	if driver == "json" {
		conf, open = map[string]any{"file": store}, jsonrepo.New
	}
	secret := map[string]any{"jwt": map[string]any{"secret": testJWT}}

	driverConfig := func(name string, options map[string]any) map[string]any {
		return map[string]any{"driver": name, "drivers": map[string]any{name: options}}
	}
	reg := memory.New(nil)
	serve := func(name string, newService rgrpc.NewService, cfg map[string]any) {
		t.Helper()
		svc, err := newService(ctx, cfg)
		require.NoError(t, err, name)
		t.Cleanup(func() { _ = svc.Close() })
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err, name)
		authn, err := auth.NewUnary(map[string]any{"token_managers": secret}, svc.UnprotectedEndpoints())
		require.NoError(t, err, name)
		srv := grpc.NewServer(grpc.ChainUnaryInterceptor(token.NewUnary(), authn))
		svc.Register(srv)
		go func() { _ = srv.Serve(lis) }()
		t.Cleanup(srv.Stop)

		node := registry.NewNode(name, lis.Addr().String(), map[string]string{
			registry.MetaTransport: registry.TransportGRPC, registry.MetaState: registry.StateReady,
		})
		require.NoError(t, reg.Add(registry.NewService(name, []registry.Node{node})), name)
	}
	serve(service.NameOCMProvider, ocmproviderauthorizer.New, driverConfig("json", map[string]any{
		"providers": file("providers.json", providers), "verify_request_hostname": true,
	}))
	serve(service.NameOCMIncoming, ocmincoming.New, driverConfig(driver, conf))
	contacts := map[string]any{"db_engine": "sqlite", "db_name": filepath.Join(t.TempDir(), "contacts")}
	inviteConfig := driverConfig("sql", contacts)
	inviteConfig["gatewaysvc"] = "localhost:0"
	inviteConfig["signing_key"] = e.b.keyFile
	inviteConfig["provider_domain"] = "receiver.example.org"
	serve(service.NameOCMInvite, ocminvitemanager.New, inviteConfig)
	serve(service.NameUserProvider, userprovider.New, driverConfig("json", map[string]any{
		"users": file("users.json", []*userpb.User{alice}),
	}))
	serve(service.NameGateway, gateway.New, map[string]any{"token_managers": secret})
	ocmd.UseTestClients(service.NewClients(reg, service.FirstSelector{}))
	t.Cleanup(func() { ocmd.UseTestClients(nil) })

	svc, err := ocmd.New(ctx, map[string]any{
		"gatewaysvc": "localhost:0", "allow_loopback_federation": true, "http_sig_mode": "permissive", "auto_accept_providers": []string{".*"},
		"endpoint": "https://receiver.example.org", "token_managers": secret,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Close() })
	e.repo, err = open(ctx, conf)
	require.NoError(t, err)
	e.contacts, err = invitesql.New(ctx, contacts)
	require.NoError(t, err)
	r := router.New()
	svc.Routes(r.Service("ocmd"))
	e.handler = r
	return e
}

func (e *grantEnv) post(t *testing.T, path, ip, body string, key *httpsig.Key) int {
	req := httptest.NewRequest(http.MethodPost, "https://receiver.example.org/ocm/"+path, strings.NewReader(body))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = ip + ":1234"
	if key != nil {
		require.NoError(t, key.Sign(req, []byte(body)))
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec.Code
}

func (e *grantEnv) rights(t *testing.T) map[string]string {
	shares, err := e.repo.ListReceivedShares(t.Context(), alice, nil)
	require.NoError(t, err)
	got := map[string]string{}
	for _, s := range shares {
		p := s.Protocols[0].GetWebdavOptions().Permissions
		var names []string
		for _, right := range []struct {
			name string
			has  bool
		}{
			{"read", p.Permissions.InitiateFileDownload}, {"create", p.Permissions.CreateContainer},
			{"update", p.Permissions.InitiateFileUpload}, {"delete", p.Permissions.Delete}, {"share", p.Reshare},
		} {
			if right.has {
				names = append(names, right.name)
			}
		}
		got[s.Creator.Idp] = strings.Join(names, " ")
	}
	return got
}

// receive creates a share with the same ID from both servers. The files of the
// first one belong to a user of the second one.
func (e *grantEnv) receive(t *testing.T) {
	for _, s := range []signer{e.a, e.b} {
		require.Equal(t, 201, e.post(t, "shares", "127.0.0.1", fmt.Sprintf(`{"shareWith":"alice@local.example.org","name":"doc","providerId":"Ab%%2F 1",
			"sender":"bob@%s","owner":"carol@%s","shareType":"user","resourceType":"file",
			"protocol":{"name":"multi","webdav":{"sharedSecret":"secret","permissions":["read","write"],"uri":"http://%s/dav/doc"}}}`, s.host, e.b.host, s.host), s.key))
	}
}

func (e *grantEnv) notification(typ, fields, id, permissions string) string {
	if permissions != "" {
		permissions = `,"permissions":` + permissions
	}
	return fmt.Sprintf(`{"notificationType":%q,"senderDomain":%q,%s,"notification":{"file":{"providerId":%q%s}}}`,
		typ, e.a.host, fields, id, permissions)
}

func TestSignedNotificationsChangeOnlyTheNamedShare(t *testing.T) {
	e := newGrantEnv(t, "sql")
	e.receive(t)
	const editor = "read create update delete"
	want := map[string]string{e.a.host: editor, e.b.host: editor}
	for _, tc := range []struct {
		name, typ, fields, permissions string
		key                            *httpsig.Key
		ip                             string
		status                         int
		rights                         string
	}{
		{"unsigned", unshared, fileFields, "", nil, "", 401, editor},
		{"unsigned change", changePermission, fileFields, "[]", nil, "", 401, editor},
		{"signed by another server", unshared, fileFields, "", e.b.key, "", 401, editor},
		{"other address", unshared, fileFields, "", e.a.key, "127.0.0.2", 403, editor},
		{"unknown resource type", unshared, `"resourceType":"thing"`, "", e.a.key, "", 400, editor},
		{"unknown share type", unshared, fileFields + `,"shareType":"thing"`, "", e.a.key, "", 400, editor},
		{"embedded share", unshared, `"resourceType":"ro-crate"`, "", e.a.key, "", 201, editor},
		{"group share", changePermission, fileFields + `,"shareType":"group"`, "[]", e.a.key, "", 201, editor},
		{"no permissions", changePermission, fileFields, "", e.a.key, "", 201, editor},
		{"view", changePermission, fileFields, `["read","view"]`, e.a.key, "", 501, editor},
		{"create in a file", changePermission, fileFields, `["read","create"]`, e.a.key, "", 501, editor},
		{"overwrite", changePermission, fileFields + `,"shareType":"user"`, `["read","update"]`, e.a.key, "", 201, "read update"},
		{"share", changePermission, fileFields, `["read","share"]`, e.a.key, "", 201, "read share"},
		{"empty list", changePermission, fileFields, "[]", e.a.key, "", 201, ""},
		{"write", changePermission, fileFields, `["read","write"]`, e.a.key, "", 201, editor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := e.notification(tc.typ, tc.fields, providerID, tc.permissions)
			status := e.post(t, "notifications", cmp.Or(tc.ip, "127.0.0.1"), body, tc.key)
			require.Equal(t, tc.status, status)
			want[e.a.host] = tc.rights
			require.Equal(t, want, e.rights(t))
		})
	}

	for i, id := range []string{"ab%2F 1", providerID, providerID} {
		body := e.notification(unshared, fileFields, id, "")
		status := e.post(t, "notifications", "127.0.0.1", body, e.a.key)
		name := fmt.Sprintf("withdrawal %d for %q", i+1, id)
		require.Equal(t, 201, status, name)
		if id == providerID {
			delete(want, e.a.host)
		}
		require.Equal(t, want, e.rights(t), name)
	}
}

func TestJSONStoreRefusesShareNotifications(t *testing.T) {
	e := newGrantEnv(t, "json")
	e.receive(t)
	before := e.rights(t)
	for typ, permissions := range map[string]string{unshared: "", changePermission: `["read"]`} {
		body := e.notification(typ, fileFields, providerID, permissions)
		require.Equal(t, 501, e.post(t, "notifications", "127.0.0.1", body, e.a.key), typ)
		body = e.notification(typ, `"resourceType":"thing"`, providerID, permissions)
		require.Equal(t, 400, e.post(t, "notifications", "127.0.0.1", body, e.a.key), typ)
	}
	require.Equal(t, before, e.rights(t))
}

func TestIncomingShareAPIRefusesOtherCalls(t *testing.T) {
	e := newGrantEnv(t, "sql")
	e.receive(t)
	before := e.rights(t)
	scopes, err := scope.AddOwnerScope(nil)
	require.NoError(t, err)
	manager, err := jwt.New(map[string]any{"secret": testJWT})
	require.NoError(t, err)
	tkn, err := manager.MintToken(t.Context(), alice, scopes)
	require.NoError(t, err)
	user := metadata.AppendToOutgoingContext(context.Background(), appctx.TokenHeader, tkn)
	reva, err := scope.ContextWithMachineScope(appctx.ContextSetUser(context.Background(), alice))
	require.NoError(t, err)
	gw, err := service.Gateway(t.Context())
	require.NoError(t, err)

	check := func(name string, want rpc.Code, status *rpc.Status, err error) {
		t.Helper()
		require.NoError(t, err, name)
		require.Equalf(t, want, status.GetCode(), "%s: %s", name, status.GetMessage())
		require.Equal(t, before, e.rights(t), name)
	}
	const file = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE
	checkDelete := func(name string, ctx context.Context, resource ocm.SharedResourceType, collection string, want rpc.Code) {
		t.Helper()
		res, err := gw.DeleteOCMIncomingShare(ctx, &incoming.DeleteOCMIncomingShareRequest{
			SenderDomain: e.a.host, ProviderId: providerID, SharedResourceType: resource, CollectionId: collection,
		})
		check(name, want, res.GetStatus(), err)
	}
	checkDelete("user deletes", user, file, "", rpc.Code_CODE_PERMISSION_DENIED)
	checkDelete("collection", reva, file, "1", rpc.Code_CODE_UNIMPLEMENTED)
	checkDelete("delete without a type", reva, ocm.SharedResourceType_SHARE_RESOURCE_TYPE_INVALID, "", rpc.Code_CODE_INVALID_ARGUMENT)
	checkDelete("unknown resource type", reva, 99, "", rpc.Code_CODE_INVALID_ARGUMENT)

	checkUpdate := func(name string, ctx context.Context, typ incoming.NotificationType, id string, permissions *provider.ResourcePermissions, want rpc.Code) {
		t.Helper()
		res, err := gw.UpdateOCMIncomingShare(ctx, &incoming.UpdateOCMIncomingShareRequest{
			SenderDomain: e.a.host, ProviderId: id, SharedResourceType: file,
			NotificationType: typ, Permissions: permissions,
		})
		check(name, want, res.GetStatus(), err)
	}
	const change = incoming.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION
	none := &provider.ResourcePermissions{}
	checkUpdate("user updates", user, change, providerID, none, rpc.Code_CODE_PERMISSION_DENIED)
	checkUpdate("other update", reva, incoming.NotificationType_NOTIFICATION_TYPE_INVALID, providerID, none, rpc.Code_CODE_UNIMPLEMENTED)
	checkUpdate("missing provider ID", reva, change, "", nil, rpc.Code_CODE_INVALID_ARGUMENT)
	checkUpdate("omitted permissions", reva, change, providerID, nil, rpc.Code_CODE_OK)
}

func TestSignedContactRemovalIsContactOnly(t *testing.T) {
	e := newGrantEnv(t, "sql")
	e.receive(t)
	shares := e.rights(t)
	carol := &userpb.UserId{OpaqueId: "carol"}
	bob := func(s signer) *userpb.UserId {
		return &userpb.UserId{OpaqueId: "bob", Idp: s.host, Type: userpb.UserType_USER_TYPE_FEDERATED}
	}
	nested := bob(e.a)
	nested.OpaqueId += "@" + e.a.host
	for _, c := range [][2]*userpb.UserId{{alice.Id, bob(e.a)}, {alice.Id, bob(e.b)}, {carol, bob(e.a)}, {carol, nested}} {
		require.NoError(t, e.contacts.AddRemoteUser(t.Context(), c[0], &userpb.User{Id: c[1]}))
	}
	contacts := func() (n int) {
		for _, u := range []*userpb.UserId{alice.Id, carol} {
			found, err := e.contacts.FindRemoteUsers(t.Context(), u, "")
			require.NoError(t, err)
			n += len(found)
		}
		return n
	}
	for _, tc := range []struct {
		name, user, target string
		key                *httpsig.Key
		status, left       int
	}{
		{"unsigned", "bob@" + e.a.host, "alice@receiver.example.org", nil, 401, 4},
		{"signed by another server", "bob@" + e.a.host, "alice@receiver.example.org", e.b.key, 401, 4},
		{"user of another server", "bob@" + e.b.host, "alice@receiver.example.org", e.a.key, 400, 4},
		{"not our user", "bob@" + e.a.host, "alice@other.example.org", e.a.key, 400, 4},
		{"no such contact", "dave@" + e.a.host, "alice@receiver.example.org", e.a.key, 201, 4},
		{"no shorter fallback", nested.OpaqueId + "@" + e.a.host, "alice@Receiver.example.org", e.a.key, 201, 4},
		{"nested contact", nested.OpaqueId + "@" + e.a.host, "carol@receiver.example.org", e.a.key, 201, 3},
		{"nested again", nested.OpaqueId + "@" + e.a.host, "carol@Receiver.example.org", e.a.key, 201, 3},
		{"single contact", "bob@" + e.a.host, "alice@receiver.example.org", e.a.key, 201, 2},
		{"again", "bob@" + e.a.host, "alice@receiver.example.org", e.a.key, 201, 2},
	} {
		body := fmt.Sprintf(`{"notificationType":"CONTACT_REMOVED","senderDomain":%q,"shareType":"user","notification":{"user":{"userId":%q,"targetUserId":%q}}}`, e.a.host, tc.user, tc.target)
		require.Equal(t, tc.status, e.post(t, "notifications", "127.0.0.1", body, tc.key), tc.name)
		require.Equal(t, tc.left, contacts(), tc.name)
	}
	_, err := e.contacts.GetRemoteUser(t.Context(), alice.Id, bob(e.a))
	require.Error(t, err)
	_, err = e.contacts.GetRemoteUser(t.Context(), carol, nested)
	require.Error(t, err)
	_, err = e.contacts.GetRemoteUser(t.Context(), carol, bob(e.a))
	require.NoError(t, err)
	require.Equal(t, shares, e.rights(t))
}
