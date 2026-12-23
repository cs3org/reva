// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
	"time"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	model "github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
	"github.com/go-sql-driver/mysql"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// transact runs fn again if MySQL rolled it back because of a deadlock (1213)
// or a lock timeout (1205).
func (m *mgr) transact(ctx context.Context, fn func(tx *gorm.DB) error) error {
	for attempt := 1; ; attempt++ {
		err := m.db.WithContext(ctx).Transaction(fn)
		var my *mysql.MySQLError
		if !errors.As(err, &my) || (my.Number != 1213 && my.Number != 1205) || attempt == 4 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(attempt) * 10 * time.Millisecond):
		}
	}
}

// lockGrant locks and returns the active shares of g.
func lockGrant(tx *gorm.DB, g *share.Grant) ([]model.OcmReceivedShare, error) {
	origin, err := providerdomain.CanonicalOCMHost(g.Origin)
	if err != nil || g.RemoteShareID == "" {
		return nil, share.ErrInvalidGrant
	}
	var rows, active []model.OcmReceivedShare
	if err := lockRow(tx, &model.OcmReceivedShare{}, "remote_share_id = ?", g.RemoteShareID); err != nil {
		return nil, err
	}
	if err := tx.Where("remote_share_id = ?", g.RemoteShareID).Find(&rows).Error; err != nil {
		return nil, err
	}
	now := time.Now()
	for _, row := range rows {
		// The database can ignore case and trailing spaces. The share belongs
		// to the host of its sender, the owner can be on another one.
		_, host, err := providerdomain.ParseOCMAddress(row.Initiator)
		if err != nil || host != origin || row.RemoteShareID != g.RemoteShareID {
			continue
		}
		if row.Expiration.Valid && !row.Expiration.V.After(now) {
			continue
		}
		// Nextcloud can call a folder a file, so only embedded shares are told apart.
		if (row.ItemType == model.ItemTypeEmbedded) != (g.ResourceType == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED) {
			continue
		}
		if g.RecipientType != ocm.RecipientType_RECIPIENT_TYPE_INVALID && row.RecipientType != convertFromCS3OCMShareType(g.RecipientType) {
			continue
		}
		active = append(active, row)
	}
	return active, nil
}

// WithdrawReceivedGrant deletes the shares and their protocols. A share that is
// still being copied goes too, but the copy isn't stopped.
func (m *mgr) WithdrawReceivedGrant(ctx context.Context, g *share.Grant) (bool, error) {
	var changed bool
	err := m.transact(ctx, func(tx *gorm.DB) error {
		changed = false
		rows, err := lockGrant(tx, g)
		if err != nil || len(rows) == 0 {
			return err
		}
		ids := make([]uint, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		if err := tx.Unscoped().Where("ocm_received_share_id IN ?", ids).Delete(&model.OcmReceivedShareProtocol{}).Error; err != nil {
			return err
		}
		changed = true
		return tx.Unscoped().Where("id IN ?", ids).Delete(&model.OcmReceivedShare{}).Error
	})
	return changed && err == nil, err
}

// ChangeReceivedWebDAVPermissions replaces the rights of the shares, also those
// of their web app: a provider announces one list for both.
func (m *mgr) ChangeReceivedWebDAVPermissions(ctx context.Context, g *share.Grant, p *ocm.SharePermissions) (bool, error) {
	exact := exactWebDAVMask(p.GetPermissions(), p.GetReshare())
	if !proto.Equal(p, webdavPermissions(exact)) {
		return false, errtypes.NotSupported("WebDAV permissions cannot be stored exactly")
	}
	webapp := webappPermissionsToModel(p.Permissions)
	if p.Reshare {
		webapp |= model.OcmPermissionShare
	}
	var changed bool
	err := m.transact(ctx, func(tx *gorm.DB) error {
		changed = false
		rows, err := lockGrant(tx, g)
		if err != nil {
			return err
		}
		for _, row := range rows {
			var protocols []model.OcmReceivedShareProtocol
			if err := tx.Where("ocm_received_share_id = ?", row.ID).Find(&protocols).Error; err != nil {
				return err
			}
			// CS3 has one right for uploading a new file and overwriting one.
			// In a shared file only the second exists.
			create, update := exact&model.OcmPermissionCreate != 0, exact&model.OcmPermissionWrite != 0
			if create != update && (create || row.ItemType != model.ItemTypeFile) {
				return errtypes.NotSupported("create and update rights of a folder must be the same")
			}
			for _, protocol := range protocols {
				mask := webapp
				switch protocol.Type {
				case model.WebDAVProtocol:
					mask = webdavMask(exact, protocol.Permissions, webdavPermissionsToModel(p.Permissions))
				case model.WebappProtocol:
				default:
					return errtypes.NotSupported("permission change of an embedded share")
				}
				if mask == protocol.Permissions {
					continue
				}
				if err := tx.Model(&protocol).Update("permissions", mask).Error; err != nil {
					return err
				}
				if err := tx.Model(&row).Update("mtime", time.Now().Unix()).Error; err != nil {
					return err
				}
				changed = true
			}
		}
		return nil
	})
	return changed && err == nil, err
}
