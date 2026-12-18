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

package sql

import (
	"context"
	"fmt"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type contactMatches struct {
	active, retired []*OcmRemoteUser
}

// A collated index can also return neighbors of either opaque ID.
func matchingContacts(db *gorm.DB, local, remote *userpb.UserId) (contactMatches, error) {
	var matches contactMatches
	var rows []OcmRemoteUser
	if err := db.Where("initiator = ? AND opaque_user_id = ?", local.GetOpaqueId(), remote.GetOpaqueId()).Find(&rows).Error; err != nil {
		return matches, err
	}
	for i := range rows {
		row := &rows[i]
		if row.Initiator != local.GetOpaqueId() || row.OpaqueUserID != remote.GetOpaqueId() {
			continue
		}
		if row.Idp != remote.GetIdp() && !invite.SameRemoteUser(row.toCS3User().GetId(), remote) {
			continue
		}
		if row.DeletedAt.Valid {
			matches.retired = append(matches.retired, row)
		} else {
			matches.active = append(matches.active, row)
		}
	}
	return matches, nil
}

func (c contactMatches) uniqueActive() (*OcmRemoteUser, error) {
	switch len(c.active) {
	case 0:
		return nil, nil
	case 1:
		return c.active[0], nil
	default:
		return nil, invite.ErrAmbiguousContact
	}
}

func (c contactMatches) localContact(provider string) (*OcmRemoteUser, error) {
	// The unique index permits at most one exact spelling.
	for _, row := range c.active {
		if row.Idp == provider {
			return row, nil
		}
	}
	// A repeated unlink must not fall through to a surviving alias.
	for _, row := range c.retired {
		if row.Idp == provider {
			return nil, nil
		}
	}
	return c.uniqueActive()
}

func findContact(db *gorm.DB, local, remote *userpb.UserId) (*OcmRemoteUser, error) {
	matches, err := matchingContacts(db, local, remote)
	if err != nil {
		return nil, err
	}
	return matches.uniqueActive()
}

func (u *OcmRemoteUser) owner() (*userpb.UserId, error) {
	if len(u.LocalPrincipal) == 0 {
		return nil, nil
	}
	owner := &userpb.UserId{}
	if err := proto.Unmarshal(u.LocalPrincipal, owner); err != nil || owner.GetOpaqueId() != u.Initiator {
		return nil, errtypes.PermissionDenied("invalid contact owner binding")
	}
	return owner, nil
}

func (u *OcmRemoteUser) checkOwner(local *userpb.UserId) error {
	owner, err := u.owner()
	if err != nil {
		return err
	}
	return invite.CheckContactOwner(local, owner)
}

func (m *mgr) GetContactIdentity(ctx context.Context, local, remote *userpb.UserId) (*userpb.UserId, error) {
	if err := invite.ValidatePair(local, remote); err != nil {
		return nil, err
	}
	row, err := findContact(m.db.WithContext(ctx), local, remote)
	if err != nil || row == nil {
		return nil, err
	}
	owner, err := row.owner()
	if err == nil && owner == nil {
		return nil, invite.ErrContactOwnerUnbound
	}
	return owner, err
}

func (m *mgr) DeleteRemoteUser(ctx context.Context, local, remote *userpb.UserId) error {
	_, err := m.DeleteLocalContact(ctx, local, remote)
	return err
}

func (m *mgr) DeleteLocalContact(ctx context.Context, local, remote *userpb.UserId) (*invite.RemoteUserRemoval, error) {
	return m.deleteContact(ctx, local, remote, true)
}

func (m *mgr) DeleteRemoteUserWithReceipt(ctx context.Context, local, remote *userpb.UserId) (*invite.RemoteUserRemoval, error) {
	return m.deleteContact(ctx, local, remote, false)
}

func (m *mgr) deleteContact(ctx context.Context, local, remote *userpb.UserId, localRequest bool) (*invite.RemoteUserRemoval, error) {
	if err := invite.ValidateUserID(local, "initiator id"); err != nil {
		return nil, err
	}
	if err := invite.ValidateUserID(remote, "remote user id"); err != nil {
		return nil, err
	}
	tx := m.db.WithContext(ctx).Begin()
	if tx.Error != nil {
		return nil, tx.Error
	}
	defer tx.Rollback()
	query := tx.Clauses(clause.Locking{Strength: "UPDATE"})
	if localRequest {
		query = query.Unscoped()
	}
	matches, err := matchingContacts(query, local, remote)
	if err != nil {
		return nil, err
	}
	var row *OcmRemoteUser
	if localRequest {
		row, err = matches.localContact(remote.GetIdp())
	} else {
		row, err = matches.uniqueActive()
	}
	if err != nil {
		return nil, err
	}
	receipt := &invite.RemoteUserRemoval{Initiator: local}
	if row == nil {
		return receipt, nil
	}
	if err := row.checkOwner(local); err != nil {
		return nil, err
	}
	result := tx.Delete(row)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected != 1 {
		return nil, errtypes.InternalError("contact deletion did not select one row")
	}
	if err := tx.Commit().Error; err != nil {
		return nil, fmt.Errorf("%w: contact delete was not acknowledged", invite.ErrContactCommitUnknown)
	}
	receipt.Changed = true
	receipt.PairStillActive = len(matches.active) > 1
	return receipt, nil
}
