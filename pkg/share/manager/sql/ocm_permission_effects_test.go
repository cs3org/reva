// Copyright 2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.

package sql

import (
	"context"
	"errors"
	"testing"
	"time"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"google.golang.org/protobuf/proto"
)

func TestActiveWebDAVPermissionEffects(t *testing.T) {
	forEachDialectConfig(t, func(t *testing.T, cfg map[string]any) {
		ctx := context.Background()
		m := openOCMManager(t, cfg)
		owner := recipient("permission-user")
		owner.Id.TenantId = "fixture-tenant"
		for _, resourceType := range []ocm.SharedResourceType{file, ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER} {
			t.Run(resourceType.String(), func(t *testing.T) {
				rs := grantShare(owner, "remote.example:443", resourceType.String(), resourceType)
				// A sender's clock can be ahead. A change must not move mtime backwards.
				rs.Mtime = &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Add(time.Hour).Unix())}
				rs.Grantee.GetUserId().Type = owner.Id.Type
				selector := &share.GrantWithdrawal{Origin: rs.Creator.Idp, RemoteShareID: rs.RemoteShareId, ResourceType: resourceType, RecipientType: rs.RecipientType}
				written, err := share.ParseWebDAVPermissions([]string{"read", "write", "share"})
				if err != nil {
					t.Fatal(err)
				}
				stored := mustStore(t, m, rs)
				read := func() *ocm.ReceivedShare {
					t.Helper()
					got, err := m.GetReceivedShare(ctx, owner, idRef(stored.Id))
					if err != nil {
						t.Fatal(err)
					}
					return got
				}
				before := read()
				check := func(snapshot *ocm.SharePermissions) {
					t.Helper()
					receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, snapshot)
					if err != nil || receipt == nil || !receipt.Changed {
						t.Fatalf("permission effect receipt=%v err=%v", receipt, err)
					}
					if len(receipt.Recipients) != 1 || !proto.Equal(receipt.Recipients[0], owner.Id) {
						t.Fatalf("wrong committed recipient: %v", receipt.Recipients)
					}
					if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, snapshot); err != nil || receipt == nil || receipt.Changed || len(receipt.Recipients) != 0 {
						t.Fatalf("duplicate receipt=%v err=%v", receipt, err)
					}
					expected := proto.Clone(before).(*ocm.ReceivedShare)
					expectedSnapshot := snapshot
					if snapshot.Permissions == nil {
						expectedSnapshot = &ocm.SharePermissions{Permissions: &provider.ResourcePermissions{}, Reshare: snapshot.Reshare}
					}
					expected.Protocols[0].GetWebdavOptions().Permissions = expectedSnapshot
					if !proto.Equal(read(), expected) {
						t.Fatal("unexpected projection or descriptor change")
					}
				}
				narrow, err := share.ParseWebDAVPermissions([]string{"read", "delete", "share"})
				if err != nil {
					t.Fatal(err)
				}
				wrong := *selector
				wrong.ResourceType = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED
				if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, &wrong, narrow); err != nil || receipt == nil || receipt.Changed || len(receipt.Recipients) != 0 || !proto.Equal(before, read()) {
					t.Fatalf("foreign type receipt=%v err=%v", receipt, err)
				}
				if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, nil); receipt != nil ||
					!errors.Is(err, share.ErrInvalidGrantIdentity) || !proto.Equal(before, read()) {
					t.Fatalf("absent snapshot receipt=%v err=%v", receipt, err)
				}
				var unsupported errtypes.NotSupported
				for _, p := range []*provider.ResourcePermissions{{Stat: true}, {AddGrant: true}} {
					unrepresentable := &ocm.SharePermissions{Permissions: p}
					receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, unrepresentable)
					if receipt != nil || !errors.As(err, &unsupported) {
						t.Fatalf("unrepresentable typed snapshot %v receipt=%v err=%v", p, receipt, err)
					}
					if !proto.Equal(before, read()) {
						t.Fatal("unrepresentable typed snapshot changed the grant")
					}
				}
				updateOnly := &ocm.SharePermissions{Permissions: &provider.ResourcePermissions{
					GetPath: true, Stat: true, ListContainer: true, InitiateFileDownload: true, InitiateFileUpload: true,
				}}
				createOnly := &ocm.SharePermissions{Permissions: &provider.ResourcePermissions{
					GetPath: true, Stat: true, ListContainer: true, InitiateFileDownload: true, CreateContainer: true,
				}}
				for _, asymmetric := range []*ocm.SharePermissions{updateOnly, createOnly} {
					if resourceType == file && asymmetric == updateOnly {
						continue
					}
					receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, asymmetric)
					if receipt != nil || !errors.As(err, &unsupported) || !proto.Equal(before, read()) {
						t.Fatalf("asymmetric snapshot changed grant: %v receipt=%v err=%v", asymmetric, receipt, err)
					}
				}

				check(written)
				if resourceType == file {
					check(updateOnly)
				} else {
					paired, err := share.ParseWebDAVPermissions([]string{"read", "create", "update"})
					if err != nil {
						t.Fatal(err)
					}
					check(paired)
				}
				check(narrow)
				check(&ocm.SharePermissions{})
				if _, err := m.WithdrawReceivedGrant(ctx, selector); err != nil {
					t.Fatal(err)
				}
				if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, narrow); err != nil || receipt == nil || receipt.Changed || len(receipt.Recipients) != 0 {
					t.Fatalf("delayed permission effect receipt=%v err=%v", receipt, err)
				}
				assertProjectionCount(t, m, stored.Id.OpaqueId, 0)
			})
		}
		mixed := grantShare(owner, "remote.example:443", "mixed", file)
		mixed.Protocols = append(mixed.Protocols, share.NewWebappProtocol("https://app.example/", "fixture", &provider.ResourcePermissions{Stat: true}, nil, nil, "", nil))
		stored := mustStore(t, m, mixed)
		before, err := m.GetReceivedShare(ctx, owner, idRef(stored.Id))
		if err != nil {
			t.Fatal(err)
		}
		selector := &share.GrantWithdrawal{Origin: mixed.Creator.Idp, RemoteShareID: mixed.RemoteShareId, ResourceType: file, RecipientType: mixed.RecipientType}
		var unsupported errtypes.NotSupported
		if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, &ocm.SharePermissions{}); receipt != nil || !errors.As(err, &unsupported) {
			t.Fatalf("mixed receipt=%v err=%v", receipt, err)
		}
		after, err := m.GetReceivedShare(ctx, owner, idRef(stored.Id))
		if err != nil || !proto.Equal(before, after) {
			t.Fatalf("mixed grant changed: %v", err)
		}

		appOnly := grantShare(owner, "remote.example:443", "webapp-only", file)
		appOnly.Protocols = mixed.Protocols[1:]
		stored = mustStore(t, m, appOnly)
		before, err = m.GetReceivedShare(ctx, owner, idRef(stored.Id))
		if err != nil {
			t.Fatal(err)
		}
		selector.RemoteShareID = appOnly.RemoteShareId
		if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, &ocm.SharePermissions{}); receipt != nil || !errors.Is(err, share.ErrReceivedGrantWithoutWebDAV) {
			t.Fatalf("Webapp-only grant receipt=%v err=%v", receipt, err)
		}
		after, err = m.GetReceivedShare(ctx, owner, idRef(stored.Id))
		if err != nil || !proto.Equal(before, after) {
			t.Fatalf("Webapp-only grant changed: %v", err)
		}

		uncertain := grantShare(owner, "remote.example:443", "uncertain", file)
		mustStore(t, m, uncertain)
		fault := &commitFault{apply: true}
		withCommitFault(t, m, fault)
		fault.armed.Store(true)
		selector.RemoteShareID = uncertain.RemoteShareId
		var unknown *share.CommitUnknownError
		receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, &ocm.SharePermissions{})
		if receipt != nil || !errors.As(err, &unknown) || unknown.Observed != share.CommitObservedRequested {
			t.Fatalf("lost permission acknowledgment receipt=%v err=%v", receipt, err)
		}

	})
}

func TestUnchangedReadSnapshotIsNoOp(t *testing.T) {
	forEachDialect(t, func(t *testing.T, m *mgr) {
		ctx := context.Background()
		owner := recipient("read-snapshot-user")
		rs := grantShare(owner, "remote.example:443", "read-only", file)
		rs.Mtime = &typesv1beta1.Timestamp{Seconds: 1}
		stored := mustStore(t, m, rs)
		before, err := m.GetReceivedShare(ctx, owner, idRef(stored.Id))
		if err != nil {
			t.Fatal(err)
		}
		read, err := share.ParseWebDAVPermissions([]string{"read"})
		if err != nil {
			t.Fatal(err)
		}
		selector := &share.GrantWithdrawal{Origin: rs.Creator.Idp, RemoteShareID: rs.RemoteShareId, ResourceType: file, RecipientType: rs.RecipientType}
		if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, read); err != nil || receipt == nil || receipt.Changed || len(receipt.Recipients) != 0 {
			t.Fatalf("unchanged legacy viewer receipt=%v err=%v", receipt, err)
		}
		if after, err := m.GetReceivedShare(ctx, owner, idRef(stored.Id)); err != nil || !proto.Equal(before, after) {
			t.Fatalf("unchanged read rewrote the grant: %v", err)
		}
	})
}

func TestClearWebDAVSnapshotRemovesStoredContainerDelete(t *testing.T) {
	ctx := context.Background()
	m := openOCMManager(t, ocmTestConfig(t, "sqlite"))
	owner := recipient("container-delete")
	rs := grantShare(owner, "remote.example:443", "container-delete-only", ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER)
	stored := mustStore(t, m, rs)
	selector := &share.GrantWithdrawal{Origin: rs.Creator.Idp, RemoteShareID: rs.RemoteShareId, ResourceType: rs.SharedResourceType, RecipientType: rs.RecipientType}
	containerDelete := &ocm.SharePermissions{Permissions: &provider.ResourcePermissions{DeleteContainer: true}}
	if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, containerDelete); err != nil || receipt == nil || !receipt.Changed {
		t.Fatalf("seed container-delete permission receipt=%v err=%v", receipt, err)
	}
	read := func() *ocm.SharePermissions {
		t.Helper()
		got, err := m.GetReceivedShare(ctx, owner, idRef(stored.Id))
		if err != nil {
			t.Fatal(err)
		}
		return got.GetProtocols()[0].GetWebdavOptions().GetPermissions()
	}
	if got := read(); !proto.Equal(got, containerDelete) {
		t.Fatalf("typed grant = %v, want container delete only", got)
	}
	clear, err := share.ParseWebDAVPermissions([]string{})
	if err != nil {
		t.Fatal(err)
	}
	if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, clear); err != nil || receipt == nil || !receipt.Changed {
		t.Fatalf("clear changed=%v err=%v; stored snapshot=%v", receipt, err, read())
	}
	if got := read(); !proto.Equal(got, clear) {
		t.Fatalf("cleared snapshot = %v, want %v", got, clear)
	}
	if receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, clear); err != nil || receipt == nil || receipt.Changed {
		t.Fatalf("repeat clear changed=%v err=%v", receipt, err)
	}
}

func TestOrdinaryReceivedWebDAVRoleStorage(t *testing.T) {
	forEachDialect(t, func(t *testing.T, m *mgr) {
		owner := recipient("ordinary-share-recipient")
		for _, tc := range []struct {
			name  string
			names []string
			role  *permissions.Role
		}{
			{"read", []string{"read"}, permissions.NewViewerRole()},
			{"read-write", []string{"read", "write"}, permissions.NewEditorRole()},
			{"read-write-share", []string{"read", "write", "share"}, permissions.NewEditorRole()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				offer := &ocmd.WebDAV{
					URI: "https://peer.example/dav/ordinary", SharedSecret: "secret", Permissions: tc.names,
				}
				rs := grantShare(owner, "peer.example", tc.name, file)
				rs.Protocols[0] = offer.ToOCMProtocol()
				stored := mustStore(t, m, rs)
				got, err := m.GetReceivedShare(context.Background(), owner, idRef(stored.Id))
				if err != nil {
					t.Fatal(err)
				}
				want := &ocm.SharePermissions{Permissions: tc.role.CS3ResourcePermissions()}
				if actual := got.GetProtocols()[0].GetWebdavOptions().GetPermissions(); !proto.Equal(want, actual) {
					t.Fatalf("admitted permissions = %v, want %v", actual, want)
				}
			})
		}
	})
}

func TestReceivedWebDAVLegacyRoleNotification(t *testing.T) {
	forEachDialect(t, func(t *testing.T, m *mgr) {
		ctx := context.Background()
		owner := recipient("legacy-role-notification")
		readWrite, err := share.ParseWebDAVPermissions([]string{"read", "write"})
		if err != nil {
			t.Fatal(err)
		}
		withoutContainerDelete := proto.CloneOf(readWrite)
		withoutContainerDelete.Permissions.DeleteContainer = false
		for _, tc := range []struct {
			name    string
			offer   []string
			update  *ocm.SharePermissions
			changed bool
			want    *ocm.SharePermissions
		}{
			{"unchanged-editor", []string{"read", "write"}, readWrite, false, &ocm.SharePermissions{
				Permissions: permissions.NewEditorRole().CS3ResourcePermissions(),
			}},
			{"viewer-to-edit", []string{"read"}, readWrite, true, readWrite},
			{"separate-container-delete", []string{"read", "write"}, withoutContainerDelete, true, withoutContainerDelete},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rs := grantShare(owner, "peer.example", tc.name, file)
				rs.Protocols[0] = (&ocmd.WebDAV{
					URI: "https://peer.example/dav/legacy", SharedSecret: "secret", Permissions: tc.offer,
				}).ToOCMProtocol()
				stored := mustStore(t, m, rs)
				selector := &share.GrantWithdrawal{
					Origin: rs.Creator.Idp, RemoteShareID: rs.RemoteShareId,
					ResourceType: rs.SharedResourceType, RecipientType: rs.RecipientType,
				}
				receipt, err := m.ChangeReceivedWebDAVPermissions(ctx, selector, tc.update)
				if err != nil || receipt == nil || receipt.Changed != tc.changed {
					t.Fatalf("receipt=%v err=%v, want changed=%v", receipt, err, tc.changed)
				}
				if !tc.changed && len(receipt.Recipients) != 0 {
					t.Fatalf("no-op has recipients: %v", receipt.Recipients)
				}
				got, err := m.GetReceivedShare(ctx, owner, idRef(stored.Id))
				if err != nil {
					t.Fatal(err)
				}
				if actual := got.GetProtocols()[0].GetWebdavOptions().GetPermissions(); !proto.Equal(tc.want, actual) {
					t.Fatalf("permissions = %v, want %v", actual, tc.want)
				}
			})
		}
	})
}
