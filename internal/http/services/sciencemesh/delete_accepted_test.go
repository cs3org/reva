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

package sciencemesh

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	"github.com/cs3org/reva/v3/internal/grpc/services/ocminvitemanager"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	_ "github.com/cs3org/reva/v3/pkg/ocm/invite/repository/json"
	"github.com/cs3org/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/cs3org/reva/v3/pkg/ocm/invite/repository/registry"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type contactGateway struct {
	gateway.GatewayAPIClient
	invites invitepb.InviteAPIServer
}

func (g contactGateway) DeleteAcceptedUser(ctx context.Context, req *invitepb.DeleteAcceptedUserRequest, _ ...grpc.CallOption) (*invitepb.DeleteAcceptedUserResponse, error) {
	return g.invites.DeleteAcceptedUser(ctx, req)
}

func TestDeleteAcceptedJSONAliases(t *testing.T) {
	file := filepath.Join(t.TempDir(), "contacts.json")
	const data = `{"accepted_users":{"alice":[
		{"id":{"opaque_id":"bob","idp":"Peer.example"}},
		{"id":{"opaque_id":"bob","idp":"peer.example"}},
		{"id":{"opaque_id":"carol"}},
		{"id":{"opaque_id":"carol","idp":"peer.example"}},
		{"id":{"opaque_id":"dave","idp":"peer.example"}},
		{"id":{"opaque_id":"dave","idp":"peer.example"}}
	]}}`
	require.NoError(t, os.WriteFile(file, []byte(data), 0600))
	ctx := appctx.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "alice"}})
	svc, err := ocminvitemanager.New(ctx, map[string]any{
		"driver": "json", "drivers": map[string]map[string]any{"json": {"file": file}},
		"signing_key": writeKeyFile(t), "provider_domain": "local.example", "gatewaysvc": "localhost:0",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Close() })
	installLaunchGateway(t, contactGateway{invites: svc.(invitepb.InviteAPIServer)})
	for _, body := range []string{"user_id=bob", "user_id=carol", "user_id=dave&idp=peer.example"} {
		r := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/delete-accepted-user", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		(&tokenHandler{}).DeleteAccepted(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code, body)
	}
	got, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, data, string(got))
}

func TestDeleteAcceptedWithoutProvider(t *testing.T) {
	ctx := t.Context()
	repo, err := memory.New(ctx, nil)
	require.NoError(t, err)
	const driver = "delete-accepted-test"
	registry.Register(driver, func(context.Context, map[string]any) (invite.Repository, error) { return repo, nil })
	t.Cleanup(func() { delete(registry.NewFuncs, driver) })
	svc, err := ocminvitemanager.New(ctx, map[string]any{
		"driver": driver, "signing_key": writeKeyFile(t), "provider_domain": "local.example", "gatewaysvc": "localhost:0",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Close() })
	installLaunchGateway(t, contactGateway{invites: svc.(invitepb.InviteAPIServer)})
	for _, tc := range []struct {
		name, mediaType, body, query string
	}{
		{"json", "application/json", `{"user_id":"Bob "}`, ""},
		{"form", "application/x-www-form-urlencoded", "user_id=Bob+", ""},
		{"query", "", "", "?user_id=Bob+"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &userpb.UserId{OpaqueId: tc.name}
			ctx := appctx.ContextSetUser(t.Context(), &userpb.User{Id: local})
			remove := func() int {
				r := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/delete-accepted-user"+tc.query, strings.NewReader(tc.body))
				r.Header.Set("Content-Type", tc.mediaType)
				w := httptest.NewRecorder()
				(&tokenHandler{}).DeleteAccepted(w, r)
				return w.Code
			}
			peer := &userpb.UserId{OpaqueId: "Bob ", Idp: "peer.example"}
			require.NoError(t, repo.AddRemoteUser(ctx, local, &userpb.User{Id: peer}))
			for range 2 {
				require.Equal(t, http.StatusOK, remove())
				users, err := repo.FindRemoteUsers(ctx, local, "")
				require.NoError(t, err)
				require.Empty(t, users)
			}
			require.NoError(t, repo.AddRemoteUser(ctx, local, &userpb.User{Id: peer}))
			require.NoError(t, repo.AddRemoteUser(ctx, local, &userpb.User{Id: &userpb.UserId{OpaqueId: peer.OpaqueId}}))
			require.Equal(t, http.StatusBadRequest, remove())
			users, err := repo.FindRemoteUsers(ctx, local, "")
			require.NoError(t, err)
			require.Len(t, users, 2)
			require.NoError(t, repo.DeleteRemoteUser(ctx, local, peer))
			require.Equal(t, http.StatusOK, remove())
		})
	}
}
