// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sql

import (
	"context"
	dbsql "database/sql"
	"errors"
	"sync/atomic"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

type contactCommitFault struct {
	*dbsql.DB
	commit   bool
	attempts atomic.Int32
}

func (p *contactCommitFault) BeginTx(ctx context.Context, opts *dbsql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &contactFaultTx{Tx: tx, fault: p}, nil
}

type contactFaultTx struct {
	*dbsql.Tx
	fault *contactCommitFault
}

func (t *contactFaultTx) Commit() error {
	t.fault.attempts.Add(1)
	if t.fault.commit {
		if err := t.Tx.Commit(); err != nil {
			return err
		}
	} else {
		if err := t.Tx.Rollback(); err != nil {
			return err
		}
	}
	return errors.New("injected lost commit acknowledgement")
}

func TestContactCommitUnknownDoesNotFabricateReceiptOrRetry(t *testing.T) {
	forEachContactDialect(t, func(t *testing.T, repo invite.Repository, _ string) {
		m := repo.(*mgr)
		for _, tc := range []struct {
			name         string
			commit       bool
			providerless bool
		}{
			{"committed", true, false}, {"rolled back", false, false},
			{"providerless committed", true, true}, {"providerless rolled back", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := context.Background()
				owner := &userpb.UserId{OpaqueId: "alice-" + tc.name, Idp: "directory", Type: userpb.UserType_USER_TYPE_PRIMARY}
				remote := &userpb.UserId{OpaqueId: "bob", Idp: "remote.example.org", Type: userpb.UserType_USER_TYPE_FEDERATED}
				remove := m.DeleteRemoteUserWithReceipt
				if tc.providerless {
					remote.Idp = ""
				}
				want := &userpb.User{Id: remote, DisplayName: "Bob", Mail: "bob@remote.example.org"}
				if err := repo.AddRemoteUser(ctx, owner, proto.CloneOf(want)); err != nil {
					t.Fatal(err)
				}
				db, err := m.db.DB()
				if err != nil {
					t.Fatal(err)
				}
				fault := &contactCommitFault{DB: db, commit: tc.commit}
				original := m.db.Statement.ConnPool
				m.db.Statement.ConnPool = fault
				receipt, err := remove(ctx, owner, remote)
				m.db.Statement.ConnPool = original
				if receipt != nil || !errors.Is(err, invite.ErrContactCommitUnknown) || fault.attempts.Load() != 1 {
					t.Fatalf("receipt %v, error %v, commits %d", receipt, err, fault.attempts.Load())
				}
				// Check durable state through a separate pool after the lost acknowledgement.
				reopened, err := gorm.Open(m.db.Dialector)
				if err != nil {
					t.Fatal(err)
				}
				pool, err := reopened.DB()
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				reader := &mgr{c: m.c, db: reopened}
				got, readErr := reader.GetRemoteUser(ctx, owner, remote)
				if tc.commit {
					if _, ok := readErr.(errtypes.NotFound); !ok || got != nil {
						t.Fatalf("committed delete: got %v, %v, want nil and errtypes.NotFound", got, readErr)
					}
				} else if readErr != nil || !proto.Equal(got, want) {
					t.Fatalf("rolled back delete: got %v, %v, want %v", got, readErr, want)
				}
			})
		}
	})
}
