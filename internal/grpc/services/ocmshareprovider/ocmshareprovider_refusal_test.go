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
	"errors"
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	model "github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
	"google.golang.org/genproto/protobuf/field_mask"
	"google.golang.org/protobuf/proto"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// refusingTransferrer refuses every transfer synchronously, after it runs
// the test hook that it gets.
type refusingTransferrer struct {
	before func()
}

func (r *refusingTransferrer) Process(_ context.Context, _ string, _ string, _ func(error)) error {
	r.before()
	return errors.New("transfer refused")
}

type transferRow struct {
	state      model.OcmShareState
	generation uint64
	attempt    *string
}

// The caller can cancel the request while the transferrer refuses it. The
// cleanup of that attempt must still be written, for that attempt only.
func TestSynchronousRefusalCleanupOutlivesCanceledRequest(t *testing.T) {
	const accepted = ocm.ShareState_SHARE_STATE_ACCEPTED
	type helpers struct {
		e      *emitEnv
		read   func(*ocm.ShareId) transferRow
		get    func(*ocm.ShareId) *ocm.ReceivedShare
		accept func(context.Context, *ocm.ShareId) *ocm.UpdateReceivedOCMShareResponse
	}
	setup := func(t *testing.T) helpers {
		e := newEmitEnv(t)
		db, err := gorm.Open(sqlite.Open(e.dbPath), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		user := appctx.ContextMustGetUser(e.recip)
		return helpers{
			e: e,
			read: func(id *ocm.ShareId) transferRow {
				t.Helper()
				var row model.OcmReceivedShare
				if err := db.Where("id = ?", id.GetOpaqueId()).Take(&row).Error; err != nil {
					t.Fatal(err)
				}
				return transferRow{state: row.State, generation: row.TransferGeneration, attempt: row.TransferAttempt}
			},
			get: func(id *ocm.ShareId) *ocm.ReceivedShare {
				t.Helper()
				rs, err := e.repo.GetReceivedShare(e.recip, user, &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: id}})
				if err != nil {
					t.Fatal(err)
				}
				return rs
			},
			accept: func(ctx context.Context, id *ocm.ShareId) *ocm.UpdateReceivedOCMShareResponse {
				t.Helper()
				res, err := e.svc.UpdateReceivedOCMShare(ctx, &ocm.UpdateReceivedOCMShareRequest{
					Share:      &ocm.ReceivedShare{Id: id, State: accepted, Destination: "/home/dest"},
					UpdateMask: &field_mask.FieldMask{Paths: []string{"state"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				return res
			},
		}
	}

	t.Run("canceled caller", func(t *testing.T) {
		h := setup(t)
		e, read, get, accept := h.e, h.read, h.get, h.accept
		rs := e.received(t, "remote-refused", true)
		before := get(rs.Id)
		ctx, cancel := context.WithCancel(e.recip)
		defer cancel()
		var started transferRow
		e.svc.transferrer = &refusingTransferrer{before: func() {
			started = read(rs.Id)
			cancel()
		}}
		if res := accept(ctx, rs.Id); res.GetStatus().GetCode() != rpc.Code_CODE_INTERNAL {
			t.Fatalf("refused transfer status %v, want INTERNAL", res.GetStatus())
		}
		if started.state != model.OcmShareStateTransferring || started.attempt == nil {
			t.Fatalf("row during refusal = %+v", started)
		}
		after := read(rs.Id)
		if after.state != model.OcmShareStateRejected || after.attempt != nil || after.generation != started.generation {
			t.Fatalf("after cleanup = %+v, started = %+v", after, started)
		}
		// The cleanup changes only the state. The stored rights stay exactly as requested.
		got := get(rs.Id)
		if len(got.GetProtocols()) != len(before.GetProtocols()) {
			t.Fatalf("protocols %v, want %v", got.GetProtocols(), before.GetProtocols())
		}
		for i := range before.GetProtocols() {
			if !proto.Equal(got.GetProtocols()[i], before.GetProtocols()[i]) {
				t.Fatalf("protocol %d = %v, want %v", i, got.GetProtocols()[i], before.GetProtocols()[i])
			}
		}
		requireNotices(t, e.peer)

		// A retry starts a newer attempt, and only its completion is announced.
		e.svc.transferrer = e.xfer
		if res := e.setState(t, rs.Id, ocm.ShareState_SHARE_STATE_PENDING, ""); res.GetStatus().GetCode() != rpc.Code_CODE_OK {
			t.Fatalf("reset after refusal: %v", res.GetStatus())
		}
		if res := accept(e.recip, rs.Id); res.GetStatus().GetCode() != rpc.Code_CODE_OK {
			t.Fatalf("retry: %v", res.GetStatus())
		}
		retry := read(rs.Id)
		if retry.state != model.OcmShareStateTransferring || retry.generation <= started.generation {
			t.Fatalf("retry row = %+v, refused generation %d", retry, started.generation)
		}
		e.xfer.callback(0)(nil)
		if got := read(rs.Id); got.state != model.OcmShareStateAccepted || got.generation != retry.generation {
			t.Fatalf("completed retry = %+v", got)
		}
		requireNotices(t, e.peer, ocmd.NotificationShareAccepted)
	})

	t.Run("competing generation", func(t *testing.T) {
		h := setup(t)
		e, read := h.e, h.read
		user := appctx.ContextMustGetUser(e.recip)
		rs := e.received(t, "remote-competing", true)
		ctx, cancel := context.WithCancel(e.recip)
		defer cancel()
		var started, competing transferRow
		e.svc.transferrer = &refusingTransferrer{before: func() {
			started = read(rs.Id)
			// Another writer ends this attempt and starts a newer one.
			if _, err := e.repo.CompleteReceivedShareTransfer(e.recip, user, rs.Id, share.TransferAttempt{Generation: started.generation, AttemptID: *started.attempt}, ocm.ShareState_SHARE_STATE_REJECTED); err != nil {
				t.Error(err)
			}
			mask := &field_mask.FieldMask{Paths: []string{"state"}}
			if _, err := e.repo.UpdateReceivedShare(e.recip, user, &ocm.ReceivedShare{Id: rs.Id, State: ocm.ShareState_SHARE_STATE_PENDING}, mask); err != nil {
				t.Error(err)
			}
			if _, err := e.repo.StartReceivedShareTransfer(e.recip, user, &ocm.ReceivedShare{Id: rs.Id, State: accepted, Destination: "/home/other"}, mask); err != nil {
				t.Error(err)
			}
			competing = read(rs.Id)
			cancel()
		}}
		if res := h.accept(ctx, rs.Id); res.GetStatus().GetCode() != rpc.Code_CODE_INTERNAL {
			t.Fatalf("refused transfer status %v, want INTERNAL", res.GetStatus())
		}
		if competing.state != model.OcmShareStateTransferring || competing.attempt == nil || competing.generation <= started.generation {
			t.Fatalf("competing row = %+v, started = %+v", competing, started)
		}
		if after := read(rs.Id); after.state != competing.state || after.generation != competing.generation ||
			after.attempt == nil || *after.attempt != *competing.attempt {
			t.Fatalf("cleanup of generation %d changed the newer attempt: %+v, want %+v", started.generation, after, competing)
		}
		requireNotices(t, e.peer)
	})
}
