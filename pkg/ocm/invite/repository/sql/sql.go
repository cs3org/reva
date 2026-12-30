// Copyright 2018-2024 CERN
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
	"database/sql"
	"fmt"
	stdlog "log"
	"os"
	"strings"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/cmd/revad/pkg/config"
	"github.com/cs3org/reva/v3/pkg/appctx"
	conversions "github.com/cs3org/reva/v3/pkg/cbox/utils"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	"github.com/cs3org/reva/v3/pkg/ocm/invite/repository/registry"
	"github.com/cs3org/reva/v3/pkg/sharedconf"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	"github.com/pkg/errors"
	"gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// This module implements the invite.Repository interface using gorm.
//
// The OCM Invitation tokens are saved in the table:
//     ocm_tokens(*token*, initiator, expiration, description)
//
// The OCM remote users are saved in the table:
//     ocm_remote_users(*initiator*, *opaque_user_id*, *idp*, email, display_name)

func init() {
	registry.Register("sql", New)
}

type mgr struct {
	c  *Config
	db *gorm.DB
}

type Config struct {
	config.Database `mapstructure:",squash"`
	GatewaySvc      string `mapstructure:"gatewaysvc"`
}

func (c *Config) ApplyDefaults() {
	c.GatewaySvc = sharedconf.GetGatewaySVC(c.GatewaySvc)
	c.Database = sharedconf.GetDBInfo(c.Database)
}

// OcmToken is the gorm model for the ocm_tokens table.
type OcmToken struct {
	gorm.Model
	Token       string `gorm:"size:255;uniqueIndex:i_ocmtoken_token"`
	Initiator   string `gorm:"size:255;index:i_ocmtoken_initiator"`
	Expiration  time.Time
	Description string `gorm:"size:255"`
}

// OcmRemoteUser is the gorm model for the ocm_remote_users table.
//
// The i_ocmremoteuser_unique index enforces a single row per
// (initiator, opaque_user_id, idp). A soft-deleted row keeps occupying that
// index, so AddRemoteUser revives it rather than inserting a duplicate.
type OcmRemoteUser struct {
	gorm.Model
	Initiator    string `gorm:"size:255;index:i_ocmremoteuser_initiator;uniqueIndex:i_ocmremoteuser_unique"`
	OpaqueUserID string `gorm:"size:255;uniqueIndex:i_ocmremoteuser_unique"`
	Idp          string `gorm:"size:255;uniqueIndex:i_ocmremoteuser_unique"`
	Email        string `gorm:"size:255"`
	DisplayName  string `gorm:"size:255"`
}

// Keep the indexed comparisons. HEX makes lookups compare bytes on databases
// whose collation ignores case, accents or trailing spaces. It does not change
// i_ocmremoteuser_unique: on MySQL, storing contacts that differ only in those
// needs a binary NO PAD collation on the key columns.
const (
	byInitiator = "initiator = @initiator AND HEX(initiator) = HEX(@initiator)"
	byOpaqueID  = "opaque_user_id = @opaque AND HEX(opaque_user_id) = HEX(@opaque)"
	byRemoteID  = byOpaqueID + " AND idp = @idp AND HEX(idp) = HEX(@idp)"
)

// New creates a sql repository for ocm tokens and users.
func New(ctx context.Context, m map[string]any) (invite.Repository, error) {
	var c Config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}
	c.ApplyDefaults()

	var db *gorm.DB
	var err error
	switch c.Engine {
	case "sqlite":
		db, err = gorm.Open(sqlite.Open(c.DBName), &gorm.Config{})
	case "mysql":
		dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true", c.DBUsername, c.DBPassword, c.DBHost, c.DBPort, c.DBName)
		db, err = gorm.Open(mysql.Open(dsn), &gorm.Config{})
	default: // default is mysql
		dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true", c.DBUsername, c.DBPassword, c.DBHost, c.DBPort, c.DBName)
		db, err = gorm.Open(mysql.Open(dsn), &gorm.Config{})
	}
	if err != nil {
		return nil, errors.Wrap(err, "sql: error opening connection to database using engine "+c.Engine)
	}

	// gorm's default logger, but without the values, which can be secrets.
	db.Logger = logger.New(stdlog.New(os.Stdout, "\r\n", stdlog.LstdFlags), logger.Config{
		SlowThreshold: 200 * time.Millisecond, LogLevel: logger.Warn, Colorful: true, ParameterizedQueries: true,
	})

	// Migrate schemas
	if err := db.AutoMigrate(&OcmToken{}, &OcmRemoteUser{}); err != nil {
		return nil, errors.Wrap(err, "sql: failed to migrate ocm invite schemas")
	}

	return &mgr{
		c:  &c,
		db: db,
	}, nil
}

func timestampToTime(t *types.Timestamp) time.Time {
	return time.Unix(int64(t.Seconds), int64(t.Nanos))
}

// AddToken stores the token in the repository.
func (m *mgr) AddToken(ctx context.Context, token *invitepb.InviteToken) error {
	if err := invite.ValidateInviteToken(token); err != nil {
		return err
	}
	if token.Expiration == nil {
		return errtypes.NotSupported("non-expiring invitations are not supported by the sql repository")
	}

	t := &OcmToken{
		Token:       token.Token,
		Initiator:   conversions.FormatUserID(token.UserId),
		Expiration:  timestampToTime(token.Expiration),
		Description: token.Description,
	}
	return m.db.WithContext(ctx).Create(t).Error
}

func convertToInviteToken(t *OcmToken) *invitepb.InviteToken {
	return &invitepb.InviteToken{
		Token:  t.Token,
		UserId: conversions.MakeUserID(t.Initiator),
		Expiration: &types.Timestamp{
			Seconds: uint64(t.Expiration.Unix()),
		},
		Description: t.Description,
	}
}

// GetToken gets the token from the repository.
func (m *mgr) GetToken(ctx context.Context, token string) (*invitepb.InviteToken, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errtypes.BadRequest("blank token")
	}

	var t OcmToken
	res := m.db.WithContext(ctx).Where("token = ?", token).First(&t)
	if res.Error != nil {
		if errors.Is(res.Error, gorm.ErrRecordNotFound) {
			return nil, invite.ErrTokenNotFound
		}
		return nil, res.Error
	}
	converted := convertToInviteToken(&t)
	if invite.ValidateInviteToken(converted) != nil {
		return nil, errtypes.InternalError("stored invite token is malformed")
	}
	return converted, nil
}

// ListTokens gets the valid tokens from the repository (i.e. not expired).
func (m *mgr) ListTokens(ctx context.Context, initiator *userpb.UserId) ([]*invitepb.InviteToken, error) {
	if err := invite.ValidateUserID(initiator, "initiator id"); err != nil {
		return nil, err
	}

	var ts []OcmToken
	res := m.db.WithContext(ctx).
		Where("initiator = ?", conversions.FormatUserID(initiator)).
		Where("expiration > ?", time.Now()).
		Find(&ts)
	if res.Error != nil {
		return nil, res.Error
	}

	log := appctx.GetLogger(ctx)
	tokens := make([]*invitepb.InviteToken, 0, len(ts))
	for i := range ts {
		converted := convertToInviteToken(&ts[i])
		if invite.ValidateInviteToken(converted) != nil {
			log.Warn().Msg("skipping malformed stored invite token")
			continue
		}
		tokens = append(tokens, converted)
	}
	return tokens, nil
}

// AddRemoteUser stores the remote user.
//
// A previously deleted user is soft-deleted, so its row still occupies the
// i_ocmremoteuser_unique index. To let the same user be accepted again we look
// up any existing row (including soft-deleted ones): if it is still active we
// report ErrUserAlreadyAccepted, otherwise we revive it by clearing deleted_at
// and refreshing its details.
func (m *mgr) AddRemoteUser(ctx context.Context, initiator *userpb.UserId, remoteUser *userpb.User) error {
	if err := invite.ValidateUserID(initiator, "initiator id"); err != nil {
		return err
	}
	if err := invite.ValidateRemoteUser(remoteUser); err != nil {
		return err
	}

	u := &OcmRemoteUser{
		Initiator:    initiator.OpaqueId,
		OpaqueUserID: remoteUser.Id.OpaqueId,
		Idp:          strings.ToLower(remoteUser.Id.Idp),
		Email:        remoteUser.Mail,
		DisplayName:  remoteUser.DisplayName,
	}

	return m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing OcmRemoteUser
		err := tx.Unscoped().
			Where(byInitiator, sql.Named("initiator", u.Initiator)).
			Where(byRemoteID, sql.Named("opaque", u.OpaqueUserID), sql.Named("idp", u.Idp)).
			First(&existing).Error

		switch {
		case err == nil:
			if !existing.DeletedAt.Valid {
				// row exists and is not soft-deleted: the user is already accepted.
				return invite.ErrUserAlreadyAccepted
			}
			// revive the soft-deleted row and refresh its details.
			return tx.Unscoped().Model(&existing).Updates(map[string]any{
				"deleted_at":   nil,
				"email":        u.Email,
				"display_name": u.DisplayName,
			}).Error
		case errors.Is(err, gorm.ErrRecordNotFound):
			return tx.Create(u).Error
		default:
			return err
		}
	})
}

func (u *OcmRemoteUser) toCS3User() *userpb.User {
	return &userpb.User{
		Id: &userpb.UserId{
			Idp:      u.Idp,
			OpaqueId: u.OpaqueUserID,
			Type:     userpb.UserType_USER_TYPE_FEDERATED,
		},
		Mail:        u.Email,
		DisplayName: u.DisplayName,
	}
}

// GetRemoteUser retrieves details about a remote user who has accepted an invite to share.
func (m *mgr) GetRemoteUser(ctx context.Context, initiator *userpb.UserId, remoteUserID *userpb.UserId) (*userpb.User, error) {
	if err := invite.ValidateUserID(initiator, "initiator id"); err != nil {
		return nil, err
	}
	if err := invite.ValidateUserID(remoteUserID, "remote user id"); err != nil {
		return nil, err
	}

	var u OcmRemoteUser
	res := m.db.WithContext(ctx).
		Where(byInitiator, sql.Named("initiator", initiator.OpaqueId)).
		Where(byRemoteID, sql.Named("opaque", remoteUserID.OpaqueId), sql.Named("idp", strings.ToLower(remoteUserID.Idp))).
		First(&u)
	if res.Error != nil {
		if errors.Is(res.Error, gorm.ErrRecordNotFound) {
			return nil, errtypes.NotFound(remoteUserID.OpaqueId)
		}
		return nil, res.Error
	}
	converted := u.toCS3User()
	if invite.ValidateRemoteUser(converted) != nil {
		return nil, errtypes.InternalError("stored remote user record is malformed")
	}
	return converted, nil
}

// FindRemoteUsers finds remote users who have accepted invites based on their attributes.
func (m *mgr) FindRemoteUsers(ctx context.Context, initiator *userpb.UserId, attr string) ([]*userpb.User, error) {
	if err := invite.ValidateUserID(initiator, "initiator id"); err != nil {
		return nil, err
	}

	// TODO: (gdelmont) this query can get really slow in case the number of rows is too high.
	// For the time being this is not expected, but if in future this happens, consider to add
	// a fulltext index.
	query := m.db.WithContext(ctx).Where(byInitiator, sql.Named("initiator", initiator.OpaqueId))
	if attr != "" {
		s := "%" + attr + "%"
		query = query.Where("opaque_user_id LIKE ? OR idp LIKE ? OR email LIKE ? OR display_name LIKE ?", s, s, s, s)
	}
	var us []OcmRemoteUser
	res := query.Find(&us)
	if res.Error != nil {
		return nil, res.Error
	}

	log := appctx.GetLogger(ctx)
	users := make([]*userpb.User, 0, len(us))
	for i := range us {
		converted := us[i].toCS3User()
		if invite.ValidateRemoteUser(converted) != nil {
			log.Warn().Msg("skipping malformed stored remote user")
			continue
		}
		users = append(users, converted)
	}
	return users, nil
}

// DeleteRemoteUser removes the remote user from the initiator's list.
//
// This is a soft delete: the row is kept but its deleted_at is stamped, so gorm
// excludes it from subsequent queries. AddRemoteUser revives such a row if the
// same user is accepted again.
func (m *mgr) DeleteRemoteUser(ctx context.Context, initiator, remoteUser *userpb.UserId) (*userpb.UserId, error) {
	if err := invite.ValidateUserID(initiator, "initiator id"); err != nil {
		return nil, err
	}
	if err := invite.ValidateUserID(remoteUser, "remote user id"); err != nil {
		return nil, err
	}

	query := m.db.WithContext(ctx).Where(byInitiator, sql.Named("initiator", initiator.OpaqueId))
	opaque := sql.Named("opaque", remoteUser.OpaqueId)
	if remoteUser.Idp != "" {
		res := query.Where(byRemoteID, opaque, sql.Named("idp", strings.ToLower(remoteUser.Idp))).Delete(&OcmRemoteUser{})
		if res.Error != nil || res.RowsAffected == 0 {
			return nil, res.Error
		}
		return remoteUser, nil
	}

	var deleted *userpb.UserId
	err := query.Where(byOpaqueID, opaque).Transaction(func(tx *gorm.DB) error {
		var matches []OcmRemoteUser
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", "opaque_user_id", "idp").Limit(2).Find(&matches).Error
		if err != nil || len(matches) == 0 {
			return err
		}
		if len(matches) > 1 {
			return invite.ErrAmbiguousContact
		}
		res := tx.Delete(&OcmRemoteUser{}, matches[0].ID)
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		deleted = matches[0].toCS3User().Id
		return nil
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}
