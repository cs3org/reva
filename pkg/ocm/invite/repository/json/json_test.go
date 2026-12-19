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

package json

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	"github.com/cs3org/reva/v3/pkg/ocm/invite/repository/internal/contracttest"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"
)

func newJSONRepository(t *testing.T) invite.Repository {
	t.Helper()
	repo, err := New(context.Background(), map[string]any{
		"file": filepath.Join(t.TempDir(), "invites.json"),
	})
	if err != nil {
		t.Fatalf("json: error creating repository: %v", err)
	}
	return repo
}

func TestRepositoryContract(t *testing.T) {
	contracttest.Run(t, newJSONRepository)
}

func newInitiatorID() *userpb.UserId {
	return &userpb.UserId{OpaqueId: "initiator", Idp: "local.example.com", Type: userpb.UserType_USER_TYPE_PRIMARY}
}

func newRemoteUser(opaqueID, idp string) *userpb.User {
	return &userpb.User{
		Id:          &userpb.UserId{OpaqueId: opaqueID, Idp: idp, Type: userpb.UserType_USER_TYPE_FEDERATED},
		Username:    opaqueID,
		DisplayName: "Display " + opaqueID,
		Mail:        opaqueID + "@" + idp,
	}
}

func newRepositoryAtFile(t *testing.T, file string) invite.Repository {
	t.Helper()
	repo, err := New(context.Background(), map[string]any{"file": file})
	if err != nil {
		t.Fatalf("json: error creating repository: %v", err)
	}
	return repo
}

func mustWriteFile(t *testing.T, file, content string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(content), 0644); err != nil {
		t.Fatalf("json: error writing fixture file: %v", err)
	}
}

func mustReadFile(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("json: error reading file: %v", err)
	}
	return string(data)
}

// TestNullTokenRowProvesBehavior guards a JSON null token row: the lookup must
// never return success for it and must not break the valid neighbor.
func TestNullTokenRow(t *testing.T) {
	file := filepath.Join(t.TempDir(), "invites.json")
	mustWriteFile(t, file, `{
		"invites": {
			"good": {"token": "good", "user_id": {"idp": "local.example.com", "opaque_id": "initiator"}, "expiration": {"seconds": 32503680000}},
			"null-row": null
		},
		"accepted_users": {}
	}`)
	repo := newRepositoryAtFile(t, file)
	ctx := context.Background()
	initiator := newInitiatorID()

	tkn, err := repo.GetToken(ctx, "null-row")
	if tkn != nil {
		t.Fatalf("expected no token for a null row, got %+v", tkn)
	}
	if err == nil {
		t.Fatal("expected an error for a null token row, got nil")
	}
	if _, ok := err.(errtypes.InternalError); !ok {
		t.Fatalf("expected errtypes.InternalError, got %T: %v", err, err)
	}

	// the valid neighbor remains usable
	if tkn, err = repo.GetToken(ctx, "good"); err != nil {
		t.Fatalf("valid neighbor token unusable: %v", err)
	}
	if tkn.Token != "good" {
		t.Fatalf("unexpected token: %+v", tkn)
	}

	// enumeration skips the malformed row
	tokens, err := repo.ListTokens(ctx, initiator)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 1 || tokens[0].Token != "good" {
		t.Fatalf("expected only the valid token to be listed, got %v", tokens)
	}
}

// TestMalformedUserRowsSkipped proves that corrupt accepted-user rows are
// skipped during scans without breaking valid neighbors, and that read-only
// handling leaves the file untouched.
func TestMalformedUserRowsSkipped(t *testing.T) {
	file := filepath.Join(t.TempDir(), "invites.json")
	mustWriteFile(t, file, `{
		"invites": {},
		"accepted_users": {
			"initiator": [
				null,
				{"username": "no-id"},
				{"id": {"idp": "one.example.com", "opaque_id": "   "}, "username": "blank-id"},
				{"id": {"idp": "one.example.com", "opaque_id": "alice"}, "username": "alice", "display_name": "Display alice", "mail": "alice@one.example.com"}
			]
		}
	}`)
	repo := newRepositoryAtFile(t, file)
	ctx := context.Background()
	initiator := newInitiatorID()
	before := mustReadFile(t, file)

	aliceID := &userpb.UserId{OpaqueId: "alice", Idp: "one.example.com"}

	got, err := repo.GetRemoteUser(ctx, initiator, aliceID)
	if err != nil {
		t.Fatalf("valid neighbor row unusable: %v", err)
	}
	if got.Id.GetOpaqueId() != "alice" {
		t.Fatalf("unexpected user: %+v", got)
	}

	users, err := repo.FindRemoteUsers(ctx, initiator, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 {
		t.Fatalf("expected only the valid row to be listed, got %d", len(users))
	}

	// the malformed rows must not be reported as duplicates of anything:
	// the rejected duplicate performs no write
	if err := repo.AddRemoteUser(ctx, initiator, newRemoteUser("alice", "one.example.com")); !errors.Is(err, invite.ErrUserAlreadyAccepted) {
		t.Fatalf("expected duplicate detection against the valid row only, got %v", err)
	}
	if after := mustReadFile(t, file); after != before {
		t.Fatal("the rejected duplicate must not rewrite the file")
	}
	if err := repo.AddRemoteUser(ctx, initiator, newRemoteUser("no-id", "one.example.com")); err != nil {
		t.Fatalf("malformed row must not block a new valid user: %v", err)
	}

	// deleting the valid row keeps the malformed rows on disk
	if err := repo.DeleteRemoteUser(ctx, initiator, aliceID); err != nil {
		t.Fatal(err)
	}
	after := mustReadFile(t, file)
	for _, needle := range []string{"no-id", "blank-id"} {
		if !strings.Contains(after, needle) {
			t.Fatalf("malformed row %q was removed from the file", needle)
		}
	}
	if _, err := repo.GetRemoteUser(ctx, initiator, aliceID); err == nil {
		t.Fatal("expected errtypes.NotFound after delete, got nil")
	} else if _, ok := err.(errtypes.NotFound); !ok {
		t.Fatalf("expected errtypes.NotFound after delete, got %T %v", err, err)
	}
}

// TestInvalidInputLeavesFileUnchanged proves rejected caller input performs no
// write and leaves both the file and the model unchanged.
func TestInvalidInputLeavesFileUnchanged(t *testing.T) {
	file := filepath.Join(t.TempDir(), "invites.json")
	repo := newRepositoryAtFile(t, file)
	ctx := context.Background()
	initiator := newInitiatorID()

	if err := repo.AddRemoteUser(ctx, initiator, newRemoteUser("alice", "one.example.com")); err != nil {
		t.Fatal(err)
	}
	before := mustReadFile(t, file)

	if err := repo.AddRemoteUser(ctx, nil, newRemoteUser("bob", "one.example.com")); err == nil {
		t.Fatal("expected an error for a nil initiator")
	}
	if err := repo.AddRemoteUser(ctx, initiator, nil); err == nil {
		t.Fatal("expected an error for a nil remote user")
	}
	if _, err := repo.GetRemoteUser(ctx, initiator, nil); err == nil {
		t.Fatal("expected an error for a nil remote id")
	}
	if err := repo.DeleteRemoteUser(ctx, initiator, nil); err == nil {
		t.Fatal("expected an error for a nil remote id")
	}
	if err := repo.AddToken(ctx, nil); err == nil {
		t.Fatal("expected an error for a nil token")
	}
	if _, err := repo.GetToken(ctx, ""); err == nil {
		t.Fatal("expected an error for a blank token secret")
	}
	if _, err := repo.ListTokens(ctx, nil); err == nil {
		t.Fatal("expected an error for a nil initiator")
	}
	if _, err := repo.FindRemoteUsers(ctx, nil, ""); err == nil {
		t.Fatal("expected an error for a nil initiator")
	}

	if after := mustReadFile(t, file); after != before {
		t.Fatal("invalid input must not change the file bytes")
	}
	if _, err := repo.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "alice", Idp: "one.example.com"}); err != nil {
		t.Fatalf("valid record lost after rejected input: %v", err)
	}
}

// TestReloadPreservesRecords proves valid records survive a restart.
func TestReloadPreservesRecords(t *testing.T) {
	file := filepath.Join(t.TempDir(), "invites.json")
	repo := newRepositoryAtFile(t, file)
	ctx := context.Background()
	initiator := newInitiatorID()
	alice := newRemoteUser("alice", "one.example.com")
	token := &invitepb.InviteToken{
		Token:      "reload-secret",
		UserId:     initiator,
		Expiration: &typespb.Timestamp{Seconds: uint64(time.Now().Add(24 * time.Hour).Unix())},
	}

	if err := repo.AddRemoteUser(ctx, initiator, alice); err != nil {
		t.Fatal(err)
	}
	if err := repo.AddToken(ctx, token); err != nil {
		t.Fatal(err)
	}

	reloaded := newRepositoryAtFile(t, file)
	if got, err := reloaded.GetRemoteUser(ctx, initiator, alice.Id); err != nil {
		t.Fatalf("accepted user lost after reload: %v", err)
	} else if got.Id.GetOpaqueId() != "alice" {
		t.Fatalf("unexpected user after reload: %+v", got)
	}
	if tkn, err := reloaded.GetToken(ctx, "reload-secret"); err != nil {
		t.Fatalf("token lost after reload: %v", err)
	} else if tkn.Token != "reload-secret" {
		t.Fatalf("unexpected token after reload: %+v", tkn)
	}
}

func TestGetRemoteUserHistoricalAliases(t *testing.T) {
	local := newInitiatorID()
	mixed := newRemoteUser("Peer ", "Peer.example:8443")
	mixed.DisplayName, mixed.Mail = "First", "first@example.org"
	lower := newRemoteUser("Peer ", "peer.example:8443")
	lower.DisplayName, lower.Mail = "Second", "second@example.org"
	variant := &userpb.UserId{OpaqueId: mixed.Id.OpaqueId, Idp: "PEER.example:8443"}

	// Historical files can contain spellings that admission now treats as one pair.
	open := func(t *testing.T, users ...*userpb.User) invite.Repository {
		t.Helper()
		file := filepath.Join(t.TempDir(), "invites.json")
		data, err := stdjson.Marshal(&inviteModel{AcceptedUsers: map[string][]*userpb.User{local.OpaqueId: users}})
		if err != nil {
			t.Fatal(err)
		}
		mustWriteFile(t, file, string(data))
		t.Cleanup(func() {
			if mustReadFile(t, file) != string(data) {
				t.Error("historical contacts changed on disk")
			}
		})
		return newRepositoryAtFile(t, file)
	}

	for _, tc := range []struct {
		name          string
		first, second *userpb.User
	}{
		{"mixed first", mixed, lower},
		{"lower first", lower, mixed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			repo := open(t, tc.first, tc.second)
			for _, want := range []*userpb.User{mixed, lower} {
				if got, err := repo.GetRemoteUser(ctx, local, want.Id); err != nil || !proto.Equal(got, want) {
					t.Errorf("exact lookup for %q got %v, %v, want %v", want.Id.Idp, got, err, want)
				}
			}
			got, err := repo.GetRemoteUser(ctx, local, variant)
			if _, ok := err.(errtypes.PermissionDenied); !ok || got != nil {
				t.Errorf("ambiguous canonical lookup got %v, %v", got, err)
			}
			unqualified := &userpb.UserId{OpaqueId: variant.OpaqueId}
			if got, err := repo.GetRemoteUser(ctx, local, unqualified); err != nil || !proto.Equal(got, tc.first) {
				t.Errorf("unqualified lookup got %v, %v, want first row", got, err)
			}
			owner, err := repo.(invite.ContactIdentityRepository).GetContactIdentity(ctx, local, mixed.Id)
			if _, ok := err.(errtypes.PermissionDenied); !ok || owner != nil {
				t.Errorf("ambiguous signed lookup got %v, %v", owner, err)
			}
			receipt, err := repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, local, mixed.Id)
			if _, ok := err.(errtypes.PermissionDenied); !ok || receipt != nil {
				t.Errorf("ambiguous deletion got %v, %v", receipt, err)
			}
		})
	}

	t.Run("unique fallback", func(t *testing.T) {
		repo := open(t, newRemoteUser("peer ", variant.Idp), mixed)
		if got, err := repo.GetRemoteUser(t.Context(), local, variant); err != nil || !proto.Equal(got, mixed) {
			t.Errorf("canonical lookup got %v, %v, want %v", got, err, mixed)
		}
		otherPort := &userpb.UserId{OpaqueId: variant.OpaqueId, Idp: "peer.example:9443"}
		got, err := repo.GetRemoteUser(t.Context(), local, otherPort)
		if _, ok := err.(errtypes.NotFound); !ok || got != nil {
			t.Errorf("different port lookup got %v, %v", got, err)
		}
	})

	t.Run("duplicate exact", func(t *testing.T) {
		repo := open(t, mixed, mixed)
		got, err := repo.GetRemoteUser(t.Context(), local, mixed.Id)
		if _, ok := err.(errtypes.PermissionDenied); !ok || got != nil {
			t.Errorf("duplicate exact lookup got %v, %v", got, err)
		}
	})
}

func TestDeleteLocalContactHistoricalAliases(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "invites.json")
	local := newInitiatorID()
	mixed := newRemoteUser("bob", "Peer.example:8443")
	lower := newRemoteUser("bob", "peer.example:8443")
	other := newRemoteUser("bob", "peer.example:9443")
	data, err := stdjson.Marshal(&inviteModel{
		AcceptedUsers: map[string][]*userpb.User{local.OpaqueId: {lower, other, mixed}},
		ContactOwners: map[string]*userpb.UserId{invite.ContactOwnerKey(local, mixed.Id): local},
	})
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, file, string(data))
	repo := newRepositoryAtFile(t, file)
	signed := repo.(invite.ExactContactRepository)
	if r, err := signed.DeleteRemoteUserWithReceipt(ctx, local, mixed.Id); err != invite.ErrAmbiguousContact || r != nil {
		t.Fatalf("signed removal got %v, %v", r, err)
	}
	if err := repo.DeleteRemoteUser(ctx, local, mixed.Id); err != invite.ErrAmbiguousContact {
		t.Fatalf("remote removal got %v", err)
	}

	store, ok := repo.(invite.LocalContactRepository)
	if !ok {
		t.Fatal("JSON cannot remove a local contact by its stored spelling")
	}
	wrong := proto.CloneOf(local)
	wrong.TenantId = "other"
	r, err := store.DeleteLocalContact(ctx, wrong, mixed.Id)
	if _, denied := err.(errtypes.PermissionDenied); !denied || err == invite.ErrAmbiguousContact || r != nil {
		t.Fatalf("wrong owner got %v, %v", r, err)
	}
	for _, host := range []string{"", "PEER.example:8443"} {
		id := &userpb.UserId{OpaqueId: mixed.Id.OpaqueId, Idp: host}
		if r, err := store.DeleteLocalContact(ctx, local, id); err != invite.ErrAmbiguousContact || r != nil {
			t.Fatalf("ambiguous removal at %q got %v, %v", host, r, err)
		}
	}
	if mustReadFile(t, file) != string(data) {
		t.Fatal("refusal changed the file")
	}

	r, err = store.DeleteLocalContact(ctx, local, mixed.Id)
	if err != nil || r == nil || !r.Changed || !r.PairStillActive {
		t.Fatalf("first removal got %v, %v", r, err)
	}
	repo = newRepositoryAtFile(t, file)
	before := mustReadFile(t, file)
	r, err = repo.(invite.LocalContactRepository).DeleteLocalContact(ctx, local, mixed.Id)
	if err != nil || r == nil || r.Changed || mustReadFile(t, file) != before {
		t.Fatalf("repeat removal after reopen got %v, %v", r, err)
	}
	users, err := repo.FindRemoteUsers(ctx, local, "")
	if err != nil || len(users) != 2 || !proto.Equal(users[0], lower) || !proto.Equal(users[1], other) {
		t.Fatalf("after first removal got %v, %v", users, err)
	}
	r, err = repo.(invite.LocalContactRepository).DeleteLocalContact(ctx, local, lower.Id)
	if err != nil || r == nil || !r.Changed || r.PairStillActive {
		t.Fatalf("last removal got %v, %v", r, err)
	}
	users, err = newRepositoryAtFile(t, file).FindRemoteUsers(ctx, local, "")
	if err != nil || len(users) != 1 || !proto.Equal(users[0], other) {
		t.Fatalf("after last removal got %v, %v", users, err)
	}
	if err := repo.AddRemoteUser(ctx, local, mixed); err != nil {
		t.Fatal(err)
	}
	repo = newRepositoryAtFile(t, file)
	if managerFromRepo(t, repo).model.RetiredContacts[invite.ContactOwnerKey(local, mixed.Id)] {
		t.Fatal("re-added spelling is still retired")
	}
	r, err = repo.(invite.LocalContactRepository).DeleteLocalContact(ctx, local, mixed.Id)
	if err != nil || r == nil || !r.Changed || r.PairStillActive {
		t.Fatalf("removing re-added contact got %v, %v", r, err)
	}
}

// TestWildcardIdpMatching keeps the empty-Idp wildcard semantics of the JSON
// driver for Get and Delete.
func TestWildcardIdpMatching(t *testing.T) {
	repo := newJSONRepository(t)
	ctx := context.Background()
	initiator := newInitiatorID()
	alice := newRemoteUser("alice", "one.example.com")

	if err := repo.AddRemoteUser(ctx, initiator, alice); err != nil {
		t.Fatal(err)
	}

	got, err := repo.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "alice", Idp: ""})
	if err != nil {
		t.Fatalf("wildcard lookup failed: %v", err)
	}
	if got.Id.GetOpaqueId() != "alice" {
		t.Fatalf("unexpected user: %+v", got)
	}

	if _, err := repo.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "alice", Idp: "two.example.com"}); err == nil {
		t.Fatal("expected errtypes.NotFound for a non-matching idp, got nil")
	} else if _, ok := err.(errtypes.NotFound); !ok {
		t.Fatalf("expected errtypes.NotFound for a non-matching idp, got %T %v", err, err)
	}

	// the wildcard idp also applies to deletes
	if err := repo.DeleteRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "alice", Idp: ""}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "alice", Idp: "one.example.com"}); err == nil {
		t.Fatal("expected the wildcard delete to remove the record, got nil")
	} else if _, ok := err.(errtypes.NotFound); !ok {
		t.Fatalf("expected the wildcard delete to remove the record, got %T %v", err, err)
	}
}

// TestTokenWithoutExpirationListed keeps the driver's existing behavior for
// the optional CS3 expiration field: a core-valid token without expiry is
// storable, retrievable and listed as not expired.
func TestTokenWithoutExpirationListed(t *testing.T) {
	repo := newJSONRepository(t)
	ctx := context.Background()
	initiator := newInitiatorID()
	token := &invitepb.InviteToken{
		Token:  "no-expiry-secret",
		UserId: initiator,
	}

	if err := repo.AddToken(ctx, token); err != nil {
		t.Fatalf("token without expiration must stay storable: %v", err)
	}
	if tkn, err := repo.GetToken(ctx, "no-expiry-secret"); err != nil {
		t.Fatalf("token without expiration must stay retrievable: %v", err)
	} else if tkn.Token != "no-expiry-secret" {
		t.Fatalf("unexpected token: %+v", tkn)
	}
	tokens, err := repo.ListTokens(ctx, initiator)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 1 {
		t.Fatalf("token without expiration must remain listed, got %d", len(tokens))
	}
}

// TestExpiredTokenLookupKept guards the existing expiry policy: an expired
// token is still returned by the secret lookup but excluded from listing.
func TestExpiredTokenLookupKept(t *testing.T) {
	repo := newJSONRepository(t)
	ctx := context.Background()
	initiator := newInitiatorID()
	token := &invitepb.InviteToken{
		Token:      "expired-secret",
		UserId:     initiator,
		Expiration: &typespb.Timestamp{Seconds: uint64(time.Now().Add(-time.Hour).Unix())},
	}

	if err := repo.AddToken(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetToken(ctx, "expired-secret"); err != nil {
		t.Fatalf("lookup behavior for expired tokens must be kept: %v", err)
	}
	tokens, err := repo.ListTokens(ctx, initiator)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 0 {
		t.Fatalf("expired token must not be listed, got %d", len(tokens))
	}
}

func ctxWithCapturedWarnLog(t *testing.T) (context.Context, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	logger := zerolog.New(&buf).Level(zerolog.WarnLevel)
	return appctx.WithLogger(context.Background(), &logger), &buf
}

func assertOneSkippedRowWarning(t *testing.T, data, want, op string) {
	t.Helper()
	decoder := stdjson.NewDecoder(strings.NewReader(data))
	count := 0
	for {
		var entry map[string]any
		err := decoder.Decode(&entry)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal("invalid captured warning JSON")
		}
		switch op {
		case "add", "duplicate", "delete", "noop":
			if entry["error"] != invite.ValidateRemoteUser(nil).Error() {
				t.Fatal("skipped contact warning lacks the validation error")
			}
			delete(entry, "error")
		}
		if len(entry) != 2 || entry["level"] != "warn" || entry["message"] != want {
			t.Fatal("unexpected skipped-row diagnostic fields")
		}
		count++
	}
	if count != 1 {
		t.Fatalf("expected one skipped-row warning, got %d", count)
	}
}

func assertJSONBadRequest(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected bad request error, got nil")
	}
	if _, ok := err.(errtypes.BadRequest); !ok {
		t.Fatalf("expected errtypes.BadRequest, got %T: %v", err, err)
	}
}

func seedJSONSkippedRowRepository(t *testing.T) (invite.Repository, string, *userpb.UserId, *userpb.User, string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "invites.json")
	mustWriteFile(t, file, `{"invites":{},"accepted_users":{}}`)
	repo := newRepositoryAtFile(t, file)
	m := managerFromRepo(t, repo)
	owner := newInitiatorID()
	key := owner.GetOpaqueId()
	goodUser := newRemoteUser("good-u", "one.example.com")
	m.model.Invites = map[string]*invitepb.InviteToken{
		"bad-a": nil,
		"bad-b": {Token: "SYNTHETIC-CORRUPT-TOKEN", Expiration: &typespb.Timestamp{Seconds: 32503680000}},
		"good":  {Token: "good", UserId: owner, Expiration: &typespb.Timestamp{Seconds: 32503680000}},
	}
	m.model.AcceptedUsers = map[string][]*userpb.User{
		key: {
			nil,
			{Username: "SYNTHETIC-CORRUPT-USER", Mail: "SYNTHETIC-CORRUPT-MAIL"},
			{Id: &userpb.UserId{OpaqueId: "   ", Idp: "one.example.com"}, Username: "SYNTHETIC-CORRUPT-USER", Mail: "SYNTHETIC-CORRUPT-MAIL"},
			goodUser,
		},
	}
	if err := m.model.save(); err != nil {
		t.Fatal(err)
	}
	return repo, file, owner, goodUser, mustReadFile(t, file)
}

func assertLogOmitsSentinels(t *testing.T, log string, sentinels ...string) {
	t.Helper()
	for _, s := range sentinels {
		if strings.Contains(log, s) {
			t.Fatalf("log must not contain %q, got %q", s, log)
		}
	}
}

// TestMalformedStoredInviteTokenMatrix covers corrupt token rows with a valid
// neighbor: invalid lookups fail closed, lists stay filtered, reads are stable.
func TestMalformedStoredInviteTokenMatrix(t *testing.T) {
	file := filepath.Join(t.TempDir(), "invites.json")
	mustWriteFile(t, file, `{
		"invites": {
			"good": {"token": "good", "user_id": {"idp": "local.example.com", "opaque_id": "initiator"}, "expiration": {"seconds": 32503680000}},
			"null-row": null,
			"missing-owner": {"token": "missing-owner", "expiration": {"seconds": 32503680000}},
			"empty-owner": {"token": "empty-owner", "user_id": {"opaque_id": "", "idp": "local.example.com"}, "expiration": {"seconds": 32503680000}},
			"whitespace-owner": {"token": "whitespace-owner", "user_id": {"opaque_id": "   ", "idp": "local.example.com"}, "expiration": {"seconds": 32503680000}},
			"blank-secret-key": {"token": "", "user_id": {"idp": "local.example.com", "opaque_id": "initiator"}, "expiration": {"seconds": 32503680000}}
		},
		"accepted_users": {}
	}`)
	repo := newRepositoryAtFile(t, file)
	ctx := context.Background()
	initiator := newInitiatorID()
	before := mustReadFile(t, file)

	for _, lookupKey := range []string{"null-row", "missing-owner", "empty-owner", "whitespace-owner", "blank-secret-key"} {
		tkn, err := repo.GetToken(ctx, lookupKey)
		if tkn != nil {
			t.Fatalf("%s: expected nil token, got %+v", lookupKey, tkn)
		}
		if _, ok := err.(errtypes.InternalError); !ok {
			t.Fatalf("%s: expected InternalError, got %T: %v", lookupKey, err, err)
		}
	}

	tokens, err := repo.ListTokens(ctx, initiator)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 1 || tokens[0].Token != "good" {
		t.Fatalf("expected only the valid token, got %v", tokens)
	}

	if after := mustReadFile(t, file); after != before {
		t.Fatal("read-only operations must not change file bytes")
	}
	reloaded := newRepositoryAtFile(t, file)
	if afterReload := mustReadFile(t, file); afterReload != before {
		t.Fatal("reopen must not change file bytes")
	}
	if tokens, err = reloaded.ListTokens(ctx, initiator); err != nil || len(tokens) != 1 {
		t.Fatalf("reloaded list mismatch: tokens=%v err=%v", tokens, err)
	}
}

func expectedJSONSkippedRowState(t *testing.T, before string, owner *userpb.UserId, operation string) liveModelSnapshot {
	t.Helper()
	var expected inviteModel
	if err := stdjson.Unmarshal([]byte(before), &expected); err != nil {
		t.Fatal("could not decode diagnostic baseline")
	}
	users := expected.AcceptedUsers[owner.GetOpaqueId()]
	if len(users) != 4 {
		t.Fatal("unexpected diagnostic seed row count")
	}
	switch operation {
	case "add":
		remote := newRemoteUser("new-u", "one.example.com")
		expected.AcceptedUsers[owner.GetOpaqueId()] = append(users, remote)
		expected.ContactOwners = map[string]*userpb.UserId{invite.ContactOwnerKey(owner, remote.Id): owner}
	case "delete":
		expected.AcceptedUsers[owner.GetOpaqueId()] = users[:3]
		expected.RetiredContacts = map[string]bool{invite.ContactOwnerKey(owner, users[3].Id): true}
	}
	data, err := stdjson.Marshal(&expected)
	if err != nil {
		t.Fatal("could not encode diagnostic expected state")
	}
	return liveModelSnapshot(data)
}

// TestJSONSkippedRowDiagnostics emits exactly one fixed warning per scan.
func TestJSONSkippedRowDiagnostics(t *testing.T) {
	userWarn := "skipping malformed stored remote user"
	tokenWarn := "skipping malformed stored invite token"
	skipSentinels := []string{
		"SYNTHETIC-CORRUPT-USER", "SYNTHETIC-CORRUPT-MAIL", "SYNTHETIC-CORRUPT-TOKEN",
		"good-u", "new-u", "one.example.com",
	}

	for _, tc := range []struct {
		name    string
		tokenOp bool
		reopen  bool
		run     func(t *testing.T, repo invite.Repository, file string, owner *userpb.UserId, goodUser *userpb.User, ctx context.Context, beforeBytes string)
	}{
		{
			name: "tokens", tokenOp: true,
			run: func(t *testing.T, repo invite.Repository, _ string, owner *userpb.UserId, _ *userpb.User, ctx context.Context, _ string) {
				tokens, err := repo.ListTokens(ctx, owner)
				if err != nil || len(tokens) != 1 || tokens[0].Token != "good" {
					t.Fatalf("list tokens: %v %v", tokens, err)
				}
			},
		},
		{
			name: "add", reopen: true,
			run: func(t *testing.T, repo invite.Repository, file string, owner *userpb.UserId, _ *userpb.User, ctx context.Context, _ string) {
				if err := repo.AddRemoteUser(ctx, owner, newRemoteUser("new-u", "one.example.com")); err != nil {
					t.Fatal(err)
				}
				assertReopenMatchesLiveModel(t, repo, file)
			},
		},
		{
			name: "duplicate",
			run: func(t *testing.T, repo invite.Repository, file string, owner *userpb.UserId, _ *userpb.User, ctx context.Context, beforeBytes string) {
				err := repo.AddRemoteUser(ctx, owner, newRemoteUser("good-u", "one.example.com"))
				if !errors.Is(err, invite.ErrUserAlreadyAccepted) {
					t.Fatalf("duplicate: %v", err)
				}
				if after := mustReadFile(t, file); after != beforeBytes {
					t.Fatal("duplicate row changed file bytes")
				}
			},
		},
		{
			name: "get",
			run: func(t *testing.T, repo invite.Repository, file string, owner *userpb.UserId, goodUser *userpb.User, ctx context.Context, beforeBytes string) {
				got, err := repo.GetRemoteUser(ctx, owner, goodUser.Id)
				if err != nil || got.Id.GetOpaqueId() != "good-u" {
					t.Fatalf("get: %v %v", got, err)
				}
				if after := mustReadFile(t, file); after != beforeBytes {
					t.Fatal("get row changed file bytes")
				}
			},
		},
		{
			name: "find",
			run: func(t *testing.T, repo invite.Repository, file string, owner *userpb.UserId, _ *userpb.User, ctx context.Context, beforeBytes string) {
				users, err := repo.FindRemoteUsers(ctx, owner, "")
				if err != nil || len(users) != 1 {
					t.Fatalf("find: %v %v", users, err)
				}
				if after := mustReadFile(t, file); after != beforeBytes {
					t.Fatal("find row changed file bytes")
				}
			},
		},
		{
			name: "delete", reopen: true,
			run: func(t *testing.T, repo invite.Repository, file string, owner *userpb.UserId, goodUser *userpb.User, ctx context.Context, _ string) {
				if err := repo.DeleteRemoteUser(ctx, owner, goodUser.Id); err != nil {
					t.Fatal(err)
				}
				assertReopenMatchesLiveModel(t, repo, file)
			},
		},
		{
			name: "noop",
			run: func(t *testing.T, repo invite.Repository, file string, owner *userpb.UserId, _ *userpb.User, ctx context.Context, beforeBytes string) {
				if err := repo.DeleteRemoteUser(ctx, owner, &userpb.UserId{OpaqueId: "ghost", Idp: "ghost.example.com"}); err != nil {
					t.Fatal(err)
				}
				if after := mustReadFile(t, file); after != beforeBytes {
					t.Fatal("noop row changed file bytes")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, file, owner, goodUser, beforeBytes := seedJSONSkippedRowRepository(t)
			expectedState := expectedJSONSkippedRowState(t, beforeBytes, owner, tc.name)
			ctx, logBuf := ctxWithCapturedWarnLog(t)
			tc.run(t, repo, file, owner, goodUser, ctx, beforeBytes)
			assertLiveSnapshotsEqual(t, expectedState, snapshotLiveModel(t, managerFromRepo(t, repo)))
			want := userWarn
			if tc.tokenOp {
				want = tokenWarn
			}
			assertOneSkippedRowWarning(t, logBuf.String(), want, tc.name)
			assertLogOmitsSentinels(t, logBuf.String(), skipSentinels...)
		})
	}

	for _, tc := range []struct {
		name string
		run  func(t *testing.T, repo invite.Repository, owner *userpb.UserId, ctx context.Context) error
	}{
		{"AddRemoteUser nil owner", func(t *testing.T, repo invite.Repository, _ *userpb.UserId, ctx context.Context) error {
			return repo.AddRemoteUser(ctx, nil, newRemoteUser("new-u", "one.example.com"))
		}},
		{"GetRemoteUser nil remote id", func(t *testing.T, repo invite.Repository, owner *userpb.UserId, ctx context.Context) error {
			result, err := repo.GetRemoteUser(ctx, owner, nil)
			if result != nil {
				t.Fatal("invalid input returned user")
			}
			return err
		}},
		{"FindRemoteUsers nil owner", func(t *testing.T, repo invite.Repository, _ *userpb.UserId, ctx context.Context) error {
			result, err := repo.FindRemoteUsers(ctx, nil, "")
			if result != nil {
				t.Fatal("invalid input returned users")
			}
			return err
		}},
		{"DeleteRemoteUser nil remote id", func(t *testing.T, repo invite.Repository, owner *userpb.UserId, ctx context.Context) error {
			return repo.DeleteRemoteUser(ctx, owner, nil)
		}},
		{"ListTokens nil owner", func(t *testing.T, repo invite.Repository, _ *userpb.UserId, ctx context.Context) error {
			result, err := repo.ListTokens(ctx, nil)
			if result != nil {
				t.Fatal("invalid input returned tokens")
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, file, owner, _, beforeBytes := seedJSONSkippedRowRepository(t)
			beforeState := snapshotLiveModel(t, managerFromRepo(t, repo))
			ctx, logBuf := ctxWithCapturedWarnLog(t)
			err := tc.run(t, repo, owner, ctx)
			assertJSONBadRequest(t, err)
			assertLiveSnapshotsEqual(t, beforeState, snapshotLiveModel(t, managerFromRepo(t, repo)))
			if logBuf.Len() != 0 {
				t.Fatal("invalid input must not emit warnings")
			}
			if after := mustReadFile(t, file); after != beforeBytes {
				t.Fatal("invalid input changed file bytes")
			}
		})
	}
}

type liveModelSnapshot []byte

func managerFromRepo(t *testing.T, repo invite.Repository) *manager {
	t.Helper()
	m, ok := repo.(*manager)
	if !ok {
		t.Fatal("expected *manager repository")
	}
	return m
}

func snapshotLiveModel(t *testing.T, m *manager) liveModelSnapshot {
	t.Helper()
	m.RLock()
	defer m.RUnlock()
	data, err := stdjson.Marshal(m.model)
	if err != nil {
		t.Fatal("could not snapshot invite model")
	}
	return liveModelSnapshot(data)
}

func assertLiveSnapshotsEqual(t *testing.T, before, after liveModelSnapshot) {
	t.Helper()
	if !bytes.Equal(before, after) {
		t.Fatal("live invite model changed")
	}
}

func assertNoInviteTempFiles(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".ocm-invites-*.tmp"))
	if err != nil {
		t.Fatalf("glob temp files: %v", err)
	}
	if len(matches) > 0 {
		t.Fatalf("expected no temporary invite files, found %v", matches)
	}
}

func blockJSONSaveAtConfiguredPath(t *testing.T, configuredPath string) (savedPath string, restore func()) {
	t.Helper()
	saved := configuredPath + ".saved"
	if err := os.Rename(configuredPath, saved); err != nil {
		t.Fatalf("rename file aside: %v", err)
	}
	if err := os.Mkdir(configuredPath, 0700); err != nil {
		t.Fatalf("create blocking directory: %v", err)
	}
	return saved, func() {
		if err := os.RemoveAll(configuredPath); err != nil {
			t.Fatalf("remove blocking directory: %v", err)
		}
		if err := os.Rename(saved, configuredPath); err != nil {
			t.Fatalf("restore saved file: %v", err)
		}
	}
}

func seedJSONMutationRepository(t *testing.T) (invite.Repository, context.Context, string, *userpb.UserId) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "invites.json")
	mustWriteFile(t, file, `{
		"invites": {
			"seed-token": {
				"token": "seed-token",
				"user_id": {"idp": "local.example.com", "opaque_id": "initiator", "type": 1},
				"expiration": {"seconds": 32503680000, "nanos": 123},
				"description": "seed-description"
			}
		},
		"accepted_users": {
			"initiator": [
				null,
				{"id": {"opaque_id": "alice", "idp": "one.example.com"}, "username": "alice", "display_name": "Display alice", "mail": "alice@one.example.com"},
				{"id": {"opaque_id": "bob", "idp": "one.example.com"}, "username": "bob", "display_name": "Display bob", "mail": "bob@one.example.com"}
			],
			"other-initiator": [
				{"id": {"opaque_id": "carol", "idp": "two.example.com"}, "username": "carol", "display_name": "Display carol", "mail": "carol@two.example.com"}
			]
		}
	}`)
	repo := newRepositoryAtFile(t, file)
	return repo, context.Background(), file, newInitiatorID()
}

func assertReopenMatchesLiveModel(t *testing.T, live invite.Repository, file string) {
	t.Helper()
	reloaded := newRepositoryAtFile(t, file)
	before := snapshotLiveModel(t, managerFromRepo(t, live))
	after := snapshotLiveModel(t, managerFromRepo(t, reloaded))
	assertLiveSnapshotsEqual(t, before, after)
}

func assertSaveFailureRollback(t *testing.T, repo invite.Repository, file string, beforeBytes string, beforeSnap liveModelSnapshot, mutate func() error) {
	t.Helper()
	mgr := managerFromRepo(t, repo)
	oldModel := mgr.model
	savedPath, restore := blockJSONSaveAtConfiguredPath(t, file)

	if err := mutate(); err == nil {
		t.Fatal("expected persistence failure, got nil")
	} else if !strings.Contains(err.Error(), "json: error saving model") {
		t.Fatalf("expected wrapped save error, got %v", err)
	}

	if mgr.model != oldModel {
		t.Fatal("live model pointer changed after failed persistence")
	}
	afterSnap := snapshotLiveModel(t, mgr)
	assertLiveSnapshotsEqual(t, beforeSnap, afterSnap)
	if afterBytes := mustReadFile(t, savedPath); afterBytes != beforeBytes {
		t.Fatal("file bytes changed after failed persistence")
	}
	assertNoInviteTempFiles(t, filepath.Dir(file))

	restore()
	assertReopenMatchesLiveModel(t, repo, file)
}

func TestLiveModelSnapshotDetectsChanges(t *testing.T) {
	t.Run("unchanged control", func(t *testing.T) {
		repo, _, _, _ := seedJSONMutationRepository(t)
		m := managerFromRepo(t, repo)
		before := snapshotLiveModel(t, m)
		after := snapshotLiveModel(t, m)
		assertLiveSnapshotsEqual(t, before, after)
	})

	for _, tc := range []struct {
		name   string
		mutate func(*manager)
	}{
		{"file", func(m *manager) { m.model.File += ".changed" }},
		{"token description", func(m *manager) { m.model.Invites["seed-token"].Description = "changed" }},
		{"token owner", func(m *manager) { m.model.Invites["seed-token"].UserId.OpaqueId = "changed-owner" }},
		{"token owner type", func(m *manager) {
			m.model.Invites["seed-token"].UserId.Type = userpb.UserType_USER_TYPE_FEDERATED
		}},
		{"token expiry", func(m *manager) { m.model.Invites["seed-token"].Expiration.Seconds++ }},
		{"token nanos", func(m *manager) { m.model.Invites["seed-token"].Expiration.Nanos++ }},
		{"token removal", func(m *manager) { delete(m.model.Invites, "seed-token") }},
		{"user mail", func(m *manager) { m.model.AcceptedUsers["initiator"][1].Mail = "changed-mail" }},
		{"user username", func(m *manager) { m.model.AcceptedUsers["initiator"][1].Username = "changed-name" }},
		{"user display name", func(m *manager) { m.model.AcceptedUsers["initiator"][1].DisplayName = "changed-display" }},
		{"additional accepted-user key", func(m *manager) {
			m.model.AcceptedUsers["extra-key"] = []*userpb.User{newRemoteUser("extra", "one.example.com")}
		}},
		{"malformed user shape", func(m *manager) { m.model.AcceptedUsers["initiator"][0] = &userpb.User{} }},
		{"user order", func(m *manager) {
			m.model.AcceptedUsers["initiator"][1], m.model.AcceptedUsers["initiator"][2] =
				m.model.AcceptedUsers["initiator"][2], m.model.AcceptedUsers["initiator"][1]
		}},
		{"other initiator", func(m *manager) { m.model.AcceptedUsers["other-initiator"][0].Mail = "changed-other-mail" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, _, _ := seedJSONMutationRepository(t)
			m := managerFromRepo(t, repo)
			before := snapshotLiveModel(t, m)
			tc.mutate(m)
			after := snapshotLiveModel(t, m)
			if bytes.Equal(before, after) {
				t.Fatal(tc.name)
			}
		})
	}
}

func TestJSONMutationSaveFailureLeavesStateUnchanged(t *testing.T) {
	t.Run("providerless receipt", func(t *testing.T) {
		repo, ctx, file, owner := seedJSONMutationRepository(t)
		peer := newRemoteUser("dave", "peer.example")
		if err := repo.AddRemoteUser(ctx, owner, peer); err != nil {
			t.Fatal(err)
		}
		before := snapshotLiveModel(t, managerFromRepo(t, repo))
		remove := repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt
		id := &userpb.UserId{OpaqueId: peer.Id.OpaqueId}
		assertSaveFailureRollback(t, repo, file, mustReadFile(t, file), before, func() error {
			receipt, err := remove(ctx, owner, id)
			if receipt != nil {
				t.Errorf("unexpected receipt: %v", receipt)
			}
			return err
		})
		for _, changed := range []bool{true, false} {
			receipt, err := remove(ctx, owner, id)
			if err != nil || receipt == nil || receipt.Changed != changed {
				t.Fatalf("providerless delete: %v %v", receipt, err)
			}
		}
		reopened := newRepositoryAtFile(t, file)
		if _, err := reopened.GetRemoteUser(ctx, owner, peer.Id); !errors.Is(err, errtypes.NotFound(id.OpaqueId)) {
			t.Fatalf("deleted contact after reopen: %v", err)
		}
		if managerFromRepo(t, reopened).model.ContactOwners[invite.ContactOwnerKey(owner, peer.Id)] != nil {
			t.Fatal("orphaned contact owner")
		}
	})

	t.Run("AddToken", func(t *testing.T) {
		repo, ctx, file, initiator := seedJSONMutationRepository(t)
		mgr := managerFromRepo(t, repo)
		beforeBytes := mustReadFile(t, file)
		beforeSnap := snapshotLiveModel(t, mgr)

		assertSaveFailureRollback(t, repo, file, beforeBytes, beforeSnap, func() error {
			return repo.AddToken(ctx, &invitepb.InviteToken{
				Token:      "new-token",
				UserId:     initiator,
				Expiration: &typespb.Timestamp{Seconds: uint64(time.Now().Add(24 * time.Hour).Unix())},
			})
		})
	})

	t.Run("token replacement", func(t *testing.T) {
		repo, ctx, file, initiator := seedJSONMutationRepository(t)
		mgr := managerFromRepo(t, repo)
		beforeBytes := mustReadFile(t, file)
		beforeSnap := snapshotLiveModel(t, mgr)

		assertSaveFailureRollback(t, repo, file, beforeBytes, beforeSnap, func() error {
			return repo.AddToken(ctx, &invitepb.InviteToken{
				Token:      "seed-token",
				UserId:     initiator,
				Expiration: &typespb.Timestamp{Seconds: uint64(time.Now().Add(48 * time.Hour).Unix())},
			})
		})

		if tkn, err := repo.GetToken(ctx, "seed-token"); err != nil {
			t.Fatalf("seed token lookup failed: %v", err)
		} else if tkn.GetExpiration().GetSeconds() != 32503680000 {
			t.Fatalf("token replacement must not publish on failed save, expiration=%d", tkn.GetExpiration().GetSeconds())
		}
	})

	t.Run("AddRemoteUser", func(t *testing.T) {
		repo, ctx, file, initiator := seedJSONMutationRepository(t)
		mgr := managerFromRepo(t, repo)
		beforeBytes := mustReadFile(t, file)
		beforeSnap := snapshotLiveModel(t, mgr)

		assertSaveFailureRollback(t, repo, file, beforeBytes, beforeSnap, func() error {
			return repo.AddRemoteUser(ctx, initiator, newRemoteUser("dave", "one.example.com"))
		})
	})

	t.Run("DeleteRemoteUser", func(t *testing.T) {
		repo, ctx, file, initiator := seedJSONMutationRepository(t)
		mgr := managerFromRepo(t, repo)
		beforeBytes := mustReadFile(t, file)
		beforeSnap := snapshotLiveModel(t, mgr)
		aliceID := &userpb.UserId{OpaqueId: "alice", Idp: "one.example.com"}

		assertSaveFailureRollback(t, repo, file, beforeBytes, beforeSnap, func() error {
			return repo.DeleteRemoteUser(ctx, initiator, aliceID)
		})

		if _, err := repo.GetRemoteUser(ctx, initiator, aliceID); err != nil {
			t.Fatalf("deleted row must remain available after failed save: %v", err)
		}
	})
}

func TestJSONSuccessfulMutationsSurviveReopen(t *testing.T) {
	repo, ctx, file, initiator := seedJSONMutationRepository(t)
	otherInitiator := &userpb.UserId{OpaqueId: "other-initiator", Idp: "local.example.com", Type: userpb.UserType_USER_TYPE_PRIMARY}

	if err := repo.AddRemoteUser(ctx, initiator, newRemoteUser("dave", "one.example.com")); err != nil {
		t.Fatalf("add remote user: %v", err)
	}
	assertReopenMatchesLiveModel(t, repo, file)

	if err := repo.AddToken(ctx, &invitepb.InviteToken{
		Token:      "persisted-token",
		UserId:     initiator,
		Expiration: &typespb.Timestamp{Seconds: uint64(time.Now().Add(24 * time.Hour).Unix())},
	}); err != nil {
		t.Fatalf("add token: %v", err)
	}
	assertReopenMatchesLiveModel(t, repo, file)

	if err := repo.AddToken(ctx, &invitepb.InviteToken{
		Token:       "persisted-token",
		UserId:      initiator,
		Description: "replacement-description",
		Expiration:  &typespb.Timestamp{Seconds: uint64(time.Now().Add(48 * time.Hour).Unix())},
	}); err != nil {
		t.Fatalf("replace token: %v", err)
	}
	if tkn, err := repo.GetToken(ctx, "persisted-token"); err != nil {
		t.Fatalf("replaced token lookup failed: %v", err)
	} else if tkn.GetDescription() != "replacement-description" {
		t.Fatalf("replacement description not published, got %q", tkn.GetDescription())
	}
	assertReopenMatchesLiveModel(t, repo, file)

	if err := repo.DeleteRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "bob", Idp: "one.example.com"}); err != nil {
		t.Fatalf("delete remote user: %v", err)
	}
	assertReopenMatchesLiveModel(t, repo, file)

	if users, err := repo.FindRemoteUsers(ctx, otherInitiator, ""); err != nil || len(users) != 1 || users[0].Id.GetOpaqueId() != "carol" {
		t.Fatalf("other initiator data lost: users=%v err=%v", users, err)
	}
}

func TestJSONNoOpDeleteLeavesBytesUnchanged(t *testing.T) {
	repo, ctx, file, initiator := seedJSONMutationRepository(t)
	before := mustReadFile(t, file)

	if err := repo.DeleteRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "ghost", Idp: "ghost.example.com"}); err != nil {
		t.Fatalf("no-op delete must succeed: %v", err)
	}
	if after := mustReadFile(t, file); after != before {
		t.Fatal("no-op delete must not rewrite the file")
	}
	assertNoInviteTempFiles(t, filepath.Dir(file))
}

func TestJSONDeleteRollbackSpareSliceCapacity(t *testing.T) {
	repo, ctx, file, initiator := seedJSONMutationRepository(t)
	mgr := managerFromRepo(t, repo)
	key := initiator.GetOpaqueId()

	if err := repo.AddRemoteUser(ctx, initiator, newRemoteUser("erin", "one.example.com")); err != nil {
		t.Fatalf("seed erin: %v", err)
	}

	valid := make([]*userpb.User, 0, 8)
	for _, user := range mgr.model.AcceptedUsers[key] {
		if invite.ValidateRemoteUser(user) == nil {
			valid = append(valid, user)
		}
	}
	users := make([]*userpb.User, len(valid), 8)
	copy(users, valid)
	mgr.model.AcceptedUsers[key] = users

	beforeSnap := snapshotLiveModel(t, mgr)
	beforeBytes := mustReadFile(t, file)
	savedPath, restore := blockJSONSaveAtConfiguredPath(t, file)
	if err := repo.DeleteRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "bob", Idp: "one.example.com"}); err == nil {
		t.Fatal("expected persistence failure, got nil")
	} else if !strings.Contains(err.Error(), "json: error saving model") {
		t.Fatalf("expected wrapped save error, got %v", err)
	}

	assertLiveSnapshotsEqual(t, beforeSnap, snapshotLiveModel(t, mgr))
	if afterBytes := mustReadFile(t, savedPath); afterBytes != beforeBytes {
		t.Fatal("file bytes changed after failed persistence")
	}
	assertNoInviteTempFiles(t, filepath.Dir(file))
	restore()

	liveUsers := mgr.model.AcceptedUsers[key]
	if len(liveUsers) != 3 {
		t.Fatalf("live slice length changed during failed delete: got %d", len(liveUsers))
	}
	if liveUsers[1].Id.GetOpaqueId() != "bob" {
		t.Fatalf("swap-with-last mutated live backing array: index 1 is %q", liveUsers[1].Id.GetOpaqueId())
	}
}

func TestJSONSavePreservesFileMode(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "invites.json")
	mustWriteFile(t, file, `{}`)
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}

	repo := newRepositoryAtFile(t, file)
	ctx := context.Background()
	initiator := newInitiatorID()
	if err := repo.AddRemoteUser(ctx, initiator, newRemoteUser("alice", "one.example.com")); err != nil {
		t.Fatalf("add remote user: %v", err)
	}

	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("expected mode 0600 after save, got %o", info.Mode().Perm())
	}
}

func TestJSONSaveThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "invites-target.json")
	link := filepath.Join(dir, "invites.json")
	mustWriteFile(t, target, `{}`)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	repo := newRepositoryAtFile(t, link)
	ctx := context.Background()
	initiator := newInitiatorID()
	if err := repo.AddRemoteUser(ctx, initiator, newRemoteUser("alice", "one.example.com")); err != nil {
		t.Fatalf("add through symlink: %v", err)
	}

	linkInfo, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if linkInfo.Mode()&fs.ModeSymlink == 0 {
		t.Fatal("configured path must remain a symlink")
	}

	targetData, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(targetData), "alice") {
		t.Fatalf("symlink target was not updated: %q", string(targetData))
	}

	reloaded := newRepositoryAtFile(t, link)
	if _, err := reloaded.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "alice", Idp: "one.example.com"}); err != nil {
		t.Fatalf("reopen through symlink failed: %v", err)
	}
	assertNoInviteTempFiles(t, dir)
}

func TestJSONConcurrentReadWrite(t *testing.T) {
	repo := newJSONRepository(t)
	ctx := context.Background()
	initiator := newInitiatorID()
	if err := repo.AddRemoteUser(ctx, initiator, newRemoteUser("alice", "one.example.com")); err != nil {
		t.Fatal(err)
	}

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := repo.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: "alice", Idp: "one.example.com"}); err != nil {
				if _, ok := err.(errtypes.NotFound); !ok {
					errCh <- err
				}
			}
			if _, err := repo.FindRemoteUsers(ctx, initiator, ""); err != nil {
				errCh <- err
			}
			if _, err := repo.ListTokens(ctx, initiator); err != nil {
				errCh <- err
			}
		}(i)

		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			user := newRemoteUser(fmt.Sprintf("worker-%d", i), "one.example.com")
			if err := repo.AddRemoteUser(ctx, initiator, user); err != nil {
				if !errors.Is(err, invite.ErrUserAlreadyAccepted) {
					errCh <- err
				}
			}
		}(i)

		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := repo.AddToken(ctx, &invitepb.InviteToken{
				Token:      fmt.Sprintf("token-%d", i),
				UserId:     initiator,
				Expiration: &typespb.Timestamp{Seconds: uint64(time.Now().Add(24 * time.Hour).Unix())},
			}); err != nil {
				errCh <- err
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent operation failed: %v", err)
		}
	}

	users, err := repo.FindRemoteUsers(ctx, initiator, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range users {
		if invite.ValidateRemoteUser(user) != nil {
			t.Fatalf("observed invalid user in concurrent reads: %+v", user)
		}
	}
	tokens, err := repo.ListTokens(ctx, initiator)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range tokens {
		if invite.ValidateInviteToken(token) != nil {
			t.Fatalf("observed invalid token in concurrent reads: %+v", token)
		}
	}
}
