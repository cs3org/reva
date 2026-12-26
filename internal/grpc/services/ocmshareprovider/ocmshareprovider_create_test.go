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

package ocmshareprovider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	providerpb "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
)

func TestCreateOCMShareInvalidRecipient(t *testing.T) {
	stampGateway(&statGateway{info: &providerpb.ResourceInfo{}})
	ctx := appctx.ContextSetUser(t.Context(), einstein)
	repo := &capturingRepo{}
	svc := &service{conf: &config{ProviderDomain: "sender.example"}, repo: repo}
	for _, id := range []*userpb.UserId{
		{OpaqueId: "marie@peer:443"},
		{OpaqueId: "marie", Idp: "peer"},
		{OpaqueId: strings.Repeat("界", 247), Idp: "peer:443"},
	} {
		resp, err := svc.CreateOCMShare(ctx, &ocm.CreateOCMShareRequest{
			Grantee:               &providerpb.Grantee{Type: providerpb.GranteeType_GRANTEE_TYPE_USER, Id: &providerpb.Grantee_UserId{UserId: id}},
			RecipientMeshProvider: &ocmprovider.ProviderInfo{Domain: "peer:443"},
		})
		if err != nil || resp.GetStatus().GetCode() != rpc.Code_CODE_INVALID_ARGUMENT || repo.idN != 0 {
			t.Fatalf("recipient %v: got %v, %v, allocated %d IDs", id, resp, err, repo.idN)
		}
	}
}

func TestReceivedShareFiltersRequireProvider(t *testing.T) {
	ctx := appctx.ContextSetUser(t.Context(), einstein)
	id := &userpb.UserId{OpaqueId: "marie@peer.example"}
	for _, filter := range []*ocm.ListReceivedOCMSharesRequest_Filter{
		{Term: &ocm.ListReceivedOCMSharesRequest_Filter_Creator{Creator: id}},
		{Term: &ocm.ListReceivedOCMSharesRequest_Filter_Owner{Owner: id}},
	} {
		res, err := (&service{}).ListReceivedOCMShares(ctx, &ocm.ListReceivedOCMSharesRequest{Filters: []*ocm.ListReceivedOCMSharesRequest_Filter{filter}})
		if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_INVALID_ARGUMENT {
			t.Fatalf("unqualified filter: %v, %v", res.GetStatus(), err)
		}
	}
}

func TestShareKeyRequiresExactRecipient(t *testing.T) {
	forEachRepo(t, func(t *testing.T, s *service, _ *recordingNotifier, ctx context.Context) {
		stored := storeOutgoing(t, s, ctx)
		id := &userpb.UserId{OpaqueId: marie.OpaqueId, Idp: "Peer.example", Type: marie.Type}
		ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Key{Key: &ocm.ShareKey{
			Owner: stored.Owner, ResourceId: stored.ResourceId,
			Grantee: &providerpb.Grantee{Type: providerpb.GranteeType_GRANTEE_TYPE_USER, Id: &providerpb.Grantee_UserId{UserId: id}},
		}}}
		res, err := s.GetOCMShare(ctx, &ocm.GetOCMShareRequest{Ref: ref})
		if err != nil || res.GetShare().GetId().GetOpaqueId() != stored.Id.OpaqueId {
			t.Fatalf("lookup: %v, %v", res.GetStatus(), err)
		}
		id.Idp = ""
		deleted, err := s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: ref})
		if err != nil || deleted.GetStatus().GetCode() != rpc.Code_CODE_INVALID_ARGUMENT {
			t.Fatalf("unqualified removal: %v, %v", deleted, err)
		}
	})
}

func TestCreateOCMShareWireAndStoreMatch(t *testing.T) {
	wire, stored, _, _ := shareFixture{
		offer: false,
		methods: []*ocm.AccessMethod{
			webdavMethod(),
			webappMethod(),
		},
		disco: capableDiscovery(),
	}.run(t)
	id := stored.GetGrantee().GetUserId()
	if wire.ShareWith != "marie@https://remote.example@remote.example" || wire.Owner != "owner@sender.example@sender.example" || wire.Sender != "einstein@sender.example@sender.example" ||
		id.GetOpaqueId() != "marie@https://remote.example" || id.GetIdp() != "remote.example" {
		t.Fatalf("recipient %q, owner %q, sender %q, stored grantee %v", wire.ShareWith, wire.Owner, wire.Sender, id)
	}
	if want := ocmd.ParseResourceType(wire.ResourceType); stored.SharedResourceType != want || wire.ResourceType != "file" {
		t.Fatalf("stored type %v, sent %q", stored.SharedResourceType, wire.ResourceType)
	}
	assertNoWebapp(t, wire, stored)
	assertWebDAVRetained(t, wire, stored)
	if len(stored.AccessMethods) != 1 {
		t.Fatalf("stored methods = %d, want the webdav-only offer", len(stored.AccessMethods))
	}
	if countKind(wire.Protocols, "webdav") != 1 || countKind(wire.Protocols, "webapp") != 0 {
		t.Fatalf("wire protocols = %#v", wire.Protocols)
	}
}

func TestCreateOCMShareOpenerIgnoresOpaqueID(t *testing.T) {
	ids := []string{"opaque-aaa", "opaque-bbb"}
	var uris []string
	for _, id := range ids {
		wire, _, _, _ := shareFixture{
			offer:   true,
			shareID: id,
			methods: []*ocm.AccessMethod{webdavMethod(), webappMethod()},
			disco:   capableDiscovery(),
		}.run(t)
		got := webapps(wire.Protocols)
		if len(got) != 1 {
			t.Fatalf("id %s webapps = %d", id, len(got))
		}
		if got[0].URI != testOpener {
			t.Fatalf("id %s uri = %q", id, got[0].URI)
		}
		if strings.Contains(got[0].URI, id) || strings.Contains(got[0].URI, "/lab") {
			t.Fatalf("uri %q contains share id or /lab", got[0].URI)
		}
		if !slicesEqual(got[0].Targets, []string{"blank"}) {
			t.Fatalf("id %s targets = %#v", id, got[0].Targets)
		}
		uris = append(uris, got[0].URI)
	}
	if uris[0] != uris[1] {
		t.Fatalf("openers differ: %q vs %q", uris[0], uris[1])
	}
}

func TestCreateOCMShareRemoteFailureDoesNotStore(t *testing.T) {
	t.Run("rejection", func(t *testing.T) {
		shareFixture{
			offer:      true,
			methods:    []*ocm.AccessMethod{webdavMethod(), webappMethod()},
			disco:      capableDiscovery(),
			postStatus: http.StatusBadRequest,
		}.run(t)
	})
	t.Run("transport", func(t *testing.T) {
		shareFixture{
			offer:    true,
			methods:  []*ocm.AccessMethod{webdavMethod(), webappMethod()},
			disco:    capableDiscovery(),
			dropPost: true,
		}.run(t)
	})
}

func TestCreateOCMShareConfiguredNameEscapesOnWire(t *testing.T) {
	wire, stored, _, _ := shareFixture{
		offer:   true,
		name:    testQuotedName,
		methods: []*ocm.AccessMethod{webdavMethod(), webappMethod()},
		disco:   capableDiscovery(),
	}.run(t)
	got := webapps(wire.Protocols)
	if len(got) != 1 || len(got[0].Apps) != 1 || got[0].Apps[0].Name != testQuotedName {
		t.Fatalf("wire apps = %#v, want %q", got, testQuotedName)
	}
	if storedWebapp(t, stored) == nil {
		t.Fatal("stored share lost the webapp access method")
	}
}

func TestCreateOCMShareRepeatedCreates(t *testing.T) {
	methods := []*ocm.AccessMethod{webdavMethod(), webappMethod()}
	firstWire, firstStored, _, _ := shareFixture{
		offer:   true,
		methods: methods,
		disco:   capableDiscovery(),
	}.run(t)
	firstStored.AccessMethods[1].GetWebappOptions().Requirements[0] = "mutated-stored"
	if share.DefaultWebappRequirements[0] != reqMustExchangeToken {
		t.Fatal("mutating a stored share changed the package default")
	}

	secondWire, secondStored, repo, _ := shareFixture{
		offer:   true,
		methods: methods,
		disco:   capableDiscovery(),
	}.run(t)
	if repo.storeN != 1 {
		t.Fatalf("second create stores = %d, want 1", repo.storeN)
	}
	if !slicesEqual(webapps(secondWire.Protocols)[0].Requirements, share.DefaultWebappRequirements) {
		t.Fatalf("second wire requirements = %#v", webapps(secondWire.Protocols)[0].Requirements)
	}
	if !slicesEqual(storedWebapp(t, secondStored).Requirements, share.DefaultWebappRequirements) {
		t.Fatalf("second stored requirements = %#v", storedWebapp(t, secondStored).Requirements)
	}
	if webapps(firstWire.Protocols)[0].URI != webapps(secondWire.Protocols)[0].URI {
		t.Fatal("repeated creates changed the opener")
	}
}

func TestWebappProtocolBuilderDoesNotDefaultRequirements(t *testing.T) {
	svc := &service{conf: &config{WebAppEndpoint: testOpener}}
	protocol := svc.getWebappProtocol(&ocm.Share{Token: secretMarker}, &ocm.AccessMethod_WebappOptions{
		WebappOptions: &ocm.WebappAccessMethod{
			Permissions: viewerPerm(),
		},
	}, nil)
	raw, err := json.Marshal(protocol)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "apps") {
		t.Fatalf("empty apps were serialized: %s", raw)
	}
	if protocol.URI != testOpener {
		t.Fatalf("uri = %q", protocol.URI)
	}
	if strings.Contains(protocol.URI, "/lab") {
		t.Fatalf("uri %q is not the bare endpoint", protocol.URI)
	}
	if !slicesEqual(protocol.Targets, []string{"blank"}) {
		t.Fatalf("targets = %#v", protocol.Targets)
	}
	if len(protocol.Requirements) != 0 {
		t.Fatalf("wire builder defaulted requirements: %#v", protocol.Requirements)
	}
	protocol.Targets[0] = "mutated"
	protocol.Requirements = append(protocol.Requirements, "mutated")
	if share.DefaultWebappTargets[0] != "blank" {
		t.Fatal("wire target mutation changed the package default")
	}
}
