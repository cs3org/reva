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
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmincoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/rs/zerolog"
)

type recordingNotifier struct {
	sent []string
	last *ocmd.OutgoingNotification
	err  error
}

func (r *recordingNotifier) NewNotification(_ context.Context, domain string, n *ocmd.OutgoingNotification) error {
	body, _ := json.Marshal(n)
	r.sent, r.last = append(r.sent, domain+" "+string(body)), n
	return r.err
}

func (r *recordingNotifier) Close() error { return nil }

func TestContactRemovalSendsOnlyAcknowledgedLocalChange(t *testing.T) {
	const notification = `peer.example {"notificationType":"CONTACT_REMOVED","senderDomain":"local.example","shareType":"user",` +
		`"notification":{"user":{"userId":"einstein@local.example@local.example","targetUserId":"marie@peer.example@peer.example"}}}`
	einstein, marie := &userpb.UserId{OpaqueId: "einstein@local.example", Idp: "idp"}, &userpb.UserId{OpaqueId: "marie@peer.example", Idp: "peer.example"}
	user := appctx.ContextSetUser(t.Context(), &userpb.User{Id: einstein})
	machineScope, err := scope.AddMachineScope(nil)
	if err != nil {
		t.Fatal(err)
	}
	reva := appctx.ContextSetScopes(appctx.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "service"}}), machineScope)
	const removed = ocmincoming.NotificationType_NOTIFICATION_TYPE_CONTACT_REMOVED
	local := &userpb.UserId{OpaqueId: einstein.OpaqueId, Idp: "local.example"}
	withoutProvider := &userpb.UserId{OpaqueId: marie.OpaqueId}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		req  *invitepb.DeleteAcceptedUserRequest
		seed *userpb.UserId
		fail bool
		code rpc.Code
		left bool
		sent []string
	}{
		{name: "removed", ctx: user, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: &userpb.UserId{OpaqueId: "marie@peer.example", Idp: "Peer.example"}}, code: rpc.Code_CODE_OK, sent: []string{notification}},
		{name: "not sent", ctx: user, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: &userpb.UserId{OpaqueId: "marie@peer.example", Idp: "Peer.example"}}, fail: true, code: rpc.Code_CODE_OK, sent: []string{notification}},
		{name: "no contact", ctx: user, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: &userpb.UserId{OpaqueId: "pierre", Idp: "peer.example"}}, code: rpc.Code_CODE_OK, left: true},
		{name: "omitted provider", ctx: user, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: &userpb.UserId{OpaqueId: marie.OpaqueId}}, code: rpc.Code_CODE_OK, sent: []string{notification}},
		{name: "unknown provider", ctx: user, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: withoutProvider}, seed: withoutProvider, code: rpc.Code_CODE_OK},
		{name: "notified", ctx: reva, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: marie, LocalUserId: local, NotificationType: removed}, code: rpc.Code_CODE_OK},
		{name: "notified without host", ctx: reva, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: withoutProvider, LocalUserId: local, NotificationType: removed}, code: rpc.Code_CODE_INVALID_ARGUMENT, left: true},
		{name: "notified for another host", ctx: reva, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: marie, LocalUserId: &userpb.UserId{OpaqueId: einstein.OpaqueId, Idp: "other.example"}, NotificationType: removed}, code: rpc.Code_CODE_INVALID_ARGUMENT, left: true},
		{name: "other notification", ctx: reva, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: marie, LocalUserId: local}, code: rpc.Code_CODE_UNIMPLEMENTED, left: true},
		{name: "user as notification", ctx: user, req: &invitepb.DeleteAcceptedUserRequest{RemoteUserId: marie, LocalUserId: local, NotificationType: removed}, code: rpc.Code_CODE_PERMISSION_DENIED, left: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, err := memory.New(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			contact := &userpb.User{Id: cmp.Or(tc.seed, marie)}
			if err := repo.AddRemoteUser(t.Context(), einstein, contact); err != nil {
				t.Fatal(err)
			}
			sent := &recordingNotifier{}
			if tc.fail {
				sent.err = errors.New("shutting down")
			}
			svc := &service{conf: &config{ProviderDomain: "Local.example"}, repo: repo, notifier: sent}
			res, err := svc.DeleteAcceptedUser(tc.ctx, tc.req)
			if err != nil || res.Status.Code != tc.code {
				t.Fatalf("%v, %v", res, err)
			}
			if _, err := repo.GetRemoteUser(t.Context(), einstein, contact.Id); (err == nil) != tc.left {
				t.Fatalf("contact left: %v, want %v", err == nil, tc.left)
			}
			if !slices.Equal(sent.sent, tc.sent) {
				t.Fatalf("sent %v, want %v", sent.sent, tc.sent)
			}
			if sent.last == nil {
				return
			}
			tc.req.RemoteUserId.OpaqueId = "other"
			before := sent.last.StillCurrent(t.Context())
			if err := repo.AddRemoteUser(t.Context(), einstein, contact); err != nil {
				t.Fatal(err)
			}
			if !before || sent.last.StillCurrent(t.Context()) {
				t.Fatal("a removal must only be sent while the contact is gone")
			}
		})
	}
}

func TestContactRemovalRequiresConfirmedAbsence(t *testing.T) {
	remote := &userpb.UserId{OpaqueId: "marie@work", Idp: "Peer.example:8443"}
	repo := &fakeRepo{deleteRes: remote}
	sent := &recordingNotifier{}
	svc := &service{conf: &config{ProviderDomain: "local.example"}, repo: repo, notifier: sent}
	req := &invitepb.DeleteAcceptedUserRequest{RemoteUserId: &userpb.UserId{OpaqueId: remote.OpaqueId}}
	res, err := svc.DeleteAcceptedUser(ctxWithUser(testCtxUser), req)
	if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK || sent.last == nil {
		t.Fatalf("delete: %v, %v", res, err)
	}
	current := sent.last.StillCurrent
	repo.findRes = []*userpb.User{
		{Id: &userpb.UserId{OpaqueId: "Marie@work", Idp: remote.Idp}},
		{Id: &userpb.UserId{OpaqueId: remote.OpaqueId, Idp: "peer.example:443"}},
	}
	for _, readErr := range []error{errors.New("read failed"), errtypes.Blocked("blocked")} {
		repo.findErr = readErr
		if current(t.Context()) {
			t.Errorf("allowed delivery after %v", readErr)
		}
	}
	repo.findErr = nil
	if !current(t.Context()) {
		t.Error("different opaque ID or port prevented delivery")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if current(ctx) {
		t.Error("allowed delivery after cancellation")
	}
	repo.findRes = append(repo.findRes, &userpb.User{Id: &userpb.UserId{OpaqueId: remote.OpaqueId, Idp: "peer.example:8443"}})
	if current(t.Context()) {
		t.Error("allowed delivery after reacceptance with different host case")
	}
}

type logLines chan string

func (l logLines) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}

// Nobody answers at the private peer, so a permitted notification fails too, but
// for another reason than the address policy.
func TestAllowedFederationCIDRs(t *testing.T) {
	key := testSigningKeyFile(t)
	einstein, marie := &userpb.UserId{OpaqueId: "einstein"}, &userpb.UserId{OpaqueId: "marie", Idp: "10.50.1.1:9"}
	for _, tc := range []struct {
		name    string
		cidrs   []any
		refused bool
	}{
		{"public only by default", nil, true},
		{"range of the peer", []any{"10.50.0.0/16"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := New(t.Context(), map[string]any{
				"driver": "memory", "gatewaysvc": "127.0.0.1:9142", "provider_domain": "local.example",
				"ocm_timeout": 1, "signing_key": key, "allowed_federation_cidrs": tc.cidrs,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			s := svc.(*service)
			if err := s.repo.AddRemoteUser(t.Context(), einstein, &userpb.User{Id: marie}); err != nil {
				t.Fatal(err)
			}
			lines := make(logLines, 16)
			logger := zerolog.New(lines)
			ctx := appctx.ContextSetUser(appctx.WithLogger(t.Context(), &logger), &userpb.User{Id: einstein})
			if _, err := s.DeleteAcceptedUser(ctx, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: marie}); err != nil {
				t.Fatal(err)
			}
			for line := range lines {
				if !strings.Contains(line, "error sending OCM notification") {
					continue
				}
				if refused := strings.Contains(line, "refusing to connect to non-public address"); refused != tc.refused {
					t.Fatalf("refused %v, want %v: %s", refused, tc.refused, line)
				}
				return
			}
		})
	}
}

func testSigningKeyFile(t *testing.T) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return key
}
