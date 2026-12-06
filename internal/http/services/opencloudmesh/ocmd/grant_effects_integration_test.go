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
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	gatewaypb "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmincomingpb "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpcpb "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/cmd/revad/pkg/config"
	"github.com/cs3org/reva/v3/internal/grpc/interceptors/auth"
	"github.com/cs3org/reva/v3/internal/grpc/interceptors/token"
	"github.com/cs3org/reva/v3/internal/grpc/services/gateway"
	"github.com/cs3org/reva/v3/internal/grpc/services/ocmincoming"
	"github.com/cs3org/reva/v3/internal/grpc/services/ocmproviderauthorizer"
	"github.com/cs3org/reva/v3/internal/grpc/services/userprovider"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/internal/http/services/wellknown"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/notifications/backends"
	"github.com/cs3org/reva/v3/pkg/ocm/httpsig"
	_ "github.com/cs3org/reva/v3/pkg/ocm/provider/authorizer/json"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/cs3org/reva/v3/pkg/ocm/share/repository/json"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/registry"
	"github.com/cs3org/reva/v3/pkg/registry/memory"
	"github.com/cs3org/reva/v3/pkg/rgrpc"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/cs3org/reva/v3/pkg/service"
	_ "github.com/cs3org/reva/v3/pkg/share/cache/memory"
	sqlmgr "github.com/cs3org/reva/v3/pkg/share/manager/sql"
	"github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
	"github.com/cs3org/reva/v3/pkg/sharedconf"
	"github.com/cs3org/reva/v3/pkg/token/manager/jwt"
	_ "github.com/cs3org/reva/v3/pkg/user/manager/json"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const testJWT = "test-only-jwt-secret"
const publicNotificationURI = "https://receiver.example.org:8443/ocm/notifications"

func init() { sharedconf.Init(&config.Shared{JWTSecret: testJWT}) }

func signingPeer(t *testing.T) (*httptest.Server, *httpsig.Key, string) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(name, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	key, err := httpsig.LoadKey(name)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := key.JWKS()
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{
			Endpoint: "http://" + r.Host, JwksURI: "http://" + r.Host + "/jwks",
			ResourceTypes: []wellknown.ResourceTypes{{Name: "file", Protocols: map[string]any{"webdav": "/dav"}}},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(jwks) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, key, name
}

type env struct {
	handler     http.Handler
	repo        share.Repository
	gateway     string
	origin      string
	key         *httpsig.Key
	persistence string
	keyPath     string
	registry    registry.Registry
}

// serve runs svc on its own gRPC server with the auth interceptor and the
// unprotected endpoints of the service, as revad does.
func serve(t *testing.T, svc rgrpc.Service) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	authn, err := auth.NewUnary(map[string]any{"token_managers": map[string]any{"jwt": map[string]any{"secret": testJWT}}}, svc.UnprotectedEndpoints())
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(token.NewUnary(), authn))
	svc.Register(srv)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func newEnv(t *testing.T, driver string) *env {
	t.Helper()
	return newEnvWithEvents(t, driver, nil, nil)
}

func newEnvWithEvents(t *testing.T, driver string, queue *backends.NATSConfig, localUser *userpb.User) *env {
	t.Helper()
	ctx := context.Background()
	persistence := filepath.Join(t.TempDir(), "ocm."+driver)
	cfg := map[string]any{"db_engine": "sqlite", "db_name": persistence}
	openRepo := sqlmgr.NewOCMShareManager
	if driver == "json" {
		cfg = map[string]any{"file": persistence}
		openRepo = jsonrepo.New
	}
	peer, key, keyPath := signingPeer(t)
	origin := peer.Listener.Addr().String()
	providers := filepath.Join(t.TempDir(), "providers.json")
	if err := os.WriteFile(providers, []byte(fmt.Sprintf(`[{"domain":%q,"services":[{"endpoint":{"type":{"name":"OCM"},"path":"http://%s/ocm"},"host":"127.0.0.1"}]}]`, origin, origin)), 0600); err != nil {
		t.Fatal(err)
	}
	authorizer, err := ocmproviderauthorizer.New(ctx, map[string]any{
		"driver": "json", "drivers": map[string]any{"json": map[string]any{"providers": providers, "verify_request_hostname": true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	drivers := map[string]any{driver: cfg}
	incomingConfig := map[string]any{"driver": driver, "drivers": drivers}
	if queue != nil {
		incomingConfig["user_events"] = map[string]any{
			"share_withdrawn": withdrawnEvent, "share_permissions_changed": permissionsEvent,
		}
	}
	incoming, err := ocmincoming.New(ctx, incomingConfig)
	if err != nil {
		t.Fatal(err)
	}
	gatewayConfig := map[string]any{"token_managers": map[string]any{"jwt": map[string]any{"secret": testJWT}}}
	if queue != nil {
		gatewayConfig["events"] = map[string]any{"nats": map[string]any{"address": queue.Address, "namespace": queue.Namespace}}
	}
	gw, err := gateway.New(ctx, gatewayConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gw.Close() })
	ready := map[string]string{registry.MetaTransport: registry.TransportGRPC, registry.MetaState: registry.StateReady}
	reg := memory.New(nil)
	gwAddr := serve(t, gw)
	users := filepath.Join(t.TempDir(), "users.json")
	if localUser == nil {
		localUser = recipient("alice-local")
		localUser.Username = "alice-local"
	}
	directory, err := json.Marshal([]*userpb.User{localUser})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(users, directory, 0600))
	userService, err := userprovider.New(ctx, map[string]any{
		"driver": "json", "drivers": map[string]any{"json": map[string]any{"users": users}},
	})
	require.NoError(t, err)
	for name, addr := range map[string]string{
		service.NameGateway:      gwAddr,
		service.NameOCMIncoming:  serve(t, incoming),
		service.NameOCMProvider:  serve(t, authorizer),
		service.NameUserProvider: serve(t, userService),
	} {
		if err := reg.Add(registry.NewService(name, []registry.Node{registry.NewNode(name, addr, ready)})); err != nil {
			t.Fatal(err)
		}
	}
	ocmd.UseTestClients(service.NewClients(reg, service.FirstSelector{}))
	t.Cleanup(func() { ocmd.UseTestClients(nil) })

	conf := map[string]any{
		"gatewaysvc":                "localhost:0",
		"allow_loopback_federation": true,
		"http_sig_mode":             "permissive",
		"auto_accept_providers":     []string{".*"},
		"endpoint":                  "https://receiver.example.org:8443",
		"token_managers":            map[string]any{"jwt": map[string]any{"secret": testJWT}},
	}
	svc, err := ocmd.New(ctx, conf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	repo, err := openRepo(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := router.New()
	svc.Routes(r.Service("ocmd"))
	return &env{handler: r, repo: repo, gateway: gwAddr, origin: origin, key: key, persistence: persistence, keyPath: keyPath, registry: reg}
}

func (e *env) notify(t *testing.T, addr, body string, signed bool) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, publicNotificationURI, strings.NewReader(body))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = addr
	if signed {
		if err := e.key.Sign(req, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusCreated && rec.Body.Len() != 0 {
		t.Fatalf("201 with a body: %q", rec.Body.String())
	}
	return rec.Code
}

func unshared(origin, id, rt string) string {
	return `{"notificationType":"SHARE_UNSHARED","senderDomain":"` + origin + `","resourceType":"` + rt + `","notification":{"file":{"providerId":"` + id + `"}}}`
}

func recipient(id string) *userpb.User {
	return &userpb.User{Id: &userpb.UserId{OpaqueId: id, Idp: "local.example.org", Type: userpb.UserType_USER_TYPE_PRIMARY}}
}

func (e *env) store(t *testing.T, to, origin, id, secret string) *ocm.ReceivedShare {
	t.Helper()
	return e.storeFor(t, recipient(to).Id, origin, id, secret)
}

func (e *env) storeFor(t *testing.T, to *userpb.UserId, origin, id, secret string) *ocm.ReceivedShare {
	t.Helper()
	now := &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Unix())}
	rs, err := e.repo.StoreReceivedShare(context.Background(), &ocm.ReceivedShare{
		Name:          "doc",
		RemoteShareId: id,
		Grantee: &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{
			UserId: to,
		}},
		Owner:              &userpb.UserId{OpaqueId: "service", Idp: "owner.example.org"},
		Creator:            &userpb.UserId{OpaqueId: "alice", Idp: origin},
		Ctime:              now,
		Mtime:              now,
		RecipientType:      ocm.RecipientType_RECIPIENT_TYPE_USER,
		SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
		State:              ocm.ShareState_SHARE_STATE_ACCEPTED,
		Protocols: []*ocm.Protocol{share.NewWebDAVProtocol("https://"+origin+"/dav", secret,
			&ocm.SharePermissions{Permissions: permissions.NewViewerRole().CS3ResourcePermissions()}, nil, nil)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func (e *env) get(t *testing.T, to string, rs *ocm.ReceivedShare) *ocm.ReceivedShare {
	t.Helper()
	got, err := e.repo.GetReceivedShare(context.Background(), recipient(to), &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: rs.Id}})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSignedNotificationWithdrawsExactGrant(t *testing.T) {
	e := newEnv(t, "sql")
	a := e.store(t, "alice-local", e.origin, "42", "secret-a")
	b := e.store(t, "alice-local", e.origin, "43", "secret-b")
	c := e.store(t, "unrelated-local", "other.example.org", "42", "secret-c")
	body := unshared(e.origin, "42", "file")
	reader, err := gorm.Open(sqlite.Open(e.persistence+"?mode=ro"), &gorm.Config{})
	require.NoError(t, err)
	connPool, err := reader.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connPool.Close()) })
	type snapshot struct {
		shares    []model.OcmReceivedShare
		protocols []model.OcmReceivedShareProtocol
	}
	read := func(t *testing.T) snapshot {
		t.Helper()
		var state snapshot
		require.NoError(t, reader.Unscoped().Order("id").Find(&state.shares).Error)
		require.NoError(t, reader.Unscoped().Order("id").Find(&state.protocols).Error)
		return state
	}
	initial := read(t)
	require.Len(t, initial.shares, 3)
	require.Len(t, initial.protocols, 3)
	id, err := strconv.ParseUint(a.GetId().GetOpaqueId(), 10, 64)
	require.NoError(t, err)
	require.Equal(t, uint(id), initial.shares[0].ID)
	require.Equal(t, uint(id), initial.protocols[0].OcmReceivedShareID)
	for _, tc := range []struct {
		name, from, body string
		signed           bool
		status           int
	}{
		{"unsigned permissive peer", "127.0.0.1:1234", body, false, http.StatusUnauthorized},
		{"wrong source IP", "127.0.0.2:1234", body, true, http.StatusForbidden},
		{"unregistered complete host", "127.0.0.1:1234", unshared("127.0.0.1", "42", "file"), true, http.StatusForbidden},
		{"wrong resource type", "127.0.0.1:1234", unshared(e.origin, "42", "folder"), true, http.StatusCreated},
		{"different opaque selector", "127.0.0.1:1234", unshared(e.origin, "042", "file"), true, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := e.notify(t, tc.from, tc.body, tc.signed); got != tc.status {
				t.Fatalf("status %d, want %d", got, tc.status)
			}
			e.get(t, "alice-local", a)
			require.Equal(t, initial, read(t))
		})
	}
	conn, err := grpc.NewClient(e.gateway, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	gateway := gatewaypb.NewGatewayAPIClient(conn)
	ctx := context.Background()
	deleteRequest := &ocmincomingpb.DeleteOCMIncomingShareRequest{
		SenderDomain: e.origin, ProviderId: "42", SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
	}
	_, err = gateway.DeleteOCMIncomingShare(ctx, deleteRequest)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	ownerScopes, err := scope.AddOwnerScope(nil)
	require.NoError(t, err)
	tokens, err := jwt.New(map[string]any{"secret": testJWT})
	require.NoError(t, err)
	ownerToken, err := tokens.MintToken(ctx, recipient("alice-local"), ownerScopes)
	require.NoError(t, err)
	ownerCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(appctx.TokenHeader, ownerToken))
	_, err = gateway.DeleteOCMIncomingShare(ownerCtx, &ocmincomingpb.DeleteOCMIncomingShareRequest{})
	require.ErrorContains(t, err, "not implemented")
	unauthorizedDelete, err := gateway.DeleteOCMIncomingShare(ownerCtx, deleteRequest)
	require.NoError(t, err)
	require.Equal(t, rpcpb.Code_CODE_PERMISSION_DENIED, unauthorizedDelete.GetStatus().GetCode())
	unauthorizedUpdate, err := gateway.UpdateOCMIncomingShare(ownerCtx, &ocmincomingpb.UpdateOCMIncomingShareRequest{
		NotificationType: ocmincomingpb.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION,
		SenderDomain:     e.origin, ProviderId: "42", SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
		Permissions: &provider.ResourcePermissions{},
	})
	require.NoError(t, err)
	require.Equal(t, rpcpb.Code_CODE_PERMISSION_DENIED, unauthorizedUpdate.GetStatus().GetCode())
	require.Equal(t, initial, read(t))
	afterWithdrawal := snapshot{shares: initial.shares[1:], protocols: initial.protocols[1:]}
	for _, tc := range []struct{ name, body string }{
		{"committed removal", body}, {"duplicate", body}, {"absent selector", unshared(e.origin, "absent", "file")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, http.StatusCreated, e.notify(t, "127.0.0.1:1234", tc.body, true))
			require.Equal(t, afterWithdrawal, read(t))
		})
	}
	_, err = e.repo.GetReceivedShare(context.Background(), recipient("alice-local"), &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: a.Id}})
	if !errors.Is(err, share.ErrShareNotFound) {
		t.Fatalf("withdrawn share lookup: %v", err)
	}
	e.get(t, "alice-local", b)
	e.get(t, "unrelated-local", c)
}

func TestSignedNotificationDoesNotWithdrawFromJSON(t *testing.T) {
	e := newEnv(t, "json")
	grant := e.store(t, "alice-local", e.origin, "42", "fixture-token")
	unrelated := e.store(t, "alice-local", e.origin, "43", "unrelated-token")
	beforeGrant := e.get(t, "alice-local", grant)
	beforeUnrelated := e.get(t, "alice-local", unrelated)
	beforeFile, err := os.ReadFile(e.persistence)
	require.NoError(t, err)

	response := e.notify(t, "127.0.0.1:1234", unshared(e.origin, "42", "file"), true)
	require.Equal(t, http.StatusNotImplemented, response)
	afterFile, err := os.ReadFile(e.persistence)
	require.NoError(t, err)
	require.True(t, bytes.Equal(beforeFile, afterFile), "unsupported withdrawal changed the storage file")
	require.True(t, proto.Equal(beforeGrant, e.get(t, "alice-local", grant)))
	require.True(t, proto.Equal(beforeUnrelated, e.get(t, "alice-local", unrelated)))
}

func TestSignedCreateAndGrantEffects(t *testing.T) {
	e := newEnv(t, "sql")
	ctx := context.Background()
	const id = "exact @%2F provider ID"
	ordinary := e.store(t, "unrelated-local", "unrelated.example", id, "unrelated")
	ordinaryBefore := e.get(t, "unrelated-local", ordinary)
	create, err := json.Marshal(map[string]any{
		"shareWith": "alice-local@local.example.org", "name": "document", "providerId": id,
		"sender": "sender@" + e.origin, "owner": "owner@different-owner.example",
		"shareType": "user", "resourceType": "file",
		"protocol": map[string]any{"webdav": map[string]any{
			"sharedSecret": "fixture-grant", "permissions": []string{"read", "write"},
			"uri": "http://" + e.origin + "/dav/document",
		}},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "https://receiver.example.org:8443/ocm/shares", bytes.NewReader(create))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:1234"
	require.NoError(t, e.key.Sign(req, create))
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	listed, err := e.repo.ListReceivedShares(ctx, recipient("alice-local"), nil)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	grant := listed[0]
	require.Equal(t, id, grant.GetRemoteShareId())
	require.Equal(t, e.origin, grant.GetCreator().GetIdp())
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: grant.Id}}
	_, err = e.repo.GetReceivedShare(ctx, recipient("unrelated-local"), ref)
	require.ErrorIs(t, err, share.ErrShareNotFound)

	protocol := func() *ocm.WebDAVProtocol {
		t.Helper()
		return e.get(t, "alice-local", grant).GetProtocols()[0].GetWebdavOptions()
	}
	initial := protocol()
	require.True(t, initial.GetPermissions().GetPermissions().GetMove(), "ordinary editor fixture should have native rights")
	notify := func(resource, recipient, permissions string, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"notificationType":"SHARE_CHANGE_PERMISSION","senderDomain":%q,"resourceType":%q,"shareType":%q,"notification":{"file":{"providerId":%q%s}}}`,
			e.origin, resource, recipient, id, permissions)
		require.Equal(t, want, e.notify(t, "127.0.0.1:1234", body, true))
	}
	notify("file", "user", "", http.StatusCreated)
	notify("folder", "user", `,"permissions":[]`, http.StatusCreated)
	notify("file", "group", `,"permissions":[]`, http.StatusNotImplemented)
	notify("file", "user", `,"permissions":["create"]`, http.StatusNotImplemented)
	notify("file", "user", `,"permissions":["read","write"]`, http.StatusCreated)
	require.True(t, proto.Equal(initial, protocol()), "an unchanged or unsupported notice modified the grant")

	overwrite := &ocm.SharePermissions{Permissions: &provider.ResourcePermissions{
		GetPath: true, Stat: true, ListContainer: true, InitiateFileDownload: true, InitiateFileUpload: true,
	}}
	for range 2 {
		notify("file", "user", `,"permissions":["read","update"]`, http.StatusCreated)
		got := protocol()
		require.True(t, proto.Equal(overwrite, got.GetPermissions()), "file overwrite snapshot %v", got.GetPermissions())
		require.Equal(t, initial.GetSharedSecret(), got.GetSharedSecret())
	}

	for _, tc := range []struct {
		member string
		want   []string
	}{
		{`,"permissions":["read","share"]`, []string{"read", "share"}},
		{`,"permissions":[]`, []string{}},
	} {
		snapshot, err := share.ParseWebDAVPermissions(tc.want)
		require.NoError(t, err)
		for range 2 {
			notify("file", "user", tc.member, http.StatusCreated)
			got := protocol()
			require.True(t, proto.Equal(snapshot, got.GetPermissions()), "exact permission readback %v", got.GetPermissions())
			require.Equal(t, initial.GetSharedSecret(), got.GetSharedSecret())
		}
	}
	body := fmt.Sprintf(`{"notificationType":"SHARE_UNSHARED","senderDomain":%q,"resourceType":"file","shareType":"user","notification":{"file":{"providerId":%q}}}`, e.origin, id)
	require.Equal(t, http.StatusCreated, e.notify(t, "127.0.0.1:1234", body, true))
	listed, err = e.repo.ListReceivedShares(ctx, recipient("alice-local"), nil)
	require.NoError(t, err)
	require.Empty(t, listed)
	require.True(t, proto.Equal(ordinaryBefore, e.get(t, "unrelated-local", ordinary)))
}
