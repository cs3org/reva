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

package json

import (
	"context"
	"sync"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"google.golang.org/genproto/protobuf/field_mask"
)

// Two simultaneous accepts must not both report the change, else the peer gets
// two notifications.
func TestConcurrentAcceptHasOneReceipt(t *testing.T) {
	repo, cleanup := setup(t)
	defer cleanup()
	ctx := context.Background()
	user := testUser()
	for range 20 {
		received, err := repo.StoreReceivedShare(ctx, &ocm.ReceivedShare{
			RemoteShareId: "42", Grantee: testFederatedGrantee(user.Id.OpaqueId, user.Id.Idp),
			Creator: &userpb.UserId{OpaqueId: "marie", Idp: "peer.example.org"},
			State:   ocm.ShareState_SHARE_STATE_PENDING, ShareType: ocm.ShareType_SHARE_TYPE_USER,
		})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var changed [2]bool
		for i := range changed {
			wg.Go(func() {
				update, err := repo.UpdateReceivedShare(ctx, user,
					&ocm.ReceivedShare{Id: received.Id, State: ocm.ShareState_SHARE_STATE_ACCEPTED},
					&field_mask.FieldMask{Paths: []string{"state"}})
				if err != nil {
					t.Error(err)
					return
				}
				changed[i] = update.Before.State != update.After.State
			})
		}
		wg.Wait()
		if changed[0] == changed[1] {
			t.Fatalf("changes reported: %v, want one", changed)
		}
	}
}
