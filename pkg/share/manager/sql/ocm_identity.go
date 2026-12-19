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

// On MySQL, writers lock the rows they change with FOR UPDATE. Grant reads
// order each candidate set by ID. On SQLite every transaction takes the write lock
// when it begins (BEGIN IMMEDIATE).

import (
	"bytes"
	"cmp"
	"context"
	dbsql "database/sql"
	"database/sql/driver"
	"errors"
	"slices"
	"strings"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	model "github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
	"github.com/go-sql-driver/mysql"
	"google.golang.org/protobuf/proto"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// maxTransactionAttempts bounds the retries of a transaction that failed on
// a retryable lock conflict.
const maxTransactionAttempts = 4

// recoveryTimeout bounds the read that follows an unacknowledged commit.
const recoveryTimeout = 10 * time.Second

// retryable reports lock conflicts that roll the transaction back without
// changing anything, so running it again is safe.
func retryable(err error) bool {
	var my *mysql.MySQLError
	if errors.As(err, &my) {
		return my.Number == 1213 || my.Number == 1205 // deadlock, lock wait timeout
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked")
}

// commitCheck is what an attempt expects to be durable, captured before its
// commit, with the identifiers logged when the commit is not acknowledged.
// The transaction function rebuilds it on every attempt.
type commitCheck struct {
	shareID    uint
	grantKey   string
	generation uint64
	// observe reads, outside the failed transaction, which projection is durable.
	observe func(db *gorm.DB) (share.CommitObservation, error)
}

// transact runs fn in one transaction. fn must rebuild any result and check
// it returns on every attempt. A failure before the commit rolled the
// transaction back, so a retryable one runs it again. A failed commit is
// never run again: it returns a *share.CommitUnknownError.
func (m *mgr) transact(ctx context.Context, op string, fn func(tx *gorm.DB) error, check *commitCheck) error {
	for attempt := 1; ; attempt++ {
		committing, err := m.attempt(ctx, fn)
		if committing {
			return m.reconcileCommit(ctx, op, check, err)
		}
		if err == nil || !retryable(err) || attempt == maxTransactionAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(attempt) * 10 * time.Millisecond):
		}
	}
}

// attempt runs fn once. committing is true when the commit itself failed.
func (m *mgr) attempt(ctx context.Context, fn func(tx *gorm.DB) error) (committing bool, err error) {
	tx := m.db.WithContext(ctx).Begin()
	if tx.Error != nil {
		return false, tx.Error
	}
	done := false
	defer func() {
		if !done {
			tx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return false, err
	}
	done = true
	if err := tx.Commit().Error; err != nil {
		return true, err
	}
	return false, nil
}

// receivedProjection is the durable state of a received share: its row and
// protocols, without the bookkeeping times that gorm writes.
type receivedProjection struct {
	row       model.OcmReceivedShare
	protocols []model.OcmReceivedShareProtocol
}

// readReceivedProjection returns nil for an absent share.
func readReceivedProjection(tx *gorm.DB, id uint) (*receivedProjection, error) {
	var p receivedProjection
	err := tx.Where("id = ?", id).Take(&p.row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Where("ocm_received_share_id = ?", id).Order("id").Find(&p.protocols).Error; err != nil {
		return nil, err
	}
	return &p, nil
}

func (p *receivedProjection) equal(q *receivedProjection) bool {
	if p == nil || q == nil {
		return p == q
	}
	a, b := p.row, q.row
	if a.ID != b.ID || a.RecipientUserType != b.RecipientUserType || !equalOptionalString(a.GrantKey, b.GrantKey) || a.RemoteShareID != b.RemoteShareID || a.Name != b.Name ||
		a.ItemType != b.ItemType || a.ShareWith != b.ShareWith || a.ShareWithIdp != b.ShareWithIdp ||
		a.ShareWithTenant != b.ShareWithTenant || a.Owner != b.Owner || a.Initiator != b.Initiator ||
		a.Ctime != b.Ctime || a.Mtime != b.Mtime || !equalNullTime(a.Expiration, b.Expiration) ||
		a.RecipientType != b.RecipientType || a.State != b.State || a.Alias != b.Alias || a.Hidden != b.Hidden ||
		a.TransferGeneration != b.TransferGeneration || !equalOptionalString(a.TransferAttempt, b.TransferAttempt) || a.DeletedAt.Valid != b.DeletedAt.Valid ||
		len(p.protocols) != len(q.protocols) {
		return false
	}
	for i := range p.protocols {
		x, y := p.protocols[i], q.protocols[i]
		if x.ID != y.ID || x.Type != y.Type || x.Uri != y.Uri || x.SharedSecret != y.SharedSecret ||
			x.Permissions != y.Permissions || x.AccessTypes != y.AccessTypes || !bytes.Equal(x.Payload, y.Payload) ||
			!bytes.Equal(x.Requirements, y.Requirements) || !bytes.Equal(x.Targets, y.Targets) ||
			x.AppIconHint != y.AppIconHint || !bytes.Equal(x.Apps, y.Apps) {
			return false
		}
	}
	return true
}

func equalOptionalString(a, b *string) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func equalNullTime(a, b datatypes.NullTime) bool {
	return a.Valid == b.Valid && (!a.Valid || a.V.Equal(b.V))
}

// Ordinary SQLite reads need one snapshot without reserving the writer
// lock that the manager's default BEGIN IMMEDIATE would take.
func readReceivedTx(db *gorm.DB, read func(*gorm.DB) error) error {
	if db.Dialector.Name() != "sqlite" {
		return observeTx(db, read)
	}
	return db.Connection(func(tx *gorm.DB) (err error) {
		conn := tx.Statement.ConnPool.(*dbsql.Conn)
		// Cancellation may interrupt the queries, but must not strand a
		// transaction on the pooled connection.
		ctx := context.WithoutCancel(tx.Statement.Context)
		if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
			return err
		}
		defer func() {
			if _, rollbackErr := conn.ExecContext(ctx, "ROLLBACK"); rollbackErr != nil {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				err = errors.Join(err, rollbackErr)
			}
		}()
		return read(tx.Session(&gorm.Session{NewDB: true}))
	})
}

// observeTx runs every query of one observation in a single read-only
// transaction. MySQL gets an explicit REPEATABLE READ snapshot whatever the
// session default; on SQLite the immediate transaction keeps writers out.
func observeTx(db *gorm.DB, read func(tx *gorm.DB) error) error {
	if db.Dialector.Name() == "mysql" {
		return db.Transaction(read, &dbsql.TxOptions{Isolation: dbsql.LevelRepeatableRead, ReadOnly: true})
	}
	return db.Transaction(read)
}

// observeReceived reads one received share on a fresh snapshot and compares
// it with the projections captured by the failed attempt. A nil expected
// projection means the attempt changed nothing; a nil previous one means
// the share did not exist.
func observeReceived(db *gorm.DB, id uint, expected, previous *receivedProjection) (share.CommitObservation, error) {
	var got *receivedProjection
	if err := observeTx(db, func(tx *gorm.DB) error {
		var err error
		got, err = readReceivedProjection(tx, id)
		return err
	}); err != nil {
		return "", err
	}
	switch {
	case got.equal(previous):
		return share.CommitObservedPrevious, nil
	case expected != nil && got.equal(expected):
		return share.CommitObservedRequested, nil
	}
	return share.CommitObservedOther, nil
}

func (m *mgr) reconcileCommit(ctx context.Context, op string, check *commitCheck, commitErr error) error {
	observed := share.CommitObservedUnread
	if check != nil && check.observe != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryTimeout)
		defer cancel()
		if o, err := check.observe(m.db.WithContext(rctx)); err == nil {
			observed = o
		}
	}
	e := appctx.GetLogger(ctx).Error().Err(commitErr).Str("operation", op).Str("observed", string(observed))
	if check != nil {
		if check.shareID != 0 {
			e = e.Uint("share_id", check.shareID)
		}
		if check.grantKey != "" {
			e = e.Str("grant_key", check.grantKey)
		}
		if check.generation != 0 {
			e = e.Uint64("transfer_generation", check.generation)
		}
	}
	e.Msg("OCM share commit was not acknowledged; no receipt is returned")
	return &share.CommitUnknownError{Observed: observed}
}

// grantOrigin returns the canonical origin of a received share: the host of
// its original sender, never of its owner. The raw address is validated
// before any normalization could hide a scheme or another invalid part.
func grantOrigin(creator string) (string, bool) {
	_, host, err := providerdomain.ParseOCMAddress(creator)
	if err != nil {
		return "", false
	}
	origin, err := share.CanonicalGrantOrigin(host)
	if err != nil {
		return "", false
	}
	return origin, true
}

type receivedGrantScope uint8

const (
	keyedGrant receivedGrantScope = iota
	withdrawalGrant
)

// lockReceivedGrant locks active grant projections against local lifecycle
// writers. Only withdrawal can use a historical sender without a grant key.
func lockReceivedGrant(tx *gorm.DB, grant *share.GrantWithdrawal, scope receivedGrantScope) ([]model.OcmReceivedShare, string, error) {
	if grant == nil {
		return nil, "", share.ErrInvalidGrantIdentity
	}
	origin, err := share.CanonicalGrantOrigin(grant.Origin)
	if err != nil {
		return nil, "", err
	}
	key, err := share.GrantKey(origin, grant.RemoteShareID)
	if err != nil {
		return nil, "", err
	}
	switch grant.ResourceType {
	case ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
		ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER,
		ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED:
	default:
		return nil, "", share.ErrInvalidGrantIdentity
	}
	recipient := convertFromCS3OCMShareType(grant.RecipientType)
	if grant.RecipientType != ocm.RecipientType_RECIPIENT_TYPE_INVALID && recipient < 0 {
		return nil, "", share.ErrInvalidGrantIdentity
	}
	var rows []model.OcmReceivedShare
	if err := forUpdate(tx).Where("grant_key = ?", key).Order("id").Find(&rows).Error; err != nil {
		return nil, "", err
	}
	if scope == withdrawalGrant {
		// Keep the identity reads separate so SQLite can use their indexes
		// on a fresh schema without planner statistics.
		var legacy []model.OcmReceivedShare
		if err := forUpdate(tx).Where("remote_share_id = ? AND grant_key IS NULL", grant.RemoteShareID).
			Order("id").Find(&legacy).Error; err != nil {
			return nil, "", err
		}
		rows = append(rows, legacy...)
		slices.SortFunc(rows, func(a, b model.OcmReceivedShare) int { return cmp.Compare(a.ID, b.ID) })
	}
	cutoff := time.Now()
	selected := rows[:0]
	for _, row := range rows {
		storedOrigin, ok := grantOrigin(row.Initiator)
		matches := ok && storedOrigin == origin && row.RemoteShareID == grant.RemoteShareID
		if row.GrantKey == nil && scope == withdrawalGrant {
			if !matches {
				continue
			}
		} else if !matches || row.GrantKey == nil || *row.GrantKey != key || row.ShareWith == "" {
			return nil, "", share.ErrGrantIdentityMismatch
		}
		if row.Expiration.Valid && !row.Expiration.V.After(cutoff) {
			continue
		}
		if row.ItemType != convertFromCS3ResourceType(grant.ResourceType) ||
			(grant.RecipientType != ocm.RecipientType_RECIPIENT_TYPE_INVALID && row.RecipientType != recipient) {
			return nil, key, nil
		}
		selected = append(selected, row)
	}
	return selected, key, nil
}

func receivedEventRecipient(row model.OcmReceivedShare) *userpb.UserId {
	return &userpb.UserId{
		OpaqueId: row.ShareWith,
		Idp:      row.ShareWithIdp,
		Type:     userpb.UserType(row.RecipientUserType),
		TenantId: row.ShareWithTenant,
	}
}

// WithdrawReceivedGrant physically deletes matching unexpired projections and their protocols.
func (m *mgr) WithdrawReceivedGrant(ctx context.Context, grant *share.GrantWithdrawal) (*share.GrantWithdrawalReceipt, error) {
	var receipt share.GrantWithdrawalReceipt
	var check commitCheck
	err := m.transact(ctx, "withdraw_grant", func(tx *gorm.DB) error {
		receipt = share.GrantWithdrawalReceipt{}
		check = commitCheck{}
		rows, key, err := lockReceivedGrant(tx, grant, withdrawalGrant)
		if err != nil || len(rows) == 0 {
			return err
		}
		// Files and folders can also carry the embedded protocol.
		for _, row := range rows {
			if row.State == model.OcmShareStateTransferring {
				return share.ErrTransferInProgress
			}
		}
		ids := make([]uint, 0, len(rows))
		userFileOrFolder := grant.ResourceType == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE ||
			grant.ResourceType == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER
		for _, row := range rows {
			ids = append(ids, row.ID)
			if userFileOrFolder && row.RecipientType == model.OcmShareTypeUser {
				receipt.Recipients = append(receipt.Recipients, receivedEventRecipient(row))
			}
		}
		if err := tx.Unscoped().Where("ocm_received_share_id IN ?", ids).Delete(&model.OcmReceivedShareProtocol{}).Error; err != nil {
			return err
		}
		result := tx.Unscoped().Where("id IN ?", ids).Delete(&model.OcmReceivedShare{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(ids)) {
			return share.ErrShareNotFound
		}
		check = commitCheck{grantKey: key, observe: func(db *gorm.DB) (share.CommitObservation, error) {
			return observeDeleted(db, ids)
		}}
		receipt.Changed = true
		return nil
	}, &check)
	if err != nil {
		return nil, err
	}
	return &receipt, nil
}

func observeDeleted(db *gorm.DB, ids []uint) (share.CommitObservation, error) {
	var rows, children int64
	err := observeTx(db, func(tx *gorm.DB) error {
		if err := tx.Unscoped().Model(&model.OcmReceivedShare{}).Where("id IN ?", ids).Count(&rows).Error; err != nil {
			return err
		}
		return tx.Unscoped().Model(&model.OcmReceivedShareProtocol{}).Where("ocm_received_share_id IN ?", ids).Count(&children).Error
	})
	if err != nil {
		return share.CommitObservedUnread, err
	}
	if rows == 0 && children == 0 {
		return share.CommitObservedRequested, nil
	}
	return share.CommitObservedOther, nil
}

// UpdateReceivedGrantPermissions replaces stored WebDAV masks directly.
// Mapping wire permissions is outside this storage primitive.
func (m *mgr) UpdateReceivedGrantPermissions(ctx context.Context, grant *share.GrantWithdrawal, webdav *model.OcmPermissions) (bool, error) {
	receipt, err := m.updateReceivedGrantPermissions(ctx, grant, webdav, false)
	return receipt != nil && receipt.Changed, err
}

func (m *mgr) ChangeReceivedWebDAVPermissions(ctx context.Context, grant *share.GrantWithdrawal, snapshot *ocm.SharePermissions) (*share.ReceivedGrantChangeReceipt, error) {
	if snapshot == nil || grant == nil {
		return nil, share.ErrInvalidGrantIdentity
	}
	p := snapshot.GetPermissions()
	mask := exactWebDAVMask(p, snapshot.GetReshare())
	if p == nil {
		snapshot = proto.CloneOf(snapshot)
		snapshot.Permissions = &provider.ResourcePermissions{}
	}
	if !proto.Equal(snapshot, receivedWebDAVPermissions(mask)) {
		return nil, errtypes.NotSupported("WebDAV permission snapshot is not representable")
	}
	return m.updateReceivedGrantPermissions(ctx, grant, &mask, true)
}

func (m *mgr) updateReceivedGrantPermissions(ctx context.Context, grant *share.GrantWithdrawal, webdav *model.OcmPermissions, onlyWebDAV bool) (*share.ReceivedGrantChangeReceipt, error) {
	if webdav == nil {
		return nil, share.ErrInvalidGrantIdentity
	}
	var receipt share.ReceivedGrantChangeReceipt
	var check commitCheck
	err := m.transact(ctx, "update_received_grant_permissions", func(tx *gorm.DB) error {
		receipt = share.ReceivedGrantChangeReceipt{}
		check = commitCheck{}
		rows, key, err := lockReceivedGrant(tx, grant, keyedGrant)
		if err != nil || len(rows) == 0 {
			return err
		}
		expected := make([]*receivedProjection, 0, len(rows))
		for _, row := range rows {
			projection, err := readReceivedProjection(tx, row.ID)
			if err != nil {
				return err
			}
			if projection == nil {
				return share.ErrShareNotFound
			}
			if onlyWebDAV {
				if !slices.ContainsFunc(projection.protocols, func(protocol model.OcmReceivedShareProtocol) bool {
					return protocol.Type == model.WebDAVProtocol
				}) {
					return share.ErrReceivedGrantWithoutWebDAV
				}
				if row.RecipientType != model.OcmShareTypeUser || len(projection.protocols) != 1 {
					return errtypes.NotSupported("permission change requires an unambiguous user WebDAV grant")
				}
				requested := receivedWebDAVPermissions(*webdav)
				p := requested.GetPermissions()
				kind := convertToCS3SharedResourceType(row.ItemType)
				if !share.WebDAVUploadRepresentable(kind, p.GetCreateContainer(), p.GetInitiateFileUpload()) {
					return errtypes.NotSupported("asymmetric WebDAV file upload permissions")
				}
				// Preserve native role rights only when the notification
				// repeats the role's complete canonical wire snapshot.
				stored := projection.protocols[0].Permissions
				if stored&model.OcmPermissionExactWebDAV == 0 {
					role := webdavPermissionsFromModel(stored)
					names := share.WebDAVPermissionNames(role, role.GetAddGrant())
					canonical, err := share.ParseWebDAVPermissionsForResource(kind, names)
					if err == nil && proto.Equal(canonical, requested) {
						expected = append(expected, projection)
						continue
					}
				}
			}
			var rowChanged bool
			if err := replaceReceivedPermissions(tx, projection, webdav, &rowChanged); err != nil {
				return err
			}
			if rowChanged {
				if now := uint64(time.Now().Unix()); now > row.Mtime {
					result := tx.Model(&row).Update("mtime", now)
					if result.Error != nil {
						return result.Error
					}
					if result.RowsAffected != 1 {
						return share.ErrGrantIdentityMismatch
					}
					projection.row.Mtime = now
				}
				receipt.Changed = true
				if onlyWebDAV {
					receipt.Recipients = append(receipt.Recipients, receivedEventRecipient(row))
				}
			}
			expected = append(expected, projection)
		}
		if receipt.Changed {
			check = commitCheck{grantKey: key, observe: func(db *gorm.DB) (share.CommitObservation, error) {
				return observePermissionUpdate(db, expected)
			}}
		}
		return nil
	}, &check)
	if err != nil {
		return nil, err
	}
	return &receipt, nil
}

func replaceReceivedPermissions(tx *gorm.DB, p *receivedProjection, webdav *model.OcmPermissions, changed *bool) error {
	davFound := false
	for i := range p.protocols {
		protocol := &p.protocols[i]
		if protocol.Type != model.WebDAVProtocol {
			continue
		}
		davFound = true
		if protocol.Permissions == *webdav {
			continue
		}
		result := tx.Model(protocol).Update("permissions", *webdav)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return share.ErrGrantIdentityMismatch
		}
		protocol.Permissions = *webdav
		*changed = true
	}
	if !davFound {
		return share.ErrGrantIdentityMismatch
	}
	return nil
}

func observePermissionUpdate(db *gorm.DB, expected []*receivedProjection) (share.CommitObservation, error) {
	result := share.CommitObservedRequested
	err := observeTx(db, func(tx *gorm.DB) error {
		for _, want := range expected {
			got, err := readReceivedProjection(tx, want.row.ID)
			if err != nil {
				return err
			}
			if !got.equal(want) {
				result = share.CommitObservedOther
				break
			}
		}
		return nil
	})
	return result, err
}
