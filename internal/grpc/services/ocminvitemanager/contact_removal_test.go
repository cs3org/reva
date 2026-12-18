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

package ocminvitemanager

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/internal/http/services/wellknown"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/cs3org/reva/v3/pkg/ocm/httpsig"
	invitesql "github.com/cs3org/reva/v3/pkg/ocm/invite/repository/sql"
	"github.com/stretchr/testify/require"
)

func contactSigningKey(t *testing.T) *httpsig.Key {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))
	key, err := httpsig.LoadKey(keyPath)
	require.NoError(t, err)
	return key
}

func TestContactRemovalSendsOnlyAcknowledgedLocalChange(t *testing.T) {
	dir := t.TempDir()
	key := contactSigningKey(t)
	jwks, err := key.JWKS()
	require.NoError(t, err)

	type capture struct {
		body []byte
		err  error
	}
	notices := make(chan capture, 8)
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{
			Endpoint: "http://" + r.Host + "/ocm", Enabled: true, Capabilities: []string{"notifications"},
			ResourceTypes: []wellknown.ResourceTypes{{Name: "file", Protocols: map[string]any{"webdav": "/dav"}}},
		})
	})
	mux.HandleFunc("/ocm/notifications", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = httpsig.Verify(r, body, "http://"+r.Host, func() ([]byte, error) { return jwks, nil })
		}
		notices <- capture{body, err}
		w.WriteHeader(http.StatusCreated)
	})
	peer := httptest.NewServer(mux)
	t.Cleanup(peer.Close)

	ctx := t.Context()
	repo, err := invitesql.New(ctx, map[string]any{"db_engine": "sqlite", "db_name": filepath.Join(dir, "contacts.sqlite")})
	require.NoError(t, err)
	svc := &service{
		conf: &config{ProviderDomain: "receiver.example.org:8443"}, repo: repo, signingKey: key,
		notifier: &ocmd.AsyncNotifier{
			Client: ocmd.NewPublicOnlyClientWithConfig(client.TransportConfig{AllowLoopback: true, Timeout: 2 * time.Second}),
			Key:    key,
		},
	}
	t.Cleanup(func() { _ = svc.Close() })

	local := &userpb.UserId{OpaqueId: "Alice@internal", Idp: "directory", Type: userpb.UserType_USER_TYPE_PRIMARY}
	remote := &userpb.UserId{OpaqueId: "Peer ", Idp: peer.Listener.Addr().String(), Type: userpb.UserType_USER_TYPE_FEDERATED}
	require.NoError(t, repo.AddRemoteUser(ctx, local, &userpb.User{Id: remote}))
	machine, err := scope.AddMachineScope(nil)
	require.NoError(t, err)
	inbound := &invitepb.DeleteAcceptedUserRequest{
		RemoteUserId:     remote,
		LocalUserId:      &userpb.UserId{OpaqueId: local.GetOpaqueId(), Idp: svc.conf.ProviderDomain},
		NotificationType: incoming.NotificationType_NOTIFICATION_TYPE_CONTACT_REMOVED,
	}
	res, err := svc.DeleteAcceptedUser(appctx.ContextSetScopes(ctx, machine), inbound)
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	_, err = repo.GetRemoteUser(ctx, local, remote)
	require.Error(t, err)

	require.NoError(t, repo.AddRemoteUser(ctx, local, &userpb.User{Id: remote}))
	ownerScopes, err := scope.AddOwnerScope(nil)
	require.NoError(t, err)
	localCtx := appctx.ContextSetScopes(appctx.ContextSetUser(ctx, &userpb.User{Id: local}), ownerScopes)
	unlink := &invitepb.DeleteAcceptedUserRequest{RemoteUserId: remote}
	for range 2 {
		res, err := svc.DeleteAcceptedUser(localCtx, unlink)
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	}
	_, err = repo.GetRemoteUser(ctx, local, remote)
	require.Error(t, err)
	select {
	case notice := <-notices:
		require.NoError(t, notice.err)
		require.JSONEq(t, `{"notificationType":"CONTACT_REMOVED","senderDomain":"receiver.example.org:8443","shareType":"user","notification":{"user":{"userId":"Alice@internal@receiver.example.org:8443","targetUserId":"Peer @`+remote.Idp+`"}}}`, string(notice.body))
	case <-time.After(5 * time.Second):
		t.Fatal("local unlink sent no notification")
	}
	select {
	case notice := <-notices:
		t.Fatalf("inbound unlink or duplicate local unlink sent an additional notification: %s (%v)", notice.body, notice.err)
	case <-time.After(250 * time.Millisecond):
	}
}
