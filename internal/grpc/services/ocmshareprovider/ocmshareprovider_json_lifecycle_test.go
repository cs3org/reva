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
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	incomingpb "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	providerpb "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/internal/grpc/services/ocmincoming"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	ocmclient "github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/cs3org/reva/v3/pkg/ocm/embedded"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/cs3org/reva/v3/pkg/ocm/share/repository/json"
	"google.golang.org/genproto/protobuf/field_mask"
)

func acceptJSON(t *testing.T, repo share.Repository, user *userpb.User, id *ocm.ShareId) *share.StateNotice {
	t.Helper()
	update, err := repo.UpdateReceivedShare(
		share.WithStateNotice(t.Context()),
		user,
		&ocm.ReceivedShare{Id: id, State: ocm.ShareState_SHARE_STATE_ACCEPTED},
		&field_mask.FieldMask{Paths: []string{"state"}},
	)
	if err != nil || update == nil || update.ClaimStateNotice == nil {
		t.Fatalf("acceptance = %v, err = %v", update, err)
	}
	proof := update.ClaimStateNotice()
	if proof == nil || !proof.StillCurrent() {
		t.Fatal("acceptance gave no current proof")
	}
	return proof
}

func TestJSONProviderConstructionFailure(t *testing.T) {
	for _, stage := range []string{"embedded driver", "signing key"} {
		t.Run(stage, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "shares.json")
			peer := openJSONRepo(t, file)
			user := &userpb.User{Id: &userpb.UserId{OpaqueId: "marie"}}
			row, err := peer.StoreReceivedShare(t.Context(), &ocm.ReceivedShare{
				RemoteShareId: "peer-grant",
				Creator:       &userpb.UserId{OpaqueId: "alice", Idp: "provider.example.org"},
				State:         ocm.ShareState_SHARE_STATE_PENDING,
				Grantee: &providerpb.Grantee{
					Type: providerpb.GranteeType_GRANTEE_TYPE_USER,
					Id:   &providerpb.Grantee_UserId{UserId: user.Id},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			proof := acceptJSON(t, peer, user, row.Id)

			const driver = "json-construction"
			setupErr := errors.New("transferrer unavailable")
			var opened share.Repository
			withTestDrivers(t, driver,
				func(ctx context.Context, cfg map[string]any) (share.Repository, error) {
					repo, err := jsonrepo.New(ctx, cfg)
					if err != nil {
						return nil, err
					}
					opened = repo
					t.Cleanup(func() {
						if err := repo.(io.Closer).Close(); err != nil {
							t.Error(err)
						}
					})
					return repo, nil
				},
				func(context.Context, map[string]any) (embedded.Transferrer, error) {
					if stage == "embedded driver" {
						return nil, setupErr
					}
					return noopTransferrer{}, nil
				},
			)
			missing := filepath.Join(t.TempDir(), "missing.pem")
			svc, err := New(t.Context(), map[string]any{
				"driver":          driver,
				"drivers":         map[string]any{driver: map[string]any{"file": file}},
				"embedded_driver": driver,
				"gatewaysvc":      "localhost:0",
				"provider_domain": "sender.example",
				"webdav_endpoint": testWebDAVRoot,
				"signing_key":     missing,
			})
			if svc != nil {
				if err := svc.Close(); err != nil {
					t.Error(err)
				}
				t.Fatal("construction unexpectedly succeeded")
			}
			if opened == nil {
				t.Fatalf("failed before repository allocation: %v", err)
			}
			if stage == "embedded driver" {
				if !errors.Is(err, setupErr) {
					t.Fatalf("transferrer error lost: %v", err)
				}
			} else {
				var pathErr *os.PathError
				if !errors.As(err, &pathErr) || pathErr.Path != missing || !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected the missing key error, got %v", err)
				}
			}
			if _, err := opened.ListReceivedShares(t.Context(), user, nil); err == nil {
				t.Error("failed constructor left its repository usable")
			}
			rows, err := peer.ListReceivedShares(t.Context(), user, nil)
			if err != nil || len(rows) != 1 || !proof.StillCurrent() {
				t.Fatalf("live peer lost its grant or proof: %v", err)
			}
			if err := peer.(io.Closer).Close(); err != nil {
				t.Fatal(err)
			}
			if proof.StillCurrent() {
				t.Fatal("failed constructor retained a reference after peer close")
			}
		})
	}
}

func TestJSONServiceShutdownDuringDiscovery(t *testing.T) {
	file := filepath.Join(t.TempDir(), "shares.json")
	drivers := map[string]any{"json": map[string]any{"file": file}}
	incoming, err := ocmincoming.New(t.Context(), map[string]any{"drivers": drivers})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := incoming.Close(); err != nil {
			t.Error(err)
		}
	})
	provider, err := New(t.Context(), map[string]any{
		"drivers":         drivers,
		"embedded_driver": testDriverName,
		"gatewaysvc":      "localhost:0",
		"provider_domain": "sender.example",
		"webdav_endpoint": testWebDAVRoot,
		"signing_key":     writeKeyFile(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := provider.Close(); err != nil {
			t.Error(err)
		}
	})
	svc := provider.(*service)
	notifier := svc.notifier.(*ocmd.AsyncNotifier)
	notifier.Client = ocmd.NewPublicOnlyClientWithConfig(ocmclient.TransportConfig{
		Timeout: time.Minute, AllowLoopback: true,
	})
	jwks, err := notifier.Key.JWKS()
	if err != nil {
		t.Fatal(err)
	}
	peer := newNotifyPeer(t, jwks)
	entered, canceled, unblock := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(unblock)
	peer.mu.Lock()
	peer.holdDiscovery = func(ctx context.Context) {
		close(entered)
		select {
		case <-ctx.Done():
			close(canceled)
		case <-unblock:
		}
	}
	peer.mu.Unlock()

	user := &userpb.User{Id: &userpb.UserId{OpaqueId: "marie", Idp: svc.conf.ProviderDomain}}
	sender := &userpb.UserId{OpaqueId: "alice", Idp: peer.host()}
	api := incoming.(incomingpb.OcmIncomingAPIServer)
	receive := func(id string) *ocm.ShareId {
		t.Helper()
		res, err := api.CreateOCMIncomingShare(t.Context(), &incomingpb.CreateOCMIncomingShareRequest{
			ResourceId: id, Name: "doc", Sender: sender, Owner: sender, ShareWith: user.Id,
			RecipientType:      ocm.RecipientType_RECIPIENT_TYPE_USER,
			SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
		})
		if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK || res.GetId() == "" {
			t.Fatalf("incoming grant = %v, err = %v", res, err)
		}
		return &ocm.ShareId{OpaqueId: res.Id}
	}
	sibling := acceptJSON(t, svc.repo, user, receive("sibling"))
	id := receive("active")
	proof := acceptJSON(t, svc.repo, user, id)

	released := make(chan bool, 1)
	release := proof.Release
	proof.Release = func() {
		// If the repository closes first, the worker sees an already retired proof.
		current := proof.StillCurrent()
		release()
		released <- current
	}
	notice, err := (ocmd.ShareStateNotification{
		Type: ocmd.NotificationShareAccepted, SenderDomain: svc.conf.ProviderDomain,
		ResourceType: "file", ShareType: "user", ProviderID: "active", StateNotice: proof,
	}).Build()
	if err != nil {
		t.Fatal(err)
	}
	if got := notifier.NewNotification(t.Context(), peer.host(), notice); got != (ocmd.SendResult{}) {
		t.Fatalf("admission = %+v", got)
	}
	waitNoticeStage(t, entered, "worker did not enter discovery")
	if err := incoming.Close(); err != nil {
		t.Fatal(err)
	}
	rows, err := svc.repo.ListReceivedShares(t.Context(), user, nil)
	if err != nil || len(rows) != 2 || !proof.StillCurrent() || !sibling.StillCurrent() {
		t.Fatalf("incoming close affected provider: %v", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- provider.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not join the worker")
	}
	select {
	case current := <-released:
		if !current {
			t.Error("repository closed before the worker released its proof")
		}
	default:
		t.Error("provider returned before worker release")
	}
	waitNoticeStage(t, canceled, "provider did not cancel discovery")
	if proof.StillCurrent() || sibling.StillCurrent() {
		t.Error("service teardown left a proof current")
	}
	if _, err := svc.repo.ListReceivedShares(t.Context(), user, nil); err == nil {
		t.Error("provider repository still usable")
	}
	want := ocmd.SendResult{Outcome: ocmd.SendPostFailed, Failure: ocmd.FailureCanceled}
	if got := notifier.NewNotification(t.Context(), peer.host(), notice); got != want {
		t.Errorf("post-close admission = %+v", got)
	}
	requireNotices(t, peer)
	reopened := openJSONRepo(t, file)
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: id}}
	stored, err := reopened.GetReceivedShare(t.Context(), user, ref)
	if err != nil || stored.GetState() != ocm.ShareState_SHARE_STATE_ACCEPTED || sibling.StillCurrent() {
		t.Fatalf("reopened row = %v, err = %v", stored, err)
	}
}
