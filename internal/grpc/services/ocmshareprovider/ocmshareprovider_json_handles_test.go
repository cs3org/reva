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
	"io"
	"sync"
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/cs3org/reva/v3/pkg/ocm/share/repository/json"
	"google.golang.org/genproto/protobuf/field_mask"
)

func openJSONRepo(t *testing.T, path string) share.Repository {
	t.Helper()
	repo, err := jsonrepo.New(t.Context(), map[string]any{"file": path})
	if err != nil {
		t.Fatal(err)
	}
	// Keep the original handle even when a test wraps the repository.
	t.Cleanup(func() {
		if err := repo.(io.Closer).Close(); err != nil {
			t.Error(err)
		}
	})
	return repo
}

// ocmincoming opens its own handle on the same JSON file. A reset through
// that handle while discovery waits must stop the queued notice.
func TestJSONSecondHandleResetDuringDiscoverySendsNothing(t *testing.T) {
	const (
		accepted = ocm.ShareState_SHARE_STATE_ACCEPTED
		pending  = ocm.ShareState_SHARE_STATE_PENDING
	)
	for _, tc := range []struct {
		name  string
		posts int
	}{
		{"reset by second handle", 0},
		{"unrelated row by second handle", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEmitEnv(t)
			rs, path := e.useJSON(t, e.received(t, "Exact-Case:handles", false))
			second := openJSONRepo(t, path)
			user := appctx.ContextMustGetUser(e.recip)
			sender := e.svc.notifier.(*syncNotifier)
			a := &ocmd.AsyncNotifier{Client: sender.c, Key: sender.key}
			t.Cleanup(func() { _ = a.Close() })
			entered, resume := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			defer unblock()
			finished := make(chan struct{}, 1)
			var proof *share.StateNotice
			e.svc.notifier = notificationFunc(func(ctx context.Context, peer string, n *ocmd.OutgoingNotification) ocmd.SendResult {
				proof = n.StateNotice
				release := proof.Release
				proof.Release = func() {
					release()
					finished <- struct{}{}
				}
				return a.NewNotification(ctx, peer, n)
			})
			pausePeerDiscovery(e.peer, entered, resume, false)

			if res := e.setState(t, rs.Id, accepted, ""); res.GetStatus().GetCode() != rpc.Code_CODE_OK {
				t.Fatalf("accept = %v", res.GetStatus())
			}
			waitNoticeStage(t, entered, "timed out waiting for peer discovery")
			if proof == nil || !proof.StillCurrent() {
				t.Fatal("proof lost currentness before the second handle wrote")
			}
			if tc.posts == 0 {
				// The issuer handle does not read the file between these writes.
				for _, state := range []ocm.ShareState{pending, accepted} {
					if _, err := second.UpdateReceivedShare(e.recip, user, &ocm.ReceivedShare{Id: rs.Id, State: state}, &field_mask.FieldMask{Paths: []string{"state"}}); err != nil {
						t.Fatal(err)
					}
					if proof.StillCurrent() {
						t.Fatalf("after the second handle set %s the proof is current", state)
					}
				}
			} else {
				other := e.received(t, "unrelated", false)
				other.Grantee.GetUserId().Idp = user.Id.Idp
				if _, err := second.StoreReceivedShare(e.recip, other); err != nil {
					t.Fatal(err)
				}
				if !proof.StillCurrent() {
					t.Fatal("an unrelated row retired the proof")
				}
			}
			unblock()
			waitNoticeStage(t, finished, "timed out waiting for worker release")
			posts, signed := e.peer.received()
			if len(posts) != tc.posts || signed != tc.posts {
				t.Fatalf("POSTs = %d, signed = %d, want %d", len(posts), signed, tc.posts)
			}
		})
	}
}
