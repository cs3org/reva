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

package invite

import (
	"context"
	"errors"
	"strconv"
	"unicode/utf8"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
)

// Repository is the interfaces used to store the tokens and the invited users.
//
// Callers must pass core-valid identities and secrets: every method validates
// its inputs (see validation.go) and returns errtypes.BadRequest before any
// storage access, so invalid input never writes or locks. Stored records are
// untrusted too: malformed rows are skipped or surfaced as internal errors
// instead of crashing lookups. Initiator keys are the unmodified opaque ids
// as provided; whether an empty Idp acts as a wildcard in GetRemoteUser and
// DeleteRemoteUser depends on the driver.
type Repository interface {
	// AddToken stores the token in the repository.
	AddToken(ctx context.Context, token *invitepb.InviteToken) error

	// GetToken gets the token from the repository.
	GetToken(ctx context.Context, token string) (*invitepb.InviteToken, error)

	// ListTokens lists core-valid tokens for the initiator, omitting elapsed expirations.
	// JSON and memory retain tokens without expiration; SQL does not store them.
	// Listing does not authorize redemption, which applies its own expiry check.
	ListTokens(ctx context.Context, initiator *userpb.UserId) ([]*invitepb.InviteToken, error)

	// AddRemoteUser stores the remote user.
	AddRemoteUser(ctx context.Context, initiator *userpb.UserId, remoteUser *userpb.User) error

	// GetRemoteUser retrieves details about a remote user who has accepted an invite to share.
	GetRemoteUser(ctx context.Context, initiator *userpb.UserId, remoteUserID *userpb.UserId) (*userpb.User, error)

	// FindRemoteUsers finds remote users who have accepted invites based on their attributes.
	FindRemoteUsers(ctx context.Context, initiator *userpb.UserId, query string) ([]*userpb.User, error)

	// DeleteRemoteUser removes a contact of the initiator.
	DeleteRemoteUser(ctx context.Context, initiator *userpb.UserId, remoteUser *userpb.UserId) error
}

// ExactContactRepository can remove exactly one pair and acknowledge the change.
type ExactContactRepository interface {
	DeleteRemoteUserWithReceipt(context.Context, *userpb.UserId, *userpb.UserId) (*RemoteUserRemoval, error)
}

// LocalContactRepository can distinguish historical provider spellings on
// local unlink. Stores that keep removed contacts can also protect the
// remaining contacts against a repeated request.
type LocalContactRepository interface {
	DeleteLocalContact(context.Context, *userpb.UserId, *userpb.UserId) (*RemoteUserRemoval, error)
}

// RemoteUserRemoval is the committed result of removing one contact.
type RemoteUserRemoval struct {
	// Changed is true only when this call removed an existing contact.
	Changed bool
	// PairStillActive suppresses a peer notice while a local alias remains.
	PairStillActive bool
	Initiator       *userpb.UserId
}

// ErrIncompletePair is returned when a contact pair is not fully identified.
var ErrIncompletePair = errtypes.BadRequest("contact pair is not fully identified")

// ValidatePair checks that a contact pair names exactly one local initiator
// and one remote user at a valid provider host. Opaque IDs are compared byte
// for byte, so they may contain any character, spaces included.
func ValidatePair(initiator, remoteUser *userpb.UserId) error {
	if !validContactIDs(initiator, remoteUser) {
		return ErrIncompletePair
	}
	if _, err := CanonicalProvider(remoteUser.GetIdp()); err != nil {
		return ErrIncompletePair
	}
	return nil
}

func validContactIDs(initiator, remote *userpb.UserId) bool {
	return ValidateUserID(initiator, "initiator id") == nil && ValidateUserID(remote, "remote user id") == nil &&
		utf8.ValidString(initiator.GetOpaqueId()) && utf8.ValidString(remote.GetOpaqueId())
}

// ErrInvalidProvider is returned for a contact provider that is not a valid
// OCM host.
var ErrInvalidProvider = errtypes.BadRequest("contact provider is not a valid OCM host")

// CanonicalProvider is the form in which the provider of a contact is stored
// and compared: a valid OCM host[:port] in lower case. A scheme or any other
// invalid part is refused, never stripped, and a port is kept.
func CanonicalProvider(idp string) (string, error) {
	host, err := providerdomain.CanonicalOCMHost(idp)
	if err != nil {
		return "", ErrInvalidProvider
	}
	return host, nil
}

// SameRemoteUser reports whether a and b are the same remote user: the same
// opaque ID, byte for byte, at the same valid canonical provider.
func SameRemoteUser(a, b *userpb.UserId) bool {
	pa, errA := CanonicalProvider(a.GetIdp())
	pb, errB := CanonicalProvider(b.GetIdp())
	return errA == nil && errB == nil && a.GetOpaqueId() == b.GetOpaqueId() && pa == pb
}

// ErrTokenNotFound is the error returned when the token does not exist.
var ErrTokenNotFound = errors.New("token not found")

// ErrUserAlreadyAccepted is the error returned when the user was
// already added to the accepted users list.
var ErrUserAlreadyAccepted = errors.New("user already added to accepted users")

// ErrContactIdentityConflict means the storage key prevents identifying or
// adding the exact contact pair. Peers interpret AlreadyExists as acceptance.
var ErrContactIdentityConflict = errtypes.Conflict("stored contact conflicts with this identity")

// ErrAmbiguousContact means the selector matches more than one active contact.
var ErrAmbiguousContact = errtypes.PermissionDenied("ambiguous contact identity")

// SameLocalUser compares the full stored local principal without normalizing it.
func SameLocalUser(a, b *userpb.UserId) bool {
	return a != nil && b != nil && a.GetOpaqueId() == b.GetOpaqueId() && a.GetIdp() == b.GetIdp() && a.GetType() == b.GetType() && a.GetTenantId() == b.GetTenantId()
}

// ContactIdentityRepository resolves an existing public contact pair to its
// stored full local principal. A nil result denotes proven absence.
type ContactIdentityRepository interface {
	GetContactIdentity(context.Context, *userpb.UserId, *userpb.UserId) (*userpb.UserId, error)
}

// ErrContactOwnerUnbound means a historical contact lacks a full local principal.
var ErrContactOwnerUnbound = errors.New("contact owner binding unavailable")

// MatchesInitiator permits directory enrichment of omitted fields only.
func MatchesInitiator(issuer, resolved *userpb.UserId) bool {
	return issuer != nil && resolved != nil && resolved.GetOpaqueId() == issuer.GetOpaqueId() &&
		(issuer.GetIdp() == "" || resolved.GetIdp() == issuer.GetIdp()) &&
		(issuer.GetType() == userpb.UserType_USER_TYPE_INVALID || resolved.GetType() == issuer.GetType()) &&
		(issuer.GetTenantId() == "" || resolved.GetTenantId() == issuer.GetTenantId())
}

// ErrContactOwnerIncomplete is a pre-write refusal. Every supplied field
// agrees with the binding, but the caller has not established the full ID.
var ErrContactOwnerIncomplete = errtypes.PermissionDenied("incomplete contact owner identity")

// CheckContactOwner requires the exact owner for writes to bound contacts.
func CheckContactOwner(caller, owner *userpb.UserId) error {
	if owner == nil || SameLocalUser(caller, owner) {
		return nil
	}
	if MatchesInitiator(caller, owner) {
		return ErrContactOwnerIncomplete
	}
	return errtypes.PermissionDenied("contact owner binding does not match")
}

// ErrContactCommitUnknown means the repository cannot acknowledge the outcome.
var ErrContactCommitUnknown = errors.New("contact commit outcome is unknown")

// ContactOwnerKey addresses a stored binding without normalizing identifiers.
func ContactOwnerKey(local, remote *userpb.UserId) string {
	return strconv.Quote(local.GetOpaqueId()) + strconv.Quote(remote.GetOpaqueId()) + strconv.Quote(remote.GetIdp())
}

// ContactIndex requires a unique match even when a local caller omits the provider.
func ContactIndex(ctx context.Context, users []*userpb.User, remote *userpb.UserId) (int, error) {
	return contactIndex(ctx, users, remote, remote.GetIdp() == "")
}

// ContactAdmissionIndex selects a unique contact for admission. An omitted
// provider matches only a stored contact whose provider is also omitted.
func ContactAdmissionIndex(ctx context.Context, users []*userpb.User, remote *userpb.UserId) (int, error) {
	return contactIndex(ctx, users, remote, false)
}

func contactIndex(ctx context.Context, users []*userpb.User, remote *userpb.UserId, wildcardProvider bool) (int, error) {
	index := -1
	warned := false
	for i, user := range users {
		if err := ValidateRemoteUser(user); err != nil {
			if !warned {
				appctx.GetLogger(ctx).Warn().Err(err).Msg("skipping malformed stored remote user")
				warned = true
			}
			continue
		}
		if user.GetId().GetOpaqueId() != remote.GetOpaqueId() {
			continue
		}
		if !wildcardProvider && user.GetId().GetIdp() != remote.GetIdp() && !SameRemoteUser(user.GetId(), remote) {
			continue
		}
		if index >= 0 {
			return -1, ErrAmbiguousContact
		}
		index = i
	}
	return index, nil
}
