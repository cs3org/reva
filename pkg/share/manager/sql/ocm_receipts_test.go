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

package sql

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/google/uuid"
	"google.golang.org/genproto/protobuf/field_mask"
)

// openRepos returns a function that opens another manager of the same database,
// as each OCM service has its own.
func openRepos(t *testing.T) func() share.Repository {
	conf := map[string]any{"db_engine": "sqlite", "db_name": filepath.Join(t.TempDir(), "ocm.sqlite")}
	return func() share.Repository {
		repo, err := NewOCMShareManager(context.Background(), conf)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if pool, err := repo.(*mgr).db.DB(); err == nil {
				_ = pool.Close()
			}
		})
		return repo
	}
}

var remoteGrantee = &provider.Grantee{
	Type: provider.GranteeType_GRANTEE_TYPE_USER,
	Id: &provider.Grantee_UserId{UserId: &userpb.UserId{
		OpaqueId: "marie", Idp: "peer.example.org", Type: userpb.UserType_USER_TYPE_FEDERATED,
	}},
}

func shareRef(id *ocm.ShareId) *ocm.ShareReference {
	return &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: id}}
}

func setRights(role string) *ocm.UpdateOCMShareRequest_UpdateField {
	return &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: getOcmAccessMethods(role)[0]}}
}

func TestDeleteShareReceipt(t *testing.T) {
	repo := openRepos(t)()
	ctx := getUserContext("123456")
	user := appctx.ContextMustGetUser(ctx)
	stranger := appctx.ContextMustGetUser(getUserContext("654321"))
	for _, byKey := range []bool{false, true} {
		s, err := storeOcmShareWithID(repo, ctx, getOcmShare(getOcmAccessMethods("viewer"), remoteGrantee, user.Id, getResourceId(), uuid.NewString()))
		if err != nil {
			t.Fatal(err)
		}
		ref := shareRef(s.Id)
		if byKey {
			ref = &ocm.ShareReference{Spec: &ocm.ShareReference_Key{Key: &ocm.ShareKey{Owner: s.Owner, ResourceId: s.ResourceId, Grantee: s.Grantee}}}
		}
		if _, err := repo.DeleteShare(ctx, stranger, ref); !errors.Is(err, share.ErrShareNotFound) {
			t.Fatalf("another user: %v", err)
		}
		removed, err := repo.DeleteShare(ctx, user, ref)
		if err != nil || len(removed) != 1 {
			t.Fatalf("removed %v, error %v", removed, err)
		}
		if got := removed[0]; got.Id.OpaqueId != s.Id.OpaqueId || got.SharedResourceType != ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE ||
			got.Grantee.GetUserId().GetIdp() != "peer.example.org" {
			t.Fatalf("receipt %+v", got)
		}
		if _, err := repo.DeleteShare(ctx, user, ref); !errors.Is(err, share.ErrShareNotFound) {
			t.Fatalf("second removal: %v", err)
		}
	}
}

func storeReceived(t *testing.T, repo share.Repository, ctx context.Context) *ocm.ReceivedShare {
	t.Helper()
	user := appctx.ContextMustGetUser(ctx)
	received := getOCMReceivedShare(user, getUserOcmShareGrantee(user.Id.OpaqueId), "file", "viewer", uuid.NewString())
	received.State = ocm.ShareState_SHARE_STATE_PENDING
	received.SharedResourceType = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE
	stored, err := repo.StoreReceivedShare(ctx, received)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// The recipient may read an outgoing share but not change it.
func TestUpdateByAnotherUser(t *testing.T) {
	repo := openRepos(t)()
	ctx := getUserContext("123456")
	s, err := storeOcmShareWithID(repo, ctx, getOcmShare(getOcmAccessMethods("viewer"), remoteGrantee, appctx.ContextMustGetUser(ctx).Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Fatal(err)
	}
	received := storeReceived(t, repo, ctx)
	other := &userpb.User{Id: remoteGrantee.GetUserId()}
	if _, err := repo.UpdateShare(ctx, other, shareRef(s.Id), setRights("editor")); !errors.Is(err, share.ErrShareNotFound) {
		t.Errorf("outgoing share: %v", err)
	}
	if _, err := repo.UpdateReceivedShare(ctx, other, received, &field_mask.FieldMask{Paths: []string{"state"}}); !errors.Is(err, share.ErrShareNotFound) {
		t.Errorf("received share: %v", err)
	}
}

// Two simultaneous calls must not both report the same change, else the peer
// gets two notifications.
func TestConcurrentChangeHasOneReceipt(t *testing.T) {
	open := openRepos(t)
	repos := []share.Repository{open(), open()}
	ctx := getUserContext("123456")
	user := appctx.ContextMustGetUser(ctx)
	both := func(change func(share.Repository) (bool, error)) {
		t.Helper()
		var wg sync.WaitGroup
		var changed [2]bool
		var errs [2]error
		for i, repo := range repos {
			wg.Go(func() { changed[i], errs[i] = change(repo) })
		}
		wg.Wait()
		if err := errors.Join(errs[:]...); err != nil {
			t.Fatal(err)
		}
		if changed[0] == changed[1] {
			t.Fatalf("changes reported: %v, want one", changed)
		}
	}
	for range 20 {
		received := storeReceived(t, repos[0], ctx)
		both(func(repo share.Repository) (bool, error) {
			update, err := repo.UpdateReceivedShare(ctx, user, &ocm.ReceivedShare{Id: received.Id, State: ocm.ShareState_SHARE_STATE_ACCEPTED}, &field_mask.FieldMask{Paths: []string{"state"}})
			return err == nil && update.Before.State != update.After.State, err
		})
		s, err := storeOcmShareWithID(repos[0], ctx, getOcmShare(getOcmAccessMethods("viewer"), remoteGrantee, user.Id, getResourceId(), uuid.NewString()))
		if err != nil {
			t.Fatal(err)
		}
		both(func(repo share.Repository) (bool, error) {
			update, err := repo.UpdateShare(ctx, user, shareRef(s.Id), setRights("editor"))
			return err == nil && update.PermissionsChanged, err
		})
		both(func(repo share.Repository) (bool, error) {
			removed, err := repo.DeleteShare(ctx, user, shareRef(s.Id))
			if errors.Is(err, share.ErrShareNotFound) {
				err = nil
			}
			return len(removed) == 1, err
		})
	}
}
