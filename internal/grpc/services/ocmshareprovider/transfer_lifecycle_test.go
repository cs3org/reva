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
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	sqlmgr "github.com/cs3org/reva/v3/pkg/share/manager/sql"
	"github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"google.golang.org/genproto/protobuf/field_mask"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type transferFixture struct {
	svc     *service
	db      *gorm.DB
	ctx     context.Context
	id      *ocm.ShareId
	notices atomic.Int32
	calls   atomic.Int32
}

type transferFunc func(func(error)) error

func (f transferFunc) Process(_ context.Context, _, _ string, done func(error)) error { return f(done) }

func newTransferFixture(t *testing.T) *transferFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shares.db")
	ctx := appctx.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "marie", Idp: "local.example"}})
	repo, err := sqlmgr.NewOCMShareManager(ctx, map[string]any{"db_engine": "sqlite", "db_name": path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.(io.Closer).Close(); err != nil {
			t.Error(err)
		}
	})
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	h := &transferFixture{ctx: ctx, db: db}
	h.svc = &service{conf: &config{Driver: "sql", ClientTimeout: 1, ProviderDomain: "local.example"},
		repo: struct{ share.Repository }{repo}, // The fixture owns the pool.
		notifier: notificationFunc(func(ctx context.Context, domain string, n *ocmd.OutgoingNotification) ocmd.SendResult {
			h.notices.Add(1)
			if n.Type != ocmd.NotificationShareAccepted || domain != "issuer.example" || n.File == nil || n.File.ProviderID != "direct" || n.StillCurrent == nil || !n.StillCurrent(ctx) {
				t.Errorf("unexpected transfer notice: %s to %s", n.Type, domain)
			}
			return ocmd.SendResult{}
		})}
	h.id = h.seed(t, "direct")
	return h
}

func (h *transferFixture) seed(t *testing.T, remote string) *ocm.ShareId {
	t.Helper()
	sender := &userpb.UserId{OpaqueId: "alice", Idp: "issuer.example"}
	rs, err := h.svc.repo.StoreReceivedShare(h.ctx, &ocm.ReceivedShare{
		RemoteShareId: remote, Name: "test", Owner: sender, Creator: sender, Ctime: &types.Timestamp{}, Mtime: &types.Timestamp{},
		Grantee:       &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: appctx.ContextMustGetUser(h.ctx).Id}},
		RecipientType: ocm.RecipientType_RECIPIENT_TYPE_USER, SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED, State: ocm.ShareState_SHARE_STATE_PENDING,
		Protocols: []*ocm.Protocol{share.NewEmbeddedProtocol(`{"@graph":[]}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return rs.Id
}

func (h *transferFixture) accept(ctx context.Context, id *ocm.ShareId) *rpc.Status {
	res, err := h.svc.UpdateReceivedOCMShare(ctx, &ocm.UpdateReceivedOCMShareRequest{
		Share:      &ocm.ReceivedShare{Id: id, State: ocm.ShareState_SHARE_STATE_ACCEPTED, Destination: "/dest"},
		UpdateMask: &field_mask.FieldMask{Paths: []string{"state"}},
	})
	if err != nil {
		panic(err)
	}
	return res.GetStatus()
}

func (h *transferFixture) row(t *testing.T) model.OcmReceivedShare {
	t.Helper()
	var row model.OcmReceivedShare
	if err := h.db.Where("id = ?", h.id.OpaqueId).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

func (h *transferFixture) driver(fn transferFunc) {
	h.svc.transferrer = transferFunc(func(done func(error)) error { h.calls.Add(1); return fn(done) })
}

func TestEmbeddedStartRejectsHiddenUpdate(t *testing.T) {
	h := newTransferFixture(t)
	h.driver(func(func(error)) error { return errors.New("unexpected dispatch") })
	res, err := h.svc.UpdateReceivedOCMShare(h.ctx, &ocm.UpdateReceivedOCMShareRequest{
		Share:      &ocm.ReceivedShare{Id: h.id, State: ocm.ShareState_SHARE_STATE_ACCEPTED, Destination: "/dest", Hidden: true},
		UpdateMask: &field_mask.FieldMask{Paths: []string{"hidden", "state"}},
	})
	if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_INVALID_ARGUMENT {
		t.Fatalf("status %v, error %v, want INVALID_ARGUMENT", res.GetStatus(), err)
	}
	row := h.row(t)
	if row.State != model.OcmShareStatePending || row.Hidden || row.TransferGeneration != 0 || row.TransferAttempt != nil || h.calls.Load() != 0 {
		t.Fatal("mixed update changed the share or started a transfer")
	}
}

func TestEmbeddedReplacedReservation(t *testing.T) {
	for _, mode := range []string{"callback", "refusal"} {
		t.Run(mode, func(t *testing.T) {
			h := newTransferFixture(t)
			replacement := uuid.NewString()
			h.driver(func(done func(error)) error {
				row := h.row(t)
				if row.State != model.OcmShareStateTransferring || row.TransferAttempt == nil {
					t.Fatal("not reserved")
				}
				res := h.db.Model(&row).UpdateColumn("transfer_attempt", replacement)
				if res.Error != nil || res.RowsAffected != 1 {
					t.Fatalf("replace: %v", res.Error)
				}
				if mode == "refusal" {
					return errors.New("dispatch refused")
				}
				done(nil)
				return nil
			})
			st := h.accept(h.ctx, h.id)
			if (mode == "refusal" && st.Code != rpc.Code_CODE_INTERNAL) || (mode == "callback" && st.Code != rpc.Code_CODE_OK) {
				t.Fatal(st)
			}
			if err := h.svc.Close(); err != nil {
				t.Fatal(err)
			}
			row := h.row(t)
			if row.State != model.OcmShareStateTransferring || row.TransferAttempt == nil || *row.TransferAttempt != replacement || row.TransferGeneration != 1 || h.notices.Load() != 0 || h.calls.Load() != 1 {
				t.Fatalf("replaced reservation changed: state=%d generation=%d cleared=%v notices=%d calls=%d", row.State, row.TransferGeneration, row.TransferAttempt == nil, h.notices.Load(), h.calls.Load())
			}
		})
	}
}

func TestEmbeddedStorageRecovery(t *testing.T) {
	for _, mode := range []string{"success", "failure", "refusal"} {
		t.Run(mode, func(t *testing.T) {
			h := newTransferFixture(t)
			if err := h.db.Exec("CREATE TRIGGER unavailable BEFORE UPDATE OF state ON ocm_received_shares WHEN OLD.transfer_attempt IS NOT NULL AND NEW.transfer_attempt IS NULL BEGIN SELECT RAISE(ABORT, 'metadata unavailable'); END").Error; err != nil {
				t.Fatal(err)
			}
			// Two real statement failures precede the third attempt. Keep
			// the outage active well beyond the first detached deadline.
			h.svc.transfers.writeTimeout = 75 * time.Millisecond
			paused, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			probe := &completionProbe{Repository: h.svc.repo, before: func(ctx context.Context, n int32) error {
				if n == 3 {
					close(paused)
					<-resume
				}
				return nil
			}}
			h.svc.repo = probe
			var logs strings.Builder
			logger := zerolog.New(zerolog.SyncWriter(&logs))
			ctx, cancel := context.WithCancel(appctx.WithLogger(h.ctx, &logger))
			defer cancel()
			h.driver(func(done func(error)) error {
				cancel()
				switch mode {
				case "refusal":
					return errors.New("dispatch refused")
				case "success":
					done(nil)
				case "failure":
					done(errors.New("copy failed"))
				}
				done(nil)
				return nil
			})
			st := h.accept(ctx, h.id)
			if mode == "refusal" {
				if st.Code != rpc.Code_CODE_INTERNAL || !strings.Contains(st.Message, "dispatch refused") {
					t.Fatal(st)
				}
			} else if st.Code != rpc.Code_CODE_OK {
				t.Fatal(st)
			}
			transferWait(t, paused)
			h.svc.transfers.drainTimeout = 30 * time.Millisecond
			expectIncomplete(t, h.svc, "dispatches=0 callbacks=0 metadata=1")
			h.svc.transfers.drainTimeout = 3 * time.Second
			before := h.row(t)
			if before.State != model.OcmShareStateTransferring || before.TransferAttempt == nil || h.notices.Load() != 0 {
				t.Fatal("missing reservation during outage")
			}
			if err := h.db.Exec("DROP TRIGGER unavailable").Error; err != nil {
				t.Fatal(err)
			}
			release()
			if err := h.svc.Close(); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logs.String(), "embedded transfer metadata pending") {
				t.Error("missing embedded transfer retry warning")
			}
			if mode == "failure" && !strings.Contains(logs.String(), "embedded transfer failed, rejecting share") {
				t.Error("missing embedded transfer failure")
			}
			for line := range strings.SplitSeq(logs.String(), "\n") {
				if strings.Contains(line, "embedded transfer") && !strings.Contains(line, `"share_id":"`+h.id.OpaqueId+`"`) {
					t.Error("embedded transfer log lacks the share ID")
				}
			}
			want, notices := model.OcmShareStateRejected, int32(0)
			if mode == "success" {
				want, notices = model.OcmShareStateAccepted, 1
			}
			row := h.row(t)
			if row.State != want || row.TransferAttempt != nil || row.TransferGeneration != before.TransferGeneration || h.notices.Load() != notices || h.calls.Load() != 1 {
				t.Fatalf("after recovery state=%d cleared=%v notices=%d calls=%d", row.State, row.TransferAttempt == nil, h.notices.Load(), h.calls.Load())
			}
		})
	}
}

func TestEmbeddedMissingCallback(t *testing.T) {
	h := newTransferFixture(t)
	h.svc.transfers.drainTimeout = 30 * time.Millisecond
	other := h.seed(t, "other")
	var finish func(error)
	h.driver(func(done func(error)) error { finish = done; return nil })
	if st := h.accept(h.ctx, h.id); st.Code != rpc.Code_CODE_OK {
		t.Fatal(st)
	}
	expectIncomplete(t, h.svc, "dispatches=0 callbacks=1 metadata=0")
	h.svc.transfers.drainTimeout = 2 * time.Second
	row := h.row(t)
	if row.State != model.OcmShareStateTransferring || row.TransferAttempt == nil {
		t.Fatal("missing callback released the reservation")
	}
	if st := h.accept(h.ctx, other); st.Code != rpc.Code_CODE_FAILED_PRECONDITION {
		t.Error("admitted a new reservation during drain")
	}
	appctx.ContextMustGetUser(h.ctx).Id.OpaqueId = "other-user"
	finish(nil)
	finish(errors.New("late callback"))
	if h.notices.Load() != 1 || h.calls.Load() != 1 || h.row(t).State != model.OcmShareStateAccepted {
		t.Fatal("late completion did not use the original recipient")
	}
	if err := h.svc.Close(); err != nil {
		t.Fatal(err)
	}
}

type completionProbe struct {
	share.Repository
	before    func(context.Context, int32) error
	writes    atomic.Int32
	committed chan struct{}
	loseAck   error
}

func (p *completionProbe) CompleteReceivedShareTransfer(ctx context.Context, u *userpb.User, id *ocm.ShareId, a share.TransferAttempt, state ocm.ShareState) (*share.ReceivedShareUpdate, error) {
	n := p.writes.Add(1)
	if err := p.before(ctx, n); err != nil {
		return nil, err
	}
	update, err := p.Repository.CompleteReceivedShareTransfer(ctx, u, id, a, state)
	if err == nil && n == 1 && p.loseAck != nil {
		return nil, p.loseAck
	}
	if err == nil && update.StateChanged() && p.committed != nil {
		close(p.committed)
	}
	return update, err
}

func TestEmbeddedRefusalPastDeadline(t *testing.T) {
	for _, name := range []string{"active", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			h := newTransferFixture(t)
			ctx, cancel := context.WithCancel(h.ctx)
			defer cancel()
			h.svc.transfers.writeTimeout = 50 * time.Millisecond
			h.driver(func(func(error)) error {
				if name == "cancelled" {
					cancel()
				}
				return errors.New("dispatch refused")
			})
			first := make(chan context.Context, 1)
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			probe := &completionProbe{Repository: h.svc.repo, committed: make(chan struct{}), before: func(ctx context.Context, n int32) error {
				if n == 1 {
					first <- ctx
					<-resume
				}
				return nil
			}}
			h.svc.repo = probe
			result := make(chan *rpc.Status, 1)
			go func() { result <- h.accept(ctx, h.id) }()
			budget := transferWait(t, first)
			transferWait(t, budget.Done())
			if !errors.Is(budget.Err(), context.DeadlineExceeded) {
				t.Fatalf("first budget: %v", budget.Err())
			}
			st := transferWait(t, result)
			if st.Code != rpc.Code_CODE_INTERNAL || !strings.Contains(st.Message, "dispatch refused") {
				t.Fatal(st)
			}
			release()
			transferWait(t, probe.committed)
			row := h.row(t)
			if probe.writes.Load() < 2 || row.State != model.OcmShareStateRejected || row.TransferAttempt != nil || row.TransferGeneration != 1 || h.notices.Load() != 0 || h.calls.Load() != 1 {
				t.Fatalf("refusal after timeout: writes=%d state=%d cleared=%v calls=%d notices=%d", probe.writes.Load(), row.State, row.TransferAttempt == nil, h.calls.Load(), h.notices.Load())
			}
			user := appctx.ContextMustGetUser(h.ctx)
			start, err := h.svc.repo.StartReceivedShareTransfer(h.ctx, user, &ocm.ReceivedShare{Id: h.id}, &field_mask.FieldMask{Paths: []string{"state"}})
			if err != nil || start.Generation != 2 || start.AttemptID == "" {
				t.Fatalf("new reservation: %v", err)
			}
			if err := h.svc.Close(); err != nil {
				t.Fatal(err)
			}
			if h.row(t).TransferGeneration != 2 || h.notices.Load() != 0 {
				t.Fatal("late cleanup touched a new reservation")
			}
		})
	}
}

func transferWait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for transfer barrier")
		var zero T
		return zero
	}
}
func expectIncomplete(t *testing.T, s *service, counts string) {
	t.Helper()
	err := s.Close()
	if !errors.Is(err, ErrTransferDrainIncomplete) || !strings.Contains(err.Error(), counts) {
		t.Fatalf("incomplete drain: %v, want %s", err, counts)
	}
}

type closingTransferRepo struct {
	share.Repository
	lookup  func()
	onClose func() error
}

func (r closingTransferRepo) GetEmbeddedPayload(ctx context.Context, user *userpb.User, rs *ocm.ReceivedShare) (string, error) {
	r.lookup()
	return r.Repository.GetEmbeddedPayload(ctx, user, rs)
}
func (r closingTransferRepo) Close() error { return r.onClose() }

type closingTransferNotifier struct {
	notifier
	onClose func() error
}

func (n closingTransferNotifier) Close() error { return n.onClose() }

func TestEmbeddedServiceDrain(t *testing.T) {
	for _, tc := range []struct {
		stage, counts string
	}{
		{"payload", "dispatches=1 callbacks=0 metadata=0"},
		{"dispatch", "dispatches=1 callbacks=1 metadata=0"},
		// The callback can return before the worker decrements metadata.
		{"inline", "dispatches=1 callbacks=0"},
		{"completion", "metadata=1"},
		{"refusal", "metadata=1"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			h := newTransferFixture(t)
			other := h.seed(t, "other")
			h.svc.transfers.drainTimeout = 40 * time.Millisecond
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			hold := func(stage string) {
				if tc.stage == stage {
					close(entered)
					<-release
				}
			}
			h.driver(func(done func(error)) error {
				hold("dispatch")
				if tc.stage == "refusal" {
					return errors.New("dispatch refused")
				}
				done(nil)
				hold("inline")
				return nil
			})
			notifyErr, repoErr := errors.New("notifier close"), errors.New("repository close")
			var order atomic.Int32
			h.svc.notifier = closingTransferNotifier{h.svc.notifier, func() error {
				if order.Add(1) != 1 {
					t.Error("wrong notifier close order")
				}
				return notifyErr
			}}
			probe := &completionProbe{Repository: h.svc.repo, before: func(ctx context.Context, n int32) error {
				hold("completion")
				hold("refusal")
				if order.Load() != 0 {
					t.Error("writing after close")
				}
				return nil
			}}
			h.svc.repo = closingTransferRepo{probe, func() { hold("payload") }, func() error {
				if order.Add(1) != 2 {
					t.Error("repository closed before notifier")
				}
				return repoErr
			}}
			status := make(chan *rpc.Status, 1)
			go func() { status <- h.accept(h.ctx, h.id) }()
			transferWait(t, entered)
			expectIncomplete(t, h.svc, tc.counts)
			h.svc.transfers.drainTimeout = 2 * time.Second
			if order.Load() != 0 {
				t.Fatal("closed a handle with work outstanding")
			}
			if st := h.accept(h.ctx, other); st.Code != rpc.Code_CODE_FAILED_PRECONDITION {
				t.Fatalf("late admission: %v", st)
			}
			closes := make(chan error, 2)
			for range 2 {
				go func() { closes <- h.svc.Close() }()
			}
			unblock()
			st := transferWait(t, status)
			for range 2 {
				err := transferWait(t, closes)
				if !errors.Is(err, repoErr) || !errors.Is(err, notifyErr) {
					t.Fatalf("lost close result: %v", err)
				}
			}
			if got := h.svc.transfers.metadata; got != 0 {
				t.Errorf("metadata after drain: %d", got)
			}
			want, notices, code := model.OcmShareStateAccepted, int32(1), rpc.Code_CODE_OK
			if tc.stage == "refusal" {
				want, notices, code = model.OcmShareStateRejected, 0, rpc.Code_CODE_INTERNAL
			}
			row := h.row(t)
			if st.Code != code || order.Load() != 2 || row.State != want || row.TransferAttempt != nil || probe.writes.Load() != 1 || h.calls.Load() != 1 || h.notices.Load() != notices {
				t.Fatalf("status=%v order=%d state=%v writes=%d calls=%d notices=%d", st, order.Load(), row.State, probe.writes.Load(), h.calls.Load(), h.notices.Load())
			}
		})
	}
}

func TestEmbeddedJSONStopsBeforeReservation(t *testing.T) {
	ctx := appctx.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "marie", Idp: "local.example"}})
	path := filepath.Join(t.TempDir(), "shares.json")
	repo := openJSONRepo(t, path)
	h := &transferFixture{ctx: ctx, svc: &service{repo: repo, conf: &config{Driver: "json"}}}
	h.driver(func(func(error)) error { return errors.New("unexpected dispatch") })
	id := h.seed(t, "direct")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if st := h.accept(ctx, id); st.Code != rpc.Code_CODE_UNIMPLEMENTED || !strings.Contains(st.Message, "retrieving embedded share payload") {
		t.Fatal(st)
	}
	if err := h.svc.Close(); err != nil {
		t.Fatal(err)
	}
	user := appctx.ContextMustGetUser(ctx)
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: id}}
	if _, err := repo.GetReceivedShare(ctx, user, ref); err == nil {
		t.Fatal("closed handle still usable")
	}
	got, err := openJSONRepo(t, path).GetReceivedShare(ctx, user, ref)
	if err != nil || got.GetState() != ocm.ShareState_SHARE_STATE_PENDING {
		t.Fatalf("reopened share: %v %v", got, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) || h.calls.Load() != 0 {
		t.Fatal("JSON attempted to reserve or dispatch")
	}
}

// SQL fault tests cover the observation itself. Here the boundary reports
// each possible observation to the service, including a lost receipt.
func TestEmbeddedCommitReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name            string
		observed, after share.CommitObservation
		applied, retry  bool
	}{
		{"rollback", share.CommitObservedPrevious, "", false, true},
		{"commit", share.CommitObservedRequested, "", true, false},
		{"other", share.CommitObservedOther, "", false, false},
		{"unread then commit", share.CommitObservedUnread, share.CommitObservedRequested, true, false},
		{"unread then rollback", share.CommitObservedUnread, share.CommitObservedPrevious, false, true},
		{"unread then other", share.CommitObservedUnread, share.CommitObservedOther, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTransferFixture(t)
			var reads atomic.Int32
			fault := &share.CommitUnknownError{Observed: tc.observed}
			if tc.observed == share.CommitObservedUnread {
				fault.Recheck = func(ctx context.Context) (share.CommitObservation, error) {
					if reads.Add(1) == 1 {
						return "", errors.New("still offline")
					}
					return tc.after, nil
				}
			}
			probe := &completionProbe{Repository: h.svc.repo, before: func(ctx context.Context, n int32) error {
				if n == 1 && !tc.applied {
					return fault
				}
				if n > 1 && tc.observed == share.CommitObservedUnread && reads.Load() != 2 {
					t.Error("blind retry")
				}
				return nil
			}}
			if tc.applied {
				probe.loseAck = fault
			}
			h.svc.repo = probe
			h.driver(func(done func(error)) error { done(nil); done(errors.New("late result")); return nil })
			if st := h.accept(h.ctx, h.id); st.Code != rpc.Code_CODE_OK {
				t.Fatal(st)
			}
			if err := h.svc.Close(); err != nil {
				t.Fatal(err)
			}
			row := h.row(t)
			writes, notices := int32(1), int32(0)
			if tc.retry {
				writes, notices = 2, 1
			}
			if (tc.observed == share.CommitObservedUnread && reads.Load() != 2) || probe.writes.Load() != writes || h.notices.Load() != notices || h.calls.Load() != 1 {
				t.Fatalf("checks=%d writes=%d notices=%d starts=%d", reads.Load(), probe.writes.Load(), h.notices.Load(), h.calls.Load())
			}
			if tc.retry || tc.applied {
				if row.State != model.OcmShareStateAccepted || row.TransferAttempt != nil {
					t.Fatal("missing durable completion")
				}
			} else if row.State != model.OcmShareStateTransferring || row.TransferAttempt == nil {
				t.Fatal("inconclusive observation changed reservation")
			}
		})
	}
}

func TestEmbeddedRecoveryRechecksAttempt(t *testing.T) {
	for _, field := range []string{"transfer_attempt", "transfer_generation", "share_with"} {
		t.Run(field, func(t *testing.T) {
			h := newTransferFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			probe := &completionProbe{Repository: h.svc.repo, before: func(ctx context.Context, n int32) error {
				if n == 1 {
					return errors.New("statement failure")
				}
				if n == 2 {
					close(entered)
					<-release
				}
				return nil
			}}
			h.svc.repo = probe
			h.driver(func(done func(error)) error { done(nil); return nil })
			if st := h.accept(h.ctx, h.id); st.Code != rpc.Code_CODE_OK {
				t.Fatal(st)
			}
			transferWait(t, entered)
			row := h.row(t)
			if row.TransferAttempt == nil {
				t.Fatal("no attempt")
			}
			var replacement any = uuid.NewString()
			if field == "transfer_generation" {
				replacement = row.TransferGeneration + 1
			}
			if err := h.db.Model(&row).UpdateColumn(field, replacement).Error; err != nil {
				t.Fatal(err)
			}
			before := h.row(t)
			unblock()
			if err := h.svc.Close(); err != nil {
				t.Fatal(err)
			}
			got := h.row(t)
			if probe.writes.Load() != 2 || h.calls.Load() != 1 || h.notices.Load() != 0 || got.State != model.OcmShareStateTransferring || got.TransferAttempt == nil || *got.TransferAttempt != *before.TransferAttempt || got.TransferGeneration != before.TransferGeneration || got.ShareWith != before.ShareWith {
				t.Fatal("recovery changed a different reservation")
			}
		})
	}
}

func TestEmbeddedAdmissionAndPanic(t *testing.T) {
	h := newTransferFixture(t)
	d := &h.svc.transfers
	for range maxTransferWork {
		if err := d.admit(); err != nil {
			t.Fatal(err)
		}
	}
	h.driver(func(done func(error)) error { done(nil); done(nil); return nil })
	if st := h.accept(h.ctx, h.id); st.Code != rpc.Code_CODE_FAILED_PRECONDITION || h.calls.Load() != 0 || h.row(t).TransferGeneration != 0 {
		t.Fatal("capacity check ran too late")
	}
	for range maxTransferWork {
		d.finish(&d.dispatches)
	}
	probe := &completionProbe{Repository: h.svc.repo, before: func(context.Context, int32) error { panic("fixture panic") }}
	h.svc.repo = probe
	if st := h.accept(h.ctx, h.id); st.Code != rpc.Code_CODE_OK {
		t.Fatal(st)
	}
	d.drainTimeout = time.Second
	if err := h.svc.Close(); err != nil {
		t.Fatal(err)
	}
	row := h.row(t)
	if row.State != model.OcmShareStateTransferring || row.TransferAttempt == nil || probe.writes.Load() != 1 || h.calls.Load() != 1 || h.notices.Load() != 0 {
		t.Fatal("inferred an outcome after panic")
	}
}
