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
	"bytes"
	"context"
	dbsql "database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	model "github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
	"github.com/rs/zerolog"
	"gorm.io/gorm"
)

// commitFault replaces the acknowledgment of the next commit. The fault
// applies at the connection pool, after or instead of the real commit; it
// is not a network or crash experiment.
type commitFault struct {
	*dbsql.DB
	apply    bool         // run the real commit before failing
	between  func()       // runs after the commit outcome is decided
	failRead bool         // fail the reads that follow the fault
	armed    atomic.Bool  // the next commit is faulted
	faulted  atomic.Bool  // a commit was faulted
	begins   atomic.Int32 // begin attempts, including when unarmed
	commits  atomic.Int32 // commits attempted before the fault
	reads    atomic.Int32 // reads after the fault
	writes   atomic.Int32 // writes after the fault
}

var errLostAck = errors.New("commit acknowledgment lost")

func (p *commitFault) BeginTx(ctx context.Context, opts *dbsql.TxOptions) (gorm.ConnPool, error) {
	p.begins.Add(1)
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &faultTx{Tx: tx, p: p}, nil
}

// read counts a read after the fault and reports whether it must fail.
func (p *commitFault) read() bool {
	if !p.faulted.Load() {
		return false
	}
	p.reads.Add(1)
	return p.failRead
}

func (p *commitFault) QueryContext(ctx context.Context, q string, args ...any) (*dbsql.Rows, error) {
	if p.read() {
		return nil, errors.New("recovery read failed")
	}
	return p.DB.QueryContext(ctx, q, args...)
}

func (p *commitFault) QueryRowContext(ctx context.Context, q string, args ...any) *dbsql.Row {
	if p.read() {
		return p.DB.QueryRowContext(ctx, "SELECT * FROM no_such_table_for_the_fault")
	}
	return p.DB.QueryRowContext(ctx, q, args...)
}

func (p *commitFault) ExecContext(ctx context.Context, q string, args ...any) (dbsql.Result, error) {
	if p.faulted.Load() {
		p.writes.Add(1)
	}
	return p.DB.ExecContext(ctx, q, args...)
}

type faultTx struct {
	*dbsql.Tx
	p *commitFault
}

func (t *faultTx) QueryContext(ctx context.Context, q string, args ...any) (*dbsql.Rows, error) {
	if t.p.read() {
		return nil, errors.New("recovery read failed")
	}
	return t.Tx.QueryContext(ctx, q, args...)
}

func (t *faultTx) QueryRowContext(ctx context.Context, q string, args ...any) *dbsql.Row {
	if t.p.read() {
		return t.Tx.QueryRowContext(ctx, "SELECT * FROM no_such_table_for_the_fault")
	}
	return t.Tx.QueryRowContext(ctx, q, args...)
}

func (t *faultTx) ExecContext(ctx context.Context, q string, args ...any) (dbsql.Result, error) {
	if t.p.faulted.Load() {
		t.p.writes.Add(1)
	}
	return t.Tx.ExecContext(ctx, q, args...)
}

func (t *faultTx) Commit() error {
	if t.p.faulted.Load() {
		return t.Tx.Commit()
	}
	t.p.commits.Add(1)
	if !t.p.armed.CompareAndSwap(true, false) {
		return t.Tx.Commit()
	}
	if t.p.apply {
		if err := t.Tx.Commit(); err != nil {
			return err
		}
	} else {
		_ = t.Tx.Rollback()
	}
	if t.p.between != nil {
		t.p.between()
	}
	t.p.faulted.Store(true)
	return errLostAck
}

// withCommitFault routes the transactions of m through a faulting pool.
func withCommitFault(t *testing.T, m *mgr, p *commitFault) {
	t.Helper()
	sqlDB, err := m.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	p.DB = sqlDB
	m.db.Statement.ConnPool = p
}

// other writes through a separate manager, like another instance.
func other(t *testing.T, cfg map[string]any) *gorm.DB {
	return openOCMManager(t, cfg).db
}

// rowOf returns the ID of the received share of remote for marie, or 0.
func rowOf(t *testing.T, db *gorm.DB, remote string) uint {
	t.Helper()
	var ids []uint
	if err := db.Model(&model.OcmReceivedShare{}).Where("remote_share_id = ? AND share_with = ?", remote, "marie").Order("id DESC").Pluck("id", &ids).Error; err != nil {
		t.Fatal(err)
	}
	if len(ids) == 0 {
		return 0
	}
	return ids[0]
}

func setRow(t *testing.T, db *gorm.DB, id uint, updates map[string]any) {
	t.Helper()
	if err := db.Model(&model.OcmReceivedShare{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		t.Fatal(err)
	}
}

func setProtocolURI(t *testing.T, db *gorm.DB, id uint) {
	t.Helper()
	if err := db.Model(&model.OcmReceivedShareProtocol{}).Where("ocm_received_share_id = ?", id).Update("uri", "https://other.example.org/dav/x").Error; err != nil {
		t.Fatal(err)
	}
}

func TestUnacknowledgedCommitsObserveTheExactProjection(t *testing.T) {
	marie := recipient("marie")
	type op struct {
		name string
		// setup prepares the share and returns what run needs.
		setup func(t *testing.T, m *mgr, remote string) (*ocm.ReceivedShare, share.TransferAttempt)
		run   func(ctx context.Context, m *mgr, rs *ocm.ReceivedShare, remote string, attempt share.TransferAttempt) (bool, error)
		// done reports whether the requested state is durable.
		done func(t *testing.T, db *gorm.DB, remote string) bool
		// compete reaches the requested state with other values.
		compete func(t *testing.T, db *gorm.DB, remote string)
		// generation is logged with an unknown outcome.
		generation bool
		// release is one write after the fault that undoes an applied start.
		release bool
	}
	stored := func(t *testing.T, m *mgr, remote string) (*ocm.ReceivedShare, share.TransferAttempt) {
		return mustStore(t, m, grantShare(marie, "a.example.org", remote, file)), share.TransferAttempt{}
	}
	stateIs := func(state model.OcmShareState) func(t *testing.T, db *gorm.DB, remote string) bool {
		return func(t *testing.T, db *gorm.DB, remote string) bool {
			id := rowOf(t, db, remote)
			var row model.OcmReceivedShare
			return id != 0 && db.Where("id = ?", id).Take(&row).Error == nil && row.State == state
		}
	}
	ops := []op{
		{
			name: "create",
			setup: func(t *testing.T, m *mgr, remote string) (*ocm.ReceivedShare, share.TransferAttempt) {
				return nil, share.TransferAttempt{}
			},
			run: func(ctx context.Context, m *mgr, _ *ocm.ReceivedShare, remote string, _ share.TransferAttempt) (bool, error) {
				got, err := m.StoreReceivedShare(ctx, grantShare(marie, "a.example.org", remote, file))
				return got != nil, err
			},
			done: func(t *testing.T, db *gorm.DB, remote string) bool { return rowOf(t, db, remote) != 0 },
		},
		{
			name:  "update state",
			setup: stored,
			run: func(ctx context.Context, m *mgr, rs *ocm.ReceivedShare, _ string, _ share.TransferAttempt) (bool, error) {
				u, err := m.UpdateReceivedShare(ctx, marie, &ocm.ReceivedShare{Id: rs.Id, State: ocm.ShareState_SHARE_STATE_ACCEPTED}, stateMask())
				return u != nil, err
			},
			done: stateIs(model.OcmShareStateAccepted),
			compete: func(t *testing.T, db *gorm.DB, remote string) {
				setRow(t, db, rowOf(t, db, remote), map[string]any{"state": model.OcmShareStateAccepted, "transfer_generation": 1, "mtime": 1})
			},
			generation: true,
		},
		{
			name:  "start transfer",
			setup: stored,
			run: func(ctx context.Context, m *mgr, rs *ocm.ReceivedShare, _ string, _ share.TransferAttempt) (bool, error) {
				s, err := m.StartReceivedShareTransfer(ctx, marie, &ocm.ReceivedShare{Id: rs.Id}, stateMask())
				return s != nil, err
			},
			done: stateIs(model.OcmShareStateTransferring),
			compete: func(t *testing.T, db *gorm.DB, remote string) {
				setRow(t, db, rowOf(t, db, remote), map[string]any{"state": model.OcmShareStateTransferring, "transfer_generation": 1, "mtime": 1})
			},
			generation: true,
			release:    true,
		},
		{
			name: "complete transfer",
			setup: func(t *testing.T, m *mgr, remote string) (*ocm.ReceivedShare, share.TransferAttempt) {
				rs := mustStore(t, m, grantShare(marie, "a.example.org", remote, file))
				start, err := m.StartReceivedShareTransfer(context.Background(), marie, &ocm.ReceivedShare{Id: rs.Id}, stateMask())
				if err != nil {
					t.Fatal(err)
				}
				return rs, start.TransferAttempt
			},
			run: func(ctx context.Context, m *mgr, rs *ocm.ReceivedShare, _ string, attempt share.TransferAttempt) (bool, error) {
				u, err := m.CompleteReceivedShareTransfer(ctx, marie, rs.Id, attempt, ocm.ShareState_SHARE_STATE_ACCEPTED)
				return u != nil, err
			},
			done: stateIs(model.OcmShareStateAccepted),
			compete: func(t *testing.T, db *gorm.DB, remote string) {
				setRow(t, db, rowOf(t, db, remote), map[string]any{"state": model.OcmShareStateAccepted, "mtime": 1})
			},
			generation: true,
		},
	}
	cases := []struct {
		name     string
		apply    bool
		failRead bool
		// change runs after the commit outcome is decided.
		change   func(t *testing.T, o op, db *gorm.DB, remote string)
		observed share.CommitObservation
		durable  bool
	}{
		{name: "applied", apply: true, observed: share.CommitObservedRequested, durable: true},
		{name: "not applied", observed: share.CommitObservedPrevious},
		{name: "recovery read fails", apply: true, failRead: true, observed: share.CommitObservedUnread, durable: true},
		{name: "same state by another writer", change: func(t *testing.T, o op, db *gorm.DB, remote string) {
			o.compete(t, db, remote)
		}, observed: share.CommitObservedOther, durable: true},
		{name: "applied then row changed", apply: true, change: func(t *testing.T, o op, db *gorm.DB, remote string) {
			setRow(t, db, rowOf(t, db, remote), map[string]any{"mtime": 2})
		}, observed: share.CommitObservedOther, durable: true},
		{name: "applied then protocol changed", apply: true, change: func(t *testing.T, o op, db *gorm.DB, remote string) {
			setProtocolURI(t, db, rowOf(t, db, remote))
		}, observed: share.CommitObservedOther, durable: true},
	}
	for _, o := range ops {
		t.Run(o.name, func(t *testing.T) {
			forEachDialectConfig(t, func(t *testing.T, cfg map[string]any) {
				run := func(t *testing.T, m *mgr, rs *ocm.ReceivedShare, remote string, attempt share.TransferAttempt) (bool, error, string) {
					var logs bytes.Buffer
					logger := zerolog.New(&logs)
					ctx := appctx.WithLogger(context.Background(), &logger)
					got, err := o.run(ctx, m, rs, remote, attempt)
					return got, err, logs.String()
				}
				t.Run("acknowledged", func(t *testing.T) {
					m := openOCMManager(t, cfg)
					remote := "ack-" + strings.ReplaceAll(o.name, " ", "-")
					rs, attempt := o.setup(t, m, remote)
					p := &commitFault{}
					withCommitFault(t, m, p)
					got, err, _ := run(t, m, rs, remote, attempt)
					if begins := p.begins.Load(); begins != 1 {
						t.Fatalf("acknowledged mutation began %d transactions, want 1", begins)
					}
					if err != nil || !got {
						t.Fatalf("receipt=%t err=%v", got, err)
					}
					if !o.done(t, m.db, remote) {
						t.Fatal("acknowledged mutation did not persist the requested state")
					}
				})
				for _, tc := range cases {
					if tc.name == "same state by another writer" && o.compete == nil {
						continue
					}
					t.Run(tc.name, func(t *testing.T) {
						m := openOCMManager(t, cfg)
						remote := strings.ReplaceAll(o.name+"-"+tc.name, " ", "-")
						rs, attempt := o.setup(t, m, remote)
						p := &commitFault{apply: tc.apply, failRead: tc.failRead}
						if tc.change != nil {
							p.between = func() { tc.change(t, o, other(t, cfg), remote) }
						}
						withCommitFault(t, m, p)
						p.armed.Store(true)
						got, err, logs := run(t, m, rs, remote, attempt)
						var unknown *share.CommitUnknownError
						if got || !errors.As(err, &unknown) || !errors.Is(err, share.ErrCommitUnknown) || unknown.Observed != tc.observed {
							t.Fatalf("receipt=%t err=%v", got, err)
						}
						wantWrites := int32(0)
						if o.release {
							wantWrites = 1
						}
						if p.commits.Load() != 1 || p.writes.Load() != wantWrites {
							t.Fatalf("after an unacknowledged commit: commits %d, writes %d, want 1 and %d", p.commits.Load(), p.writes.Load(), wantWrites)
						}
						if p.reads.Load() == 0 {
							t.Fatal("no reconciliation read")
						}
						key, _ := share.GrantKey("a.example.org", remote)
						for _, want := range []string{
							`"observed":"` + string(tc.observed) + `"`,
							`"grant_key":"` + key + `"`,
							`"error":"` + errLostAck.Error() + `"`,
						} {
							if !strings.Contains(logs, want) {
								t.Fatalf("log lacks %s: %s", want, logs)
							}
						}
						if o.generation && !strings.Contains(logs, `"transfer_generation"`) {
							t.Fatalf("log lacks the generation: %s", logs)
						}
						if o.name != "create" && !strings.Contains(logs, `"share_id":`+rs.Id.OpaqueId) {
							t.Fatalf("log lacks the share ID: %s", logs)
						}
						if strings.Contains(logs, "secret-") || strings.Contains(logs, "dav/") || strings.Contains(logs, "marie") {
							t.Fatalf("log holds share data: %s", logs)
						}
						p.failRead = false
						// A start whose own commit applied is released; a competing one is not.
						durable := tc.durable && !(o.release && tc.apply)
						if o.done(t, other(t, cfg), remote) != durable {
							t.Fatalf("durable change %t, want %t", !durable, durable)
						}
					})
				}
			})
		})
	}
}

// A start without a commit acknowledgment returns no receipt, so no transfer
// runs for it. Only a reservation that still holds its own attempt is released.
func TestUnacknowledgedStartReleasesOnlyItsOwnReservation(t *testing.T) {
	marie := recipient("marie")
	foreign := "foreign-attempt"
	for _, tc := range []struct {
		name        string
		apply       bool
		between     func(t *testing.T, db *gorm.DB, id uint, cancel context.CancelFunc)
		failRelease bool
		observed    share.CommitObservation
		released    bool
		attempt     *string // the attempt a held reservation keeps, if not its own
		alias       string
		prior       model.OcmShareState
	}{
		{name: "applied", apply: true, observed: share.CommitObservedRequested, released: true, prior: model.OcmShareStateRejected},
		{name: "applied then unrelated field changed", apply: true, between: func(t *testing.T, db *gorm.DB, id uint, _ context.CancelFunc) {
			setRow(t, db, id, map[string]any{"alias": "kept"})
		}, observed: share.CommitObservedOther, released: true, alias: "kept"},
		{name: "applied then caller canceled", apply: true, between: func(_ *testing.T, _ *gorm.DB, _ uint, cancel context.CancelFunc) {
			cancel()
		}, observed: share.CommitObservedRequested, released: true},
		{name: "applied then no attempt", apply: true, between: func(t *testing.T, db *gorm.DB, id uint, _ context.CancelFunc) {
			if err := db.Model(&model.OcmReceivedShare{}).Where("id = ?", id).Update("transfer_attempt", nil).Error; err != nil {
				t.Fatal(err)
			}
		}, observed: share.CommitObservedOther},
		{name: "competing start with the same generation", between: func(t *testing.T, db *gorm.DB, id uint, _ context.CancelFunc) {
			setRow(t, db, id, map[string]any{"state": model.OcmShareStateTransferring, "transfer_generation": 1, "transfer_attempt": foreign})
		}, observed: share.CommitObservedOther, attempt: &foreign},
		{name: "release fails", apply: true, failRelease: true, observed: share.CommitObservedRequested},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachDialectConfig(t, func(t *testing.T, cfg map[string]any) {
				m := openOCMManager(t, cfg)
				remote := strings.ReplaceAll("release-"+tc.name, " ", "-")
				rs := mustStore(t, m, grantShare(marie, "a.example.org", remote, file))
				id := rowOf(t, m.db, remote)
				if tc.prior != model.OcmShareStatePending {
					setRow(t, m.db, id, map[string]any{"state": tc.prior})
				}
				var before model.OcmReceivedShare
				if err := m.db.Where("id = ?", id).Take(&before).Error; err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				logger := zerolog.New(&logs)
				ctx, cancel := context.WithCancel(appctx.WithLogger(context.Background(), &logger))
				defer cancel()
				p := &commitFault{apply: tc.apply}
				if tc.between != nil {
					p.between = func() { tc.between(t, other(t, cfg), id, cancel) }
				}
				withCommitFault(t, m, p)
				if tc.failRelease {
					if err := m.db.Callback().Update().Before("gorm:update").Register("test:fail-release", func(tx *gorm.DB) {
						if p.faulted.Load() {
							_ = tx.AddError(errors.New("release write failed"))
						}
					}); err != nil {
						t.Fatal(err)
					}
				}
				p.armed.Store(true)
				got, err := m.StartReceivedShareTransfer(ctx, marie, &ocm.ReceivedShare{Id: rs.Id}, stateMask())
				var unknown *share.CommitUnknownError
				if got != nil || !errors.As(err, &unknown) || !errors.Is(err, share.ErrCommitUnknown) || unknown.Observed != tc.observed {
					t.Fatalf("receipt %v, error %v, want commit unknown (%s)", got, err, tc.observed)
				}
				// One start commit, never repeated, and at most one release statement.
				wantWrites := int32(1)
				if tc.failRelease {
					if !strings.Contains(logs.String(), `"error":"release write failed"`) {
						t.Error("release warning lacks the write error")
					}
					wantWrites = 0
				}
				if p.commits.Load() != 1 || p.writes.Load() != wantWrites {
					t.Fatalf("commits %d, writes %d, want 1 and %d", p.commits.Load(), p.writes.Load(), wantWrites)
				}

				var row model.OcmReceivedShare
				if err := other(t, cfg).Where("id = ?", id).Take(&row).Error; err != nil {
					t.Fatal(err)
				}
				if row.TransferGeneration != 1 || row.Alias != tc.alias {
					t.Fatalf("generation %d, alias %q, want 1 and %q", row.TransferGeneration, row.Alias, tc.alias)
				}
				if tc.released {
					if row.State != before.State || row.State != tc.prior || row.TransferAttempt != nil {
						t.Fatalf("released row state %v attempt %v, want %v and none", row.State, row.TransferAttempt, before.State)
					}
					next, err := m.StartReceivedShareTransfer(context.Background(), marie, &ocm.ReceivedShare{Id: rs.Id}, stateMask())
					if err != nil || next.Generation != 2 {
						t.Fatalf("next start %v %v, want generation 2", next, err)
					}
					return
				}
				switch {
				case row.State != model.OcmShareStateTransferring:
					t.Fatalf("held row state %v", row.State)
				case tc.attempt != nil && (row.TransferAttempt == nil || *row.TransferAttempt != *tc.attempt):
					t.Fatalf("held row attempt %v, want %s", row.TransferAttempt, *tc.attempt)
				case tc.attempt == nil && tc.failRelease && row.TransferAttempt == nil:
					t.Fatal("held row lost its own attempt")
				case tc.attempt == nil && !tc.failRelease && row.TransferAttempt != nil:
					t.Fatalf("tokenless held row has attempt %s", *row.TransferAttempt)
				}
				if _, err := m.StartReceivedShareTransfer(context.Background(), marie, &ocm.ReceivedShare{Id: rs.Id}, stateMask()); !errors.Is(err, share.ErrTransferInProgress) {
					t.Fatalf("held reservation admitted another start: %v", err)
				}
			})
		})
	}
}

// An older row of the same grant and user is not the row a failed creation
// allocated, so it is not its requested state.
func TestUnacknowledgedCreateIgnoresAnOlderRowOfTheGrant(t *testing.T) {
	forEachDialectConfig(t, func(t *testing.T, cfg map[string]any) {
		m := openOCMManager(t, cfg)
		older := mustStore(t, m, grantShare(recipient("marie"), "a.example.org", "dup", file))
		p := &commitFault{}
		withCommitFault(t, m, p)
		p.armed.Store(true)
		in := grantShare(recipient("marie"), "a.example.org", "dup", file)
		got, err := m.StoreReceivedShare(context.Background(), in)
		var unknown *share.CommitUnknownError
		if got != nil || !errors.As(err, &unknown) || unknown.Observed != share.CommitObservedPrevious {
			t.Fatalf("%v %v", got, err)
		}
		if in.Id != nil {
			t.Fatalf("unconfirmed creation published ID %v", in.Id)
		}
		if id := rowOf(t, other(t, cfg), "dup"); fmt.Sprint(id) != older.Id.OpaqueId {
			t.Fatalf("rows changed: newest %d", id)
		}
	})
}

// A completion of a finished attempt changes nothing, so its unknown commit
// is never observed as the requested completion.
func TestUnacknowledgedNoOpCompletionIsNotACompletion(t *testing.T) {
	forEachDialectConfig(t, func(t *testing.T, cfg map[string]any) {
		m := openOCMManager(t, cfg)
		marie := recipient("marie")
		rs := mustStore(t, m, grantShare(marie, "a.example.org", "noop", file))
		start, err := m.StartReceivedShareTransfer(context.Background(), marie, &ocm.ReceivedShare{Id: rs.Id}, stateMask())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.CompleteReceivedShareTransfer(context.Background(), marie, rs.Id, start.TransferAttempt, ocm.ShareState_SHARE_STATE_ACCEPTED); err != nil {
			t.Fatal(err)
		}
		p := &commitFault{apply: true}
		withCommitFault(t, m, p)
		p.armed.Store(true)
		u, err := m.CompleteReceivedShareTransfer(context.Background(), marie, rs.Id, start.TransferAttempt, ocm.ShareState_SHARE_STATE_ACCEPTED)
		var unknown *share.CommitUnknownError
		if u != nil || !errors.As(err, &unknown) || unknown.Observed != share.CommitObservedPrevious {
			t.Fatalf("%v %v", u, err)
		}
	})
}

func TestUnacknowledgedEqualProjectionsObservePrevious(t *testing.T) {
	forEachDialectConfig(t, func(t *testing.T, cfg map[string]any) {
		for _, apply := range []bool{false, true} {
			t.Run(fmt.Sprintf("applied=%t", apply), func(t *testing.T) {
				m := openOCMManager(t, cfg)
				rs := mustStore(t, m, grantShare(recipient("marie"), "a.example.org", fmt.Sprint("same-", apply), file))
				row := receivedRow(t, m, rs.Id.OpaqueId)
				fault := &commitFault{apply: apply}
				withCommitFault(t, m, fault)
				fault.armed.Store(true)
				var check commitCheck
				err := m.transact(context.Background(), "test_equal_projections", func(tx *gorm.DB) error {
					previous, err := readReceivedProjection(tx, row.ID)
					if err != nil {
						return err
					}
					expected, err := readReceivedProjection(tx, row.ID)
					if err != nil {
						return err
					}
					check = receivedCheck(&row, expected, previous)
					return nil
				}, &check)
				var unknown *share.CommitUnknownError
				if !errors.As(err, &unknown) || unknown.Observed != share.CommitObservedPrevious ||
					fault.commits.Load() != 1 || fault.writes.Load() != 0 {
					t.Fatalf("same durable projection: %v, commits=%d, recovery writes=%d", err, fault.commits.Load(), fault.writes.Load())
				}
			})
		}
	})
}
