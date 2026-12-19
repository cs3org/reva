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

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmincoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/cs3org/reva/v3/pkg/ocm/share/repository/json"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"google.golang.org/protobuf/proto"
)

// Create has no sender domain. The grant origin comes from Sender, and
// the standard Update and Delete select the grant by that origin.
func TestCreateStoresCanonicalSenderAndKeepsOwner(t *testing.T) {
	ctx, repo, _ := newIncomingSQLite(t)
	s := &service{repo: repo}
	marie := &userpb.UserId{OpaqueId: "marie", Idp: "local.example"}
	owner := &userpb.UserId{OpaqueId: "Owner@Other ", Idp: "Owner.Example.net"}
	ids := make(map[string]string)
	create := func(host, origin string) {
		t.Helper()
		sender := &userpb.UserId{OpaqueId: "opaque@kept ", Idp: host, Type: userpb.UserType_USER_TYPE_FEDERATED, TenantId: "source"}
		req := &ocmincoming.CreateOCMIncomingShareRequest{
			Name: "doc.txt", ResourceId: "42", Owner: owner, Sender: sender, ShareWith: marie,
			SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
			RecipientType:      ocm.RecipientType_RECIPIENT_TYPE_USER,
			Protocols: []*ocm.Protocol{share.NewWebDAVProtocol("https://a.example.org/dav/42", "secret-"+sender.GetIdp(),
				&ocm.SharePermissions{Permissions: permissions.NewViewerRole().CS3ResourcePermissions()}, nil, nil)},
		}
		ids[origin] = checkCreate(t, s, req, origin, nil)
	}
	create("A.Example.org:8443", "a.example.org:8443")
	// The same provider ID at another port or host is a different grant.
	create("a.example.org", "a.example.org")
	create("b.example.org:8443", "b.example.org:8443")

	byOrigin := func() map[string]*ocm.ReceivedShare {
		t.Helper()
		list, err := repo.ListReceivedShares(ctx, &userpb.User{Id: marie}, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]*ocm.ReceivedShare{}
		for _, rs := range list {
			origin := rs.GetCreator().GetIdp()
			if got[origin] != nil || ids[origin] == "" || rs.GetId().GetOpaqueId() != ids[origin] {
				t.Fatalf("unexpected grant for %q with ID %q", origin, rs.GetId().GetOpaqueId())
			}
			got[origin] = rs
		}
		return got
	}
	before := byOrigin()
	if len(before) != 3 {
		t.Fatalf("stored origins: %v", before)
	}
	for origin, rs := range before {
		checkStoredGrant(t, rs, origin, owner, marie)
	}

	machine, err := scope.AddMachineScope(nil)
	if err != nil {
		t.Fatal(err)
	}
	mctx := appctx.ContextSetScopes(ctx, machine)
	write, err := share.ParseWebDAVPermissionsForResource(ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE, []string{"read", "write"})
	if err != nil {
		t.Fatal(err)
	}
	unchanged := func(stage string) {
		t.Helper()
		now := byOrigin()
		if len(now) != len(before) {
			t.Fatalf("%s: %d grants, want %d", stage, len(now), len(before))
		}
		for origin, rs := range before {
			if !proto.Equal(now[origin], rs) {
				t.Fatalf("%s changed %s", stage, origin)
			}
		}
	}
	// The owner host is not the grant origin, so the same ID there selects
	// nothing. An absent grant gives an unchanged OK receipt.
	ownerUpdate, err := s.UpdateOCMIncomingShare(mctx, &ocmincoming.UpdateOCMIncomingShareRequest{
		NotificationType: ocmincoming.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION,
		SenderDomain:     "owner.example.net", ProviderId: "42",
		SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
		Permissions:        write.GetPermissions(),
	})
	if err != nil || ownerUpdate.GetStatus() == nil || ownerUpdate.GetStatus().GetCode() != rpc.Code_CODE_OK {
		t.Fatalf("owner-host update: %v %v", ownerUpdate, err)
	}
	unchanged("owner-host update")
	ownerDelete, err := s.DeleteOCMIncomingShare(mctx, &ocmincoming.DeleteOCMIncomingShareRequest{
		SenderDomain: "owner.example.net", ProviderId: "42",
		SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
	})
	if err != nil || ownerDelete.GetStatus() == nil || ownerDelete.GetStatus().GetCode() != rpc.Code_CODE_OK {
		t.Fatalf("owner-host delete: %v %v", ownerDelete, err)
	}
	unchanged("owner-host delete")

	update, err := s.UpdateOCMIncomingShare(mctx, &ocmincoming.UpdateOCMIncomingShareRequest{
		NotificationType: ocmincoming.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION,
		SenderDomain:     "a.example.org:8443", ProviderId: "42",
		SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
		Permissions:        proto.CloneOf(write.GetPermissions()),
	})
	if err != nil || update.GetStatus() == nil || update.GetStatus().GetCode() != rpc.Code_CODE_OK {
		t.Fatalf("update: %v %v", update, err)
	}
	updated := byOrigin()
	changed := updated["a.example.org:8443"]
	if len(updated) != len(before) {
		t.Fatalf("after update: %d grants, want %d", len(updated), len(before))
	}
	checkFileRights(t, changed, write.GetPermissions())
	original := before["a.example.org:8443"].GetProtocols()[0].GetWebdavOptions()
	if changed.GetProtocols()[0].GetWebdavOptions().GetSharedSecret() != original.GetSharedSecret() {
		t.Fatal("update changed the grant secret")
	}
	for _, other := range []string{"a.example.org", "b.example.org:8443"} {
		if !proto.Equal(updated[other], before[other]) {
			t.Fatalf("update changed %s", other)
		}
	}

	del, err := s.DeleteOCMIncomingShare(mctx, &ocmincoming.DeleteOCMIncomingShareRequest{
		SenderDomain: "a.example.org:8443", ProviderId: "42",
		SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
	})
	if err != nil || del.GetStatus() == nil || del.GetStatus().GetCode() != rpc.Code_CODE_OK {
		t.Fatalf("delete: %v %v", del, err)
	}
	after := byOrigin()
	if _, ok := after["a.example.org:8443"]; ok || len(after) != 2 {
		t.Fatalf("after delete: %v", after)
	}
	for _, other := range []string{"a.example.org", "b.example.org:8443"} {
		if !proto.Equal(after[other], before[other]) {
			t.Fatalf("delete changed %s", other)
		}
	}
}

// Capture the original pointers before either storage path can normalize the share.
type capturingRepo struct {
	share.Repository
	calls             int
	stored            *ocm.ReceivedShare
	creator, resolved *userpb.UserId
}

func (r *capturingRepo) StoreReceivedShare(ctx context.Context, rs *ocm.ReceivedShare) (*ocm.ReceivedShare, error) {
	r.calls++
	r.creator, r.stored = rs.GetCreator(), proto.CloneOf(rs)
	return r.Repository.StoreReceivedShare(ctx, rs)
}

func (r *capturingRepo) StoreReceivedShareForResolvedRecipient(ctx context.Context, rs *ocm.ReceivedShare, id *userpb.UserId) (*ocm.ReceivedShare, error) {
	r.calls++
	r.creator, r.stored, r.resolved = rs.GetCreator(), proto.CloneOf(rs), id
	return r.Repository.(resolvedRecipientStore).StoreReceivedShareForResolvedRecipient(ctx, rs, id)
}

func checkCreate(t *testing.T, s *service, req *ocmincoming.CreateOCMIncomingShareRequest, origin string, verified *userpb.UserId) string {
	t.Helper()
	capture := &capturingRepo{Repository: s.repo}
	creator := &service{repo: capture, conf: s.conf}
	before := proto.CloneOf(req)
	res, err := creator.CreateOCMIncomingShare(t.Context(), req)
	if err != nil || res.GetStatus() == nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK || res.GetId() == "" {
		t.Fatalf("create from %s: %v %v", origin, res, err)
	}
	if !proto.Equal(req, before) {
		t.Fatal("create changed the caller request")
	}
	if capture.calls != 1 || capture.resolved != verified {
		t.Fatalf("store calls %d, resolved recipient %p, want %p", capture.calls, capture.resolved, verified)
	}
	want := proto.CloneOf(before.GetSender())
	want.Idp = origin
	arg := capture.stored
	if capture.creator == req.GetSender() || !proto.Equal(arg.GetCreator(), want) {
		t.Fatalf("expected a canonical copy of the sender, got %v", arg.GetCreator())
	}
	if !proto.Equal(arg.GetOwner(), before.GetOwner()) || !proto.Equal(arg.GetGrantee().GetUserId(), before.GetShareWith()) ||
		arg.GetRemoteShareId() != before.GetResourceId() {
		t.Fatalf("store argument owner %v, remote ID %q, grantee %v", arg.GetOwner(), arg.GetRemoteShareId(), arg.GetGrantee())
	}
	checkFileRights(t, arg, before.GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions())
	return res.GetId()
}

func checkFileRights(t *testing.T, rs *ocm.ReceivedShare, want *provider.ResourcePermissions) {
	t.Helper()
	if len(rs.GetProtocols()) != 1 || rs.GetProtocols()[0].GetWebdavOptions() == nil {
		t.Fatalf("expected one WebDAV protocol on %q", rs.GetRemoteShareId())
	}
	got := rs.GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions()
	if want == nil || !proto.Equal(got, want) {
		t.Fatalf("WebDAV rights %v, want %v", got, want)
	}
}

func checkStoredGrant(t *testing.T, rs *ocm.ReceivedShare, origin string, owner, recipient *userpb.UserId) {
	t.Helper()
	if rs.GetRemoteShareId() != "42" || rs.GetCreator().GetOpaqueId() != "opaque@kept " || rs.GetCreator().GetIdp() != origin {
		t.Fatalf("grant %q from %v, want sender at %s", rs.GetRemoteShareId(), rs.GetCreator(), origin)
	}
	if o := rs.GetOwner(); o.GetOpaqueId() != owner.GetOpaqueId() || o.GetIdp() != owner.GetIdp() {
		t.Fatalf("owner %v, want %v", o, owner)
	}
	if !proto.Equal(rs.GetGrantee().GetUserId(), recipient) {
		t.Fatalf("grantee %v, want %v", rs.GetGrantee().GetUserId(), recipient)
	}
	checkFileRights(t, rs, permissions.NewViewerRole().CS3ResourcePermissions())
}

// The JSON repository stores the creator as given, so the service must
// store the canonical sender there too.
func TestCreateStoresCanonicalSenderInJSON(t *testing.T) {
	ctx := context.Background()
	repo, err := jsonrepo.New(ctx, map[string]any{"file": filepath.Join(t.TempDir(), "ocm.json")})
	if err != nil {
		t.Fatal(err)
	}
	s := &service{repo: repo}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	marie := &userpb.UserId{OpaqueId: "marie", Idp: "local.example"}
	owner := &userpb.UserId{OpaqueId: "Owner@Other ", Idp: "Owner.Example.net"}
	req := &ocmincoming.CreateOCMIncomingShareRequest{
		Name: "doc.txt", ResourceId: "42", Owner: owner, ShareWith: marie,
		Sender:             &userpb.UserId{OpaqueId: "opaque@kept ", Idp: "A.Example.org:8443"},
		SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
		RecipientType:      ocm.RecipientType_RECIPIENT_TYPE_USER,
		Protocols: []*ocm.Protocol{share.NewWebDAVProtocol("https://a.example.org/dav/42", "fixture",
			&ocm.SharePermissions{Permissions: permissions.NewViewerRole().CS3ResourcePermissions()}, nil, nil)},
	}
	id := checkCreate(t, s, req, "a.example.org:8443", nil)
	list, err := repo.ListReceivedShares(ctx, &userpb.User{Id: marie}, nil)
	if err != nil || len(list) != 1 || list[0].GetId().GetOpaqueId() != id {
		t.Fatalf("list: %v %v", list, err)
	}
	checkStoredGrant(t, list[0], "a.example.org:8443", owner, marie)
	if !proto.Equal(list[0].GetOwner(), owner) {
		t.Fatalf("owner %v, want %v", list[0].GetOwner(), owner)
	}
}
