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
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	providerpb "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/cs3org/reva/v3/pkg/ocm/share/repository/json"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"google.golang.org/protobuf/proto"
)

// widenedRepo stores Editor whatever a WebDAV update asks, like a repository
// that cannot hold the exact set.
type widenedRepo struct{ share.Repository }

func (r widenedRepo) UpdateShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference, f ...*ocm.UpdateOCMShareRequest_UpdateField) (*share.ShareUpdate, error) {
	return r.Repository.UpdateShare(ctx, user, ref, &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
		AccessMethods: share.NewWebDavAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil, nil),
	}})
}

func webdavUpdate(ref *ocm.ShareReference, p *providerpb.ResourcePermissions) *ocm.UpdateOCMShareRequest {
	return &ocm.UpdateOCMShareRequest{Ref: ref, Field: []*ocm.UpdateOCMShareRequest_UpdateField{{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: share.NewWebDavAccessMethod(p, nil, nil)},
	}}}
}

func TestPermissionNoticeSendsExactFolderRights(t *testing.T) {
	e := newEmitEnv(t)
	sh := e.outgoingOfType(t, ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER)
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: sh.Id}}
	requested, err := share.ParseWebDAVPermissions([]string{"read", "create", "update"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.UpdateOCMShare(e.owner, webdavUpdate(ref, requested.GetPermissions()))
	if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK {
		t.Fatalf("update: %v %v", res, err)
	}
	stored, err := e.repo.GetShare(e.owner, appctx.ContextMustGetUser(e.owner), ref)
	if err != nil || stored.GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetDelete() {
		t.Fatalf("the owner holds more than was asked: %v %v", stored, err)
	}
	notices := requireNotices(t, e.peer, ocmd.NotificationShareChangePermission)
	value, _ := fileOf(notices[0])["permissions"].([]any)
	if len(value) != 3 || value[0] != "read" || value[1] != "create" || value[2] != "update" {
		t.Fatalf("notice permissions %v, want read, create, update", value)
	}
}

// A folder grant that creates without overwriting has no wire form. It is
// refused before the peer hears of it, with either repository.
func TestFolderRightsMustPairCreateAndUpdate(t *testing.T) {
	readUpdate := proto.Clone(permissions.NewViewerRole().CS3ResourcePermissions()).(*providerpb.ResourcePermissions)
	readUpdate.InitiateFileUpload = true

	e := newEmitEnv(t)

	// Sets the stores cannot keep as asked: the peer must not get a post and nothing may be stored.
	viewerGrant := proto.Clone(permissions.NewViewerRole().CS3ResourcePermissions()).(*providerpb.ResourcePermissions)
	viewerGrant.AddGrant = true
	editorWithShare := proto.Clone(permissions.NewEditorRole().CS3ResourcePermissions()).(*providerpb.ResourcePermissions)
	editorWithShare.AddGrant = true
	viewerMove := proto.Clone(permissions.NewViewerRole().CS3ResourcePermissions()).(*providerpb.ResourcePermissions)
	viewerMove.Move = true
	for name, refused := range map[string]*providerpb.ResourcePermissions{
		"create without update": readUpdate, "viewer with share right": viewerGrant,
		"editor with share right": editorWithShare, "viewer with move": viewerMove,
	} {
		t.Run("create "+name, func(t *testing.T) {
			peer := &remotePeer{disco: capableDiscovery().payload()}
			srv := httptest.NewServer(http.HandlerFunc(peer.handler))
			t.Cleanup(srv.Close)
			repo := &capturingRepo{}
			svc := &service{conf: &config{ProviderDomain: "sender.example", WebDAVEndpoint: testWebDAVRoot}, repo: repo, client: ocmd.NewClient(2*time.Second, true)}
			stampGateway(&statGateway{info: &providerpb.ResourceInfo{Path: "/files/dir", Type: providerpb.ResourceType_RESOURCE_TYPE_CONTAINER, Owner: &userpb.UserId{OpaqueId: "einstein", Idp: "sender.example"}}})
			ctx := appctx.ContextSetUser(context.Background(), &userpb.User{Id: &userpb.UserId{OpaqueId: "einstein", Idp: "sender.example"}})
			res, err := svc.CreateOCMShare(ctx, &ocm.CreateOCMShareRequest{
				ResourceId: &providerpb.ResourceId{StorageId: "s", OpaqueId: "dir"},
				Grantee: &providerpb.Grantee{Type: providerpb.GranteeType_GRANTEE_TYPE_USER, Id: &providerpb.Grantee_UserId{
					UserId: &userpb.UserId{OpaqueId: "marie", Idp: "remote.example"},
				}},
				RecipientMeshProvider: &ocmprovider.ProviderInfo{Domain: "remote.example", Services: []*ocmprovider.Service{{
					Endpoint: &ocmprovider.ServiceEndpoint{Type: &ocmprovider.ServiceType{Name: "OCM"}, Path: srv.URL + "/ocm"},
				}}},
				AccessMethods: []*ocm.AccessMethod{share.NewWebDavAccessMethod(refused, nil, nil)},
			})
			if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_INVALID_ARGUMENT {
				t.Fatalf("create: %v %v", res, err)
			}
			if posts, _ := peer.posted(); posts != 0 || repo.storeN != 0 || repo.idN != 0 {
				t.Fatalf("posts %d stores %d ids %d", posts, repo.storeN, repo.idN)
			}
		})
	}

	for name, repo := range map[string]share.Repository{"sql": e.repo, "json": openJSONRepo(t, t.TempDir()+"/ocm.json")} {
		t.Run(name, func(t *testing.T) {
			e.repo, e.svc.repo = repo, repo
			sh := e.outgoingOfType(t, ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER)
			ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: sh.Id}}
			for _, refused := range []*providerpb.ResourcePermissions{readUpdate, viewerGrant, editorWithShare, viewerMove} {
				res, err := e.svc.UpdateOCMShare(e.owner, webdavUpdate(ref, refused))
				if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_INVALID_ARGUMENT {
					t.Fatalf("update %v: %v %v", refused, res, err)
				}
			}
			kept, err := repo.GetShare(e.owner, appctx.ContextMustGetUser(e.owner), ref)
			if err != nil || !proto.Equal(kept.GetAccessMethods()[0].GetWebdavOptions().GetPermissions(), permissions.NewViewerRole().CS3ResourcePermissions()) {
				t.Fatalf("a refused update changed the share: %v %v", kept, err)
			}
			requireNotices(t, e.peer)
		})
	}
}

// The same changes give the same notices and the same stored rights with
// either repository, also when a change is saved twice and when it is undone.
func TestFolderChangesAgreeBetweenRepositories(t *testing.T) {
	e := newEmitEnv(t)
	cu, err := share.ParseWebDAVPermissions([]string{"read", "create", "update"})
	if err != nil {
		t.Fatal(err)
	}
	viewer, editor := permissions.NewViewerRole().CS3ResourcePermissions(), permissions.NewEditorRole().CS3ResourcePermissions()
	steps := []struct {
		to     *providerpb.ResourcePermissions
		notice []any
	}{
		{cu.GetPermissions(), []any{"read", "create", "update"}},
		{cu.GetPermissions(), nil},
		{editor, []any{"read", "write"}},
		{viewer, []any{"read"}},
	}
	for name, repo := range map[string]share.Repository{"sql": e.repo, "json": openJSONRepo(t, t.TempDir()+"/ocm.json")} {
		t.Run(name, func(t *testing.T) {
			e.repo, e.svc.repo = repo, repo
			sh := e.outgoingOfType(t, ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER)
			ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: sh.Id}}
			before, _ := e.peer.received()
			sent := len(before)
			for i, step := range steps {
				res, err := e.svc.UpdateOCMShare(e.owner, webdavUpdate(ref, step.to))
				if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK {
					t.Fatalf("step %d: %v %v", i, res, err)
				}
				got, _ := e.peer.received()
				if step.notice == nil {
					if len(got) != sent {
						t.Fatalf("step %d: saving the same rights again sent a notice", i)
					}
					continue
				}
				sent++
				if len(got) != sent {
					t.Fatalf("step %d: %d notices, want %d", i, len(got), sent)
				}
				if list, _ := fileOf(got[sent-1])["permissions"].([]any); !slices.Equal(list, step.notice) {
					t.Fatalf("step %d: notice %v, want %v", i, list, step.notice)
				}
				kept, err := repo.GetShare(e.owner, appctx.ContextMustGetUser(e.owner), ref)
				if err != nil {
					t.Fatal(err)
				}
				var stored []any
				for _, n := range share.WebDAVPermissionNames(kept.GetAccessMethods()[0].GetWebdavOptions().GetPermissions(), false) {
					stored = append(stored, n)
				}
				if !slices.Equal(stored, step.notice) {
					t.Fatalf("step %d: stored %v, announced %v", i, stored, step.notice)
				}
			}
		})
	}
}

// SQL and JSON must accept and refuse the same sets, so the shared rule is the
// only rule and a share does not depend on the repository behind it.
func TestRepositoriesAcceptTheSameSets(t *testing.T) {
	e := newEmitEnv(t)
	repos := map[string]share.Repository{"sql": e.repo, "json": openJSONRepo(t, t.TempDir()+"/ocm.json")}
	for _, kind := range []ocm.SharedResourceType{ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER, ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE} {
		shares := map[string]*ocm.ShareReference{}
		for name, repo := range repos {
			e.repo, e.svc.repo = repo, repo
			shares[name] = &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: e.outgoingOfType(t, kind).Id}}
		}
		for bits := 0; bits < 128; bits++ {
			p := &providerpb.ResourcePermissions{
				GetPath: true, Stat: true, ListContainer: true,
				InitiateFileDownload: bits&1 != 0, InitiateFileUpload: bits&2 != 0, CreateContainer: bits&4 != 0,
				Delete: bits&8 != 0, DeleteContainer: bits&16 != 0, Move: bits&32 != 0, AddGrant: bits&64 != 0,
			}
			var outcome []bool
			for name, repo := range repos {
				_, err := repo.UpdateShare(e.owner, appctx.ContextMustGetUser(e.owner), shares[name], webdavUpdate(shares[name], p).GetField()...)
				outcome = append(outcome, err == nil)
			}
			if outcome[0] != outcome[1] {
				t.Fatalf("%v %v: the repositories disagree: %v", kind, p, outcome)
			}
		}
	}
}

func openJSONRepo(t *testing.T, path string) share.Repository {
	t.Helper()
	repo, err := jsonrepo.New(t.Context(), map[string]any{"file": path})
	if err != nil {
		t.Fatal(err)
	}
	return repo
}
