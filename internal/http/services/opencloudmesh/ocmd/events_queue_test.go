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

package ocmd_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/notifications"
	"github.com/cs3org/reva/v3/pkg/notifications/backends"
	"github.com/cs3org/reva/v3/pkg/notifications/handlers"
	"github.com/cs3org/reva/v3/pkg/notifications/model"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type eventRecorder chan model.Envelope

func (eventRecorder) Name() string { return "recorder" }

func (record eventRecorder) Send(ctx context.Context, envelope model.Envelope) error {
	select {
	case record <- envelope:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

const (
	contactEvent     = "fixture-contact-removed"
	withdrawnEvent   = "fixture-share-withdrawn"
	permissionsEvent = "fixture-permissions-changed"
)

func TestCommittedSignedEffectsReachNotificationWorker(t *testing.T) {
	addr := os.Getenv("REVA_OCM_EVENTS_NATS")
	if addr == "" {
		t.Skip("disposable local JetStream fixture is absent")
	}
	parsed, err := url.Parse(addr)
	if err != nil || parsed.Scheme != "nats" || parsed.User != nil || parsed.Port() == "" ||
		!net.ParseIP(parsed.Hostname()).IsLoopback() || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		t.Fatal("JetStream fixture must be a loopback NATS address")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conf := backends.NATSConfig{Address: addr, Namespace: "ocm-events-" + uuid.NewString()}
	owner := &userpb.UserId{OpaqueId: "local@directory", Idp: "fixture-directory", TenantId: "fixture-tenant", Type: userpb.UserType_USER_TYPE_PRIMARY}
	local := &userpb.User{Id: owner, Mail: "recipient@example.invalid"}
	e := newEnvWithEvents(t, "sql", &conf, local)
	repo, _ := mountContacts(t, e, contactEvent)

	recorder := make(eventRecorder, 8)
	worker, err := notifications.NewWorker(nil, handlers.NewDispatcher(recorder), notifications.WorkerConfig{
		OwnerID: "ocm-events-fixture",
		EventRules: map[string]model.EventRule{
			contactEvent:     {Type: model.TypeDirect, Handlers: map[string]model.HandlerRule{recorder.Name(): {}}},
			withdrawnEvent:   {Type: model.TypeDirect, Handlers: map[string]model.HandlerRule{recorder.Name(): {}}},
			permissionsEvent: {Type: model.TypeDirect, Handlers: map[string]model.HandlerRule{recorder.Name(): {}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := backends.NewNATSListener(conf, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if err := listener.Start(ctx, worker.Handle); err != nil {
		t.Fatal(err)
	}
	probe, err := nats.Connect(addr, nats.Timeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(probe.Close)
	js, err := probe.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	lastSequence := func() uint64 {
		t.Helper()
		stream, err := js.StreamInfo(listener.Stream())
		if err != nil {
			t.Fatal(err)
		}
		return stream.State.LastSeq
	}

	expectEvent := func(name string, count uint64) {
		t.Helper()
		select {
		case event := <-recorder:
			daemon := &userpb.UserId{OpaqueId: "ocm-notification-service"}
			require.NotEmpty(t, event.ID)
			require.Equal(t, name, event.EventType)
			require.Equal(t, model.TypeDirect, event.Type)
			require.Equal(t, notifications.UserIDString(daemon), event.SubmittingUser)
			require.Empty(t, event.TemplateData)
			require.Len(t, event.Recipients, 1)
			require.True(t, proto.Equal(event.Recipients[0], local), "unexpected event recipient")
		case <-ctx.Done():
			t.Fatalf("worker did not receive committed %s", name)
		}
		require.Equal(t, count, lastSequence())
	}
	deliver := func(body string) {
		t.Helper()
		require.Equal(t, http.StatusCreated, e.notify(t, "127.0.0.1:1234", body, true))
	}

	peer := &userpb.UserId{OpaqueId: "peer-user", Idp: e.origin, Type: userpb.UserType_USER_TYPE_FEDERATED}
	unrelated := proto.CloneOf(owner)
	unrelated.OpaqueId = "other"
	for _, user := range []*userpb.UserId{owner, unrelated} {
		require.NoError(t, repo.AddRemoteUser(ctx, user, &userpb.User{Id: peer}))
	}
	body, err := json.Marshal(map[string]any{
		"notificationType": "CONTACT_REMOVED", "senderDomain": e.origin, "shareType": "user",
		"notification": map[string]any{"user": map[string]string{
			"userId": peer.OpaqueId + "@" + e.origin, "targetUserId": owner.OpaqueId + "@receiver.example.org:8443",
		}},
	})
	require.NoError(t, err)
	deliver(string(body))
	expectEvent(contactEvent, 1)
	deliver(string(body))
	require.Equal(t, uint64(1), lastSequence())
	_, err = repo.GetRemoteUser(ctx, unrelated, peer)
	require.NoError(t, err)

	stored := e.storeFor(t, owner, e.origin, "worker-grant", "grant-secret")
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: stored.Id}}
	permissionNotice := func(rights string) string {
		return fmt.Sprintf(`{"notificationType":"SHARE_CHANGE_PERMISSION","senderDomain":%q,"resourceType":"file","shareType":"user","notification":{"file":{"providerId":"worker-grant","permissions":%s}}}`, e.origin, rights)
	}
	deliver(permissionNotice(`["read"]`))
	require.Equal(t, uint64(1), lastSequence(), "equivalent viewer snapshot published an event")
	change := permissionNotice(`["read","write"]`)
	deliver(change)
	expectEvent(permissionsEvent, 2)
	deliver(change)
	require.Equal(t, uint64(2), lastSequence())
	updated, err := e.repo.GetReceivedShare(ctx, local, ref)
	require.NoError(t, err)
	want, err := share.ParseWebDAVPermissions([]string{"read", "write"})
	require.NoError(t, err)
	require.True(t, proto.Equal(want, updated.GetProtocols()[0].GetWebdavOptions().GetPermissions()))

	withdraw := unshared(e.origin, "worker-grant", "file")
	deliver(withdraw)
	expectEvent(withdrawnEvent, 3)
	deliver(withdraw)
	require.Equal(t, uint64(3), lastSequence())
	_, err = e.repo.GetReceivedShare(ctx, local, ref)
	require.ErrorIs(t, err, share.ErrShareNotFound)

	// A stored claim for another tenant must never select this directory mailbox.
	wrongTenant := proto.CloneOf(owner)
	wrongTenant.TenantId = "other-tenant"
	e.storeFor(t, wrongTenant, e.origin, "different-tenant", "grant-secret")
	deliver(unshared(e.origin, "different-tenant", "file"))
	require.Equal(t, uint64(3), lastSequence())
	select {
	case event := <-recorder:
		t.Fatalf("worker received an unexpected %s event", event.EventType)
	default:
	}
}
