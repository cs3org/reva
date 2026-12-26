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
	ocmincomingpb "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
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
	"github.com/cs3org/reva/v3/internal/http/services/wellknown"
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

const testJWT = "test-only-jwt-secret"

func init() { sharedconf.Init(&config.Shared{JWTSecret: testJWT}) }

var alice = &userpb.User{Id: &userpb.UserId{OpaqueId: "alice", Idp: "local.example.org", Type: userpb.UserType_USER_TYPE_PRIMARY}, Username: "alice"}

// signer is another OCM server. It does not advertise that it signs.
type signer struct {
	host    string
	key     *httpsig.Key
	keyFile string
}

func newSigner(t *testing.T) signer {
	name := ocmd.NewSigningKeyFile(t)
	key, err := httpsig.LoadKey(name)
	require.NoError(t, err)
	jwks, err := key.JWKS()
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{
			Endpoint: "http://" + r.Host, JwksURI: "http://" + r.Host + "/jwks",
			ResourceTypes: []wellknown.ResourceTypes{{Name: "file", Protocols: map[string]any{"webdav": "/dav"}}},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(jwks) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return signer{server.Listener.Addr().String(), key, name}
}

type grantEnv struct {
	handler  http.Handler
	repo     share.Repository
	contacts invite.Repository
	a, b     signer
}

// serve runs svc with the auth interceptor, like revad.
func serve(t *testing.T, svc rgrpc.Service, err error) string {
	require.NoError(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	authn, err := auth.NewUnary(map[string]any{"token_managers": map[string]any{"jwt": map[string]any{"secret": testJWT}}}, svc.UnprotectedEndpoints())
	require.NoError(t, err)
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(token.NewUnary(), authn))
	svc.Register(srv)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.Stop(); _ = svc.Close() })
	return lis.Addr().String()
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

	authorizer, err := ocmproviderauthorizer.New(ctx, map[string]any{"driver": "json", "drivers": map[string]any{"json": map[string]any{
		"providers": file("providers.json", providers), "verify_request_hostname": true,
	}}})
	addrs := map[string]string{service.NameOCMProvider: serve(t, authorizer, err)}
	incoming, err := ocmincoming.New(ctx, map[string]any{"driver": driver, "drivers": map[string]any{driver: conf}})
	addrs[service.NameOCMIncoming] = serve(t, incoming, err)
	contacts := map[string]any{"db_engine": "sqlite", "db_name": filepath.Join(t.TempDir(), "contacts")}
	invites, err := ocminvitemanager.New(ctx, map[string]any{
		"driver": "sql", "drivers": map[string]any{"sql": contacts}, "gatewaysvc": "localhost:0",
		"signing_key": e.b.keyFile, "provider_domain": "receiver.example.org",
	})
	addrs[service.NameOCMInvite] = serve(t, invites, err)
	users, err := userprovider.New(ctx, map[string]any{"driver": "json", "drivers": map[string]any{"json": map[string]any{
		"users": file("users.json", []*userpb.User{alice}),
	}}})
	addrs[service.NameUserProvider] = serve(t, users, err)
	gw, err := gateway.New(ctx, map[string]any{"token_managers": secret})
	addrs[service.NameGateway] = serve(t, gw, err)

	reg := memory.New(nil)
	for name, addr := range addrs {
		require.NoError(t, reg.Add(registry.NewService(name, []registry.Node{registry.NewNode(name, addr, map[string]string{
			registry.MetaTransport: registry.TransportGRPC, registry.MetaState: registry.StateReady,
		})})))
	}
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

// rights returns the rights of each share of alice, by the host of the sender.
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

func TestSignedNotificationsChangeOnlyTheNamedShare(t *testing.T) {
	e := newGrantEnv(t, "sql")
	e.receive(t)
	const unshared, change, editor = "SHARE_UNSHARED", "SHARE_CHANGE_PERMISSION", "read create update delete"
	rights := editor
	for _, tc := range []struct {
		name, typ, fields, file string
		key                     *httpsig.Key
		ip                      string
		status                  int
		// The rights afterwards, "-" if nothing changes.
		want string
	}{
		{"unsigned", unshared, `"resourceType":"file"`, ``, nil, "", 401, "-"},
		{"unsigned change", change, `"resourceType":"file"`, `,"permissions":[]`, nil, "", 401, "-"},
		{"signed by another server", unshared, `"resourceType":"file"`, ``, e.b.key, "", 401, "-"},
		{"other address", unshared, `"resourceType":"file"`, ``, e.a.key, "127.0.0.2", 403, "-"},
		{"unknown resource type", unshared, `"resourceType":"thing"`, ``, e.a.key, "", 400, "-"},
		{"unknown share type", unshared, `"resourceType":"file","shareType":"thing"`, ``, e.a.key, "", 400, "-"},
		{"embedded share", unshared, `"resourceType":"ro-crate"`, ``, e.a.key, "", 201, "-"},
		{"group share", change, `"resourceType":"file","shareType":"group"`, `,"permissions":[]`, e.a.key, "", 201, "-"},
		{"no permissions", change, `"resourceType":"file"`, ``, e.a.key, "", 201, "-"},
		{"view", change, `"resourceType":"file"`, `,"permissions":["read","view"]`, e.a.key, "", 501, "-"},
		{"create in a file", change, `"resourceType":"file"`, `,"permissions":["read","create"]`, e.a.key, "", 501, "-"},
		{"overwrite", change, `"resourceType":"file","shareType":"user"`, `,"permissions":["read","update"]`, e.a.key, "", 201, "read update"},
		{"share", change, `"resourceType":"file"`, `,"permissions":["read","share"]`, e.a.key, "", 201, "read share"},
		{"empty list", change, `"resourceType":"file"`, `,"permissions":[]`, e.a.key, "", 201, ""},
		{"write", change, `"resourceType":"file"`, `,"permissions":["read","write"]`, e.a.key, "", 201, editor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"notificationType":%q,"senderDomain":%q,%s,"notification":{"file":{"providerId":"Ab%%2F 1"%s}}}`, tc.typ, e.a.host, tc.fields, tc.file)
			require.Equal(t, tc.status, e.post(t, "notifications", max(tc.ip, "127.0.0.1"), body, tc.key))
			if tc.want != "-" {
				rights = tc.want
			}
			require.Equal(t, map[string]string{e.a.host: rights, e.b.host: editor}, e.rights(t))
		})
	}

	for _, id := range []string{"ab%2F 1", "Ab%2F 1", "Ab%2F 1"} {
		require.Equal(t, 201, e.post(t, "notifications", "127.0.0.1", fmt.Sprintf(`{"notificationType":"SHARE_UNSHARED","senderDomain":%q,"resourceType":"file","notification":{"file":{"providerId":%q}}}`, e.a.host, id), e.a.key))
		want := map[string]string{e.b.host: editor}
		if id == "ab%2F 1" {
			want[e.a.host] = rights
		}
		require.Equal(t, want, e.rights(t))
	}
}

func TestJSONStoreRefusesShareNotifications(t *testing.T) {
	e := newGrantEnv(t, "json")
	e.receive(t)
	before := e.rights(t)
	for typ, permissions := range map[string]string{"SHARE_UNSHARED": "", "SHARE_CHANGE_PERMISSION": `,"permissions":["read"]`} {
		body := fmt.Sprintf(`{"notificationType":%q,"senderDomain":%q,"resourceType":"file","notification":{"file":{"providerId":"Ab%%2F 1"%s}}}`, typ, e.a.host, permissions)
		require.Equal(t, 501, e.post(t, "notifications", "127.0.0.1", body, e.a.key))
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

	const file, change = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE, ocmincomingpb.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION
	none := &provider.ResourcePermissions{}
	del := func(r *ocmincomingpb.DeleteOCMIncomingShareRequest) func(context.Context) (*rpc.Status, error) {
		r.SenderDomain, r.ProviderId = e.a.host, "Ab%2F 1"
		return func(ctx context.Context) (*rpc.Status, error) {
			res, err := gw.DeleteOCMIncomingShare(ctx, r)
			return res.GetStatus(), err
		}
	}
	upd := func(r *ocmincomingpb.UpdateOCMIncomingShareRequest) func(context.Context) (*rpc.Status, error) {
		r.SenderDomain, r.ProviderId = e.a.host, "Ab%2F 1"
		return func(ctx context.Context) (*rpc.Status, error) {
			res, err := gw.UpdateOCMIncomingShare(ctx, r)
			return res.GetStatus(), err
		}
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		call func(context.Context) (*rpc.Status, error)
		want rpc.Code
	}{
		"user deletes":          {user, del(&ocmincomingpb.DeleteOCMIncomingShareRequest{SharedResourceType: file}), rpc.Code_CODE_PERMISSION_DENIED},
		"user updates":          {user, upd(&ocmincomingpb.UpdateOCMIncomingShareRequest{SharedResourceType: file, NotificationType: change, Permissions: none}), rpc.Code_CODE_PERMISSION_DENIED},
		"collection":            {reva, del(&ocmincomingpb.DeleteOCMIncomingShareRequest{SharedResourceType: file, CollectionId: "1"}), rpc.Code_CODE_UNIMPLEMENTED},
		"delete without a type": {reva, del(&ocmincomingpb.DeleteOCMIncomingShareRequest{}), rpc.Code_CODE_INVALID_ARGUMENT},
		"other update":          {reva, upd(&ocmincomingpb.UpdateOCMIncomingShareRequest{SharedResourceType: file, Permissions: none}), rpc.Code_CODE_UNIMPLEMENTED},
		"no permissions":        {reva, upd(&ocmincomingpb.UpdateOCMIncomingShareRequest{SharedResourceType: file, NotificationType: change}), rpc.Code_CODE_INVALID_ARGUMENT},
	} {
		st, err := tc.call(tc.ctx)
		require.NoError(t, err, name)
		require.Equal(t, tc.want, st.GetCode(), name)
		require.Equal(t, before, e.rights(t), name)
	}
}

func TestSignedContactRemovalIsContactOnly(t *testing.T) {
	e := newGrantEnv(t, "sql")
	e.receive(t)
	shares := e.rights(t)
	carol := &userpb.UserId{OpaqueId: "carol"}
	bob := func(s signer) *userpb.UserId {
		return &userpb.UserId{OpaqueId: "bob", Idp: s.host, Type: userpb.UserType_USER_TYPE_FEDERATED}
	}
	sibling := bob(e.a)
	sibling.OpaqueId += "@" + e.a.host
	for _, c := range [][2]*userpb.UserId{{alice.Id, sibling}, {alice.Id, bob(e.a)}, {alice.Id, bob(e.b)}, {carol, bob(e.a)}} {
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
		{"contact with a host in its opaque ID", "bob@" + e.a.host + "@" + e.a.host, "alice@Receiver.example.org", e.a.key, 201, 3},
		{"again", "bob@" + e.a.host + "@" + e.a.host, "alice@receiver.example.org", e.a.key, 201, 3},
	} {
		body := fmt.Sprintf(`{"notificationType":"CONTACT_REMOVED","senderDomain":%q,"shareType":"user","notification":{"user":{"userId":%q,"targetUserId":%q}}}`, e.a.host, tc.user, tc.target)
		require.Equal(t, tc.status, e.post(t, "notifications", "127.0.0.1", body, tc.key), tc.name)
		require.Equal(t, tc.left, contacts(), tc.name)
	}
	_, err := e.contacts.GetRemoteUser(t.Context(), alice.Id, bob(e.a))
	require.NoError(t, err)
	_, err = e.contacts.GetRemoteUser(t.Context(), alice.Id, sibling)
	require.Error(t, err)
	require.Equal(t, shares, e.rights(t))
}
