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

package ocmshareprovider

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	providerpb "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/cs3org/reva/v3/pkg/ocm/share/repository/json"
	"github.com/cs3org/reva/v3/pkg/permissions"
	sqlrepo "github.com/cs3org/reva/v3/pkg/share/manager/sql"
	"github.com/rs/zerolog"
	"google.golang.org/genproto/protobuf/field_mask"
)

type sentNotification struct {
	peer string
	n    *ocmd.OutgoingNotification
}

// recordingNotifier keeps the notifications instead of sending them.
type recordingNotifier struct {
	sent []sentNotification
	err  error
}

func (r *recordingNotifier) NewNotification(_ context.Context, peer string, n *ocmd.OutgoingNotification) error {
	r.sent = append(r.sent, sentNotification{peer, n})
	return r.err
}

func (r *recordingNotifier) Close() error { return nil }

// take returns the notifications since the last call as "<peer> <JSON>".
func (r *recordingNotifier) take() []string {
	var out []string
	for _, s := range r.sent {
		body, _ := json.Marshal(s.n)
		out = append(out, s.peer+" "+string(body))
	}
	r.sent = nil
	return out
}

var (
	einstein = &userpb.User{Id: &userpb.UserId{OpaqueId: "einstein", Idp: "sender.example", Type: userpb.UserType_USER_TYPE_PRIMARY}}
	marie    = &userpb.UserId{OpaqueId: "marie", Idp: "peer.example", Type: userpb.UserType_USER_TYPE_FEDERATED}
)

func forEachRepo(t *testing.T, fn func(t *testing.T, s *service, sent *recordingNotifier, ctx context.Context)) {
	ctx := appctx.ContextSetUser(t.Context(), einstein)
	for name, open := range map[string]func(string) (share.Repository, error){
		"json": func(dir string) (share.Repository, error) {
			return jsonrepo.New(ctx, map[string]any{"file": filepath.Join(dir, "ocm.json")})
		},
		"sql": func(dir string) (share.Repository, error) {
			return sqlrepo.NewOCMShareManager(ctx, map[string]any{"db_engine": "sqlite", "db_name": filepath.Join(dir, "ocm.sqlite")})
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, err := open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			sent := &recordingNotifier{}
			fn(t, &service{conf: &config{ProviderDomain: "sender.example"}, repo: repo, notifier: sent}, sent, ctx)
		})
	}
}

func storeOutgoing(t *testing.T, s *service, ctx context.Context) *ocm.Share {
	t.Helper()
	id, err := s.repo.GenerateID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.repo.StoreShare(ctx, &ocm.Share{
		Id: id, Name: "notes", Token: "token-" + id.OpaqueId, Owner: einstein.Id, Creator: einstein.Id,
		ResourceId: &providerpb.ResourceId{StorageId: "eos", OpaqueId: "7"},
		Grantee:    &providerpb.Grantee{Type: providerpb.GranteeType_GRANTEE_TYPE_USER, Id: &providerpb.Grantee_UserId{UserId: marie}},
		ShareType:  ocm.ShareType_SHARE_TYPE_USER, Ctime: &typespb.Timestamp{Seconds: 1}, Mtime: &typespb.Timestamp{Seconds: 1},
		AccessMethods:      []*ocm.AccessMethod{share.NewWebDavAccessMethod(viewerPerm(), nil, nil), webappMethod()},
		SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER,
	})
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func byID(id *ocm.ShareId) *ocm.ShareReference {
	return &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: id}}
}

func rights(p *providerpb.ResourcePermissions) *ocm.UpdateOCMShareRequest_UpdateField {
	return &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: share.NewWebDavAccessMethod(p, nil, nil)}}
}

func wantNotifications(t *testing.T, step string, sent *recordingNotifier, want ...string) {
	t.Helper()
	if got := sent.take(); !slices.Equal(got, want) {
		t.Fatalf("%s: sent\n%v\nwant\n%v", step, got, want)
	}
}

func outgoingNotification(typ, id, extra string) string {
	return `peer.example {"notificationType":"` + typ + `","senderDomain":"sender.example","resourceType":"folder","shareType":"user","notification":{"file":{"providerId":"` + id + `"` + extra + `}}}`
}

func TestOutgoingShareNotifications(t *testing.T) {
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	expiration := &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{Expiration: &typespb.Timestamp{Seconds: 4102444800}}}
	forEachRepo(t, func(t *testing.T, s *service, sent *recordingNotifier, ctx context.Context) {
		stored := storeOutgoing(t, s, ctx)
		id := stored.Id.OpaqueId
		update := func(step string, field *ocm.UpdateOCMShareRequest_UpdateField, want ...string) {
			t.Helper()
			res, err := s.UpdateOCMShare(ctx, &ocm.UpdateOCMShareRequest{Ref: byID(stored.Id), Field: []*ocm.UpdateOCMShareRequest_UpdateField{field}})
			if err != nil || res.Status.Code != rpc.Code_CODE_OK {
				t.Fatalf("%s: %v %v", step, res, err)
			}
			wantNotifications(t, step, sent, want...)
		}
		update("new rights", rights(editor), outgoingNotification("SHARE_CHANGE_PERMISSION", id, `,"permissions":["read","write"]`))
		update("same rights", rights(editor))
		update("webapp rights only", &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: share.NewWebappAccessMethod(editor, nil)}})
		update("expiration only", expiration)
		update("less rights", rights(viewerPerm()), outgoingNotification("SHARE_CHANGE_PERMISSION", id, `,"permissions":["read"]`))
		update("no rights to name", rights(&providerpb.ResourcePermissions{}))

		// A notification that cannot be sent does not undo the removal.
		sent.err = errors.New("shutting down")
		for _, tc := range []struct {
			step string
			code rpc.Code
			want []string
		}{
			{"remove", rpc.Code_CODE_OK, []string{outgoingNotification("SHARE_UNSHARED", id, "")}},
			{"remove again", rpc.Code_CODE_NOT_FOUND, nil},
		} {
			res, err := s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: byID(stored.Id)})
			if err != nil || res.Status.Code != tc.code {
				t.Fatalf("%s: %v %v", tc.step, res, err)
			}
			wantNotifications(t, tc.step, sent, tc.want...)
		}
	})
}

func TestReceivedShareNotifications(t *testing.T) {
	webdav := share.NewWebDAVProtocol("https://peer.example/dav", "secret", &ocm.SharePermissions{Permissions: viewerPerm()}, nil, nil)
	embeddedContent := &ocm.Protocol{Term: &ocm.Protocol_EmbeddedOptions{EmbeddedOptions: &ocm.EmbeddedProtocol{Payload: `{"a":1}`}}}
	forEachRepo(t, func(t *testing.T, s *service, sent *recordingNotifier, ctx context.Context) {
		for _, tc := range []struct {
			name     string
			protocol *ocm.Protocol
			state    ocm.ShareState
			want     []string
		}{
			{"accept", webdav, ocm.ShareState_SHARE_STATE_ACCEPTED, []string{`peer.example {"notificationType":"SHARE_ACCEPTED","senderDomain":"sender.example","resourceType":"file","shareType":"user","notification":{"file":{"providerId":"remote-42"}}}`}},
			{"decline", webdav, ocm.ShareState_SHARE_STATE_REJECTED, []string{`peer.example {"notificationType":"SHARE_DECLINED","senderDomain":"sender.example","resourceType":"file","shareType":"user","notification":{"file":{"providerId":"remote-42"}}}`}},
			{"back to pending", webdav, ocm.ShareState_SHARE_STATE_PENDING, nil},
			{"accept embedded", embeddedContent, ocm.ShareState_SHARE_STATE_ACCEPTED, nil},
			{"decline embedded", embeddedContent, ocm.ShareState_SHARE_STATE_REJECTED, nil},
		} {
			received, err := s.repo.StoreReceivedShare(ctx, &ocm.ReceivedShare{
				RemoteShareId: "remote-42", Name: "notes", Creator: marie, Owner: &userpb.UserId{OpaqueId: "owner", Idp: "elsewhere.example", Type: userpb.UserType_USER_TYPE_FEDERATED},
				Grantee:   &providerpb.Grantee{Type: providerpb.GranteeType_GRANTEE_TYPE_USER, Id: &providerpb.Grantee_UserId{UserId: einstein.Id}},
				ShareType: ocm.ShareType_SHARE_TYPE_USER, SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
				Ctime: &typespb.Timestamp{Seconds: 1}, Mtime: &typespb.Timestamp{Seconds: 1},
				State: ocm.ShareState_SHARE_STATE_PENDING, Protocols: []*ocm.Protocol{tc.protocol},
			})
			if err != nil {
				t.Fatal(err)
			}
			var stillCurrent func(context.Context) bool
			// The second identical request changes nothing.
			for i, want := range [][]string{tc.want, nil} {
				res, err := s.UpdateReceivedOCMShare(ctx, &ocm.UpdateReceivedOCMShareRequest{
					Share: &ocm.ReceivedShare{Id: received.Id, State: tc.state}, UpdateMask: &field_mask.FieldMask{Paths: []string{"state"}},
				})
				if err != nil || res.Status.Code != rpc.Code_CODE_OK {
					t.Fatalf("%s: %v %v", tc.name, res, err)
				}
				if i == 0 && len(sent.sent) == 1 {
					stillCurrent = sent.sent[0].n.StillCurrent
				}
				wantNotifications(t, tc.name, sent, want...)
			}
			if stillCurrent == nil {
				continue
			}
			before := stillCurrent(ctx)
			if _, err := s.repo.UpdateReceivedShare(ctx, einstein, &ocm.ReceivedShare{Id: received.Id, State: ocm.ShareState_SHARE_STATE_PENDING}, &field_mask.FieldMask{Paths: []string{"state"}}); err != nil {
				t.Fatal(err)
			}
			if after := stillCurrent(ctx); !before || after {
				t.Fatalf("%s: still current %v, after another change %v, want true false", tc.name, before, after)
			}
		}
	})
}

// A slow notification must not overwrite a newer change at the peer.
func TestStaleRightsNotificationIsDropped(t *testing.T) {
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	forEachRepo(t, func(t *testing.T, s *service, sent *recordingNotifier, ctx context.Context) {
		stored := storeOutgoing(t, s, ctx)
		for _, p := range []*providerpb.ResourcePermissions{editor, viewerPerm()} {
			if _, err := s.UpdateOCMShare(ctx, &ocm.UpdateOCMShareRequest{Ref: byID(stored.Id), Field: []*ocm.UpdateOCMShareRequest_UpdateField{rights(p)}}); err != nil {
				t.Fatal(err)
			}
		}
		if len(sent.sent) != 2 {
			t.Fatalf("%d notifications, want 2", len(sent.sent))
		}
		if first, second := sent.sent[0].n.StillCurrent(ctx), sent.sent[1].n.StillCurrent(ctx); first || !second {
			t.Fatalf("still current: %v %v, want false true", first, second)
		}

		// A removed share is nothing to warn about.
		if _, err := s.repo.DeleteShare(ctx, einstein, byID(stored.Id)); err != nil {
			t.Fatal(err)
		}
		var logs strings.Builder
		logger := zerolog.New(&logs)
		if sent.sent[1].n.StillCurrent(appctx.WithLogger(ctx, &logger)) || logs.Len() != 0 {
			t.Fatalf("notification about a removed share: logged %q, want it dropped silently", logs.String())
		}
	})
}

func TestWirePermissions(t *testing.T) {
	for want, role := range map[string]*permissions.Role{
		"read":          permissions.NewViewerRole(),
		"read,write":    permissions.NewEditorRole(),
		"read,update":   permissions.NewFileEditorRole(),
		"create,update": permissions.NewUploaderRole(),
	} {
		methods := []*ocm.AccessMethod{share.NewWebDavAccessMethod(role.CS3ResourcePermissions(), nil, nil)}
		if got := strings.Join(wirePermissions(&ocm.Share{AccessMethods: methods}), ","); got != want {
			t.Errorf("%s: %q, want %q", role.Name, got, want)
		}
	}
}

// logLines passes on what a logger writes.
type logLines chan string

func (l logLines) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}

func TestAllowedFederationCIDRs(t *testing.T) {
	conf := map[string]any{
		"drivers":         map[string]any{"json": map[string]any{"file": filepath.Join(t.TempDir(), "ocm.json")}},
		"embedded_driver": testDriverName,
		"gatewaysvc":      "127.0.0.1:9142",
		"provider_domain": "sender.example",
		"webdav_endpoint": testWebDAVRoot,
		"client_timeout":  1,
		"signing_key":     writeKeyFile(t),
	}
	svc, err := New(t.Context(), conf)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	lines := make(logLines, 16)
	logger := zerolog.New(lines)
	svc.(*service).notifyUnshared(appctx.WithLogger(t.Context(), &logger), &ocm.Share{
		Id:                 &ocm.ShareId{OpaqueId: "42"},
		Grantee:            &providerpb.Grantee{Id: &providerpb.Grantee_UserId{UserId: &userpb.UserId{OpaqueId: "marie", Idp: "10.50.1.1:9"}}},
		SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
	})
	for line := range lines {
		if strings.Contains(line, "error sending OCM notification") {
			if !strings.Contains(line, "refusing to connect to non-public address") {
				t.Fatalf("private address not refused: %s", line)
			}
			break
		}
	}

	conf["allowed_federation_cidrs"] = []any{"10.50.0.0/16", "8.8.8.0/24"}
	if _, err := New(t.Context(), conf); err == nil || !strings.Contains(err.Error(), "invalid allowed_federation_cidrs") {
		t.Fatalf("public range: %v", err)
	}
}
