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

package ocdav

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	userv1beta1 "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/signing"
	"github.com/cs3org/reva/v3/pkg/spaces"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc"
)

func TestResolveLinkTarget(t *testing.T) {
	const root = "/eos/user/e/einstein"
	tests := []struct {
		name    string
		link    string
		target  string
		windows bool
		want    string
		wantOK  bool
	}{
		{"sibling", root + "/a/l", "b", false, root + "/a/b", true},
		{"up to root", root + "/a/l", "..", false, root, true},
		{"up one, down", root + "/a/b/l", "../c/d.txt", false, root + "/a/c/d.txt", true},
		{"dot slash", root + "/l", "./x", false, root + "/x", true},
		{"escapes root", root + "/a/l", "../../x", false, "", false},
		{"escapes into a sibling space with same prefix", root + "/l", "../einstein2/x", false, "", false},
		{"absolute", root + "/l", root + "/x", false, "", false},
		{"self", root + "/a/l", "../a/l", false, "", false},
		{"empty", root + "/l", "", false, "", false},
		{"windows relative", root + "/a/l.lnk", `..\Docs\r.docx`, true, root + "/Docs/r.docx", true},
		{"windows escapes", root + "/l.lnk", `..\x`, true, "", false},
		{"windows drive", root + "/l.lnk", `C:\Users\x`, true, "", false},
		{"windows drive relative", root + "/l.lnk", `C:x`, true, "", false},
		{"windows unc", root + "/l.lnk", `\\server\share\x`, true, "", false},
		{"windows rooted", root + "/l.lnk", `\x`, true, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := resolveLinkTarget(tt.link, tt.target, root, tt.windows)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("got (%q, %v), want (%q, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestLinkRoot(t *testing.T) {
	root := "/eos/user/e/einstein"
	md := &provider.ResourceInfo{Path: root + "/a/l", Id: &provider.ResourceId{SpaceId: spaces.EncodeSpaceID(root)}}
	if got, ok := linkRoot(context.Background(), md); !ok || got != root {
		t.Errorf("space root: got (%q, %v)", got, ok)
	}

	pub := context.WithValue(context.Background(), ctxPublicLink, "tok")
	md = &provider.ResourceInfo{Path: "/public/tok/a/l", Id: &provider.ResourceId{SpaceId: spaces.EncodeSpaceID(root)}}
	if got, ok := linkRoot(pub, md); !ok || got != "/public/tok" {
		t.Errorf("public link root: got (%q, %v)", got, ok)
	}
	md = &provider.ResourceInfo{Path: "/public/tokx/a/l"}
	if _, ok := linkRoot(pub, md); ok {
		t.Errorf("public link root must match the whole token")
	}

	if _, ok := linkRoot(context.Background(), &provider.ResourceInfo{Path: "/x"}); ok {
		t.Errorf("no space id must not give a root")
	}
}

func TestMdToPropResponseLinks(t *testing.T) {
	root := "/eos/user/e/einstein"
	s := &svc{c: &Config{EnableLinkTargets: true}}
	ctx := appctx.ContextSetUser(context.Background(), &userv1beta1.User{
		Id:       &userv1beta1.UserId{OpaqueId: "einstein", Idp: "cern.ch"},
		Username: "einstein",
	})
	spaceID := spaces.EncodeSpaceID(root)
	parent := &provider.ResourceInfo{Path: root + "/a", Type: provider.ResourceType_RESOURCE_TYPE_CONTAINER}
	newLink := func(name, target string) *provider.ResourceInfo {
		return &provider.ResourceInfo{
			Path:   root + "/a/" + name,
			Id:     &provider.ResourceId{SpaceId: spaceID, OpaqueId: name},
			Type:   provider.ResourceType_RESOURCE_TYPE_SYMLINK,
			Target: target,
		}
	}
	mds := []*provider.ResourceInfo{
		newLink("in", "../b/my file.txt"),
		newLink("out", "../../x"),
		newLink("abs", "/eos/project/x"),
		newLink("abs-in-space", root+"/b"),
		{Path: root + "/a/f", Id: &provider.ResourceId{SpaceId: spaceID}, Type: provider.ResourceType_RESOURCE_TYPE_FILE},
	}
	pf := &propfindXML{Prop: propfindProps{
		{Space: _nsOwncloud, Local: _propLinkType},
		{Space: _nsOwncloud, Local: _propLinkTarget},
	}}
	links := s.resolveLinks(ctx, mds)

	tests := []struct {
		md         *provider.ResourceInfo
		wantType   string
		wantTarget string
	}{
		{mds[0], "symlink", "/remote.php/dav/files/einstein/b/my%20file.txt"},
		{mds[1], "symlink", ""},
		// no dav base in the context, as with the legacy /webdav endpoint
		{mds[2], "symlink", ""},
		{mds[3], "symlink", "/remote.php/dav/files/einstein/b"},
		{mds[4], "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.md.Path, func(t *testing.T) {
			res, err := s.mdToPropResponse(ctx, pf, tt.md, parent, "", "/remote.php/dav/files/einstein/a", nil, nil, links)
			if err != nil {
				t.Fatalf("mdToPropResponse failed: %v", err)
			}
			checkProp := func(name, want string) {
				status, value := findProp(t, res, name)
				if want == "" {
					if status != "HTTP/1.1 404 Not Found" {
						t.Errorf("%s: expected 404, got %q in %q", name, value, status)
					}
				} else if status != "HTTP/1.1 200 OK" || value != want {
					t.Errorf("%s: expected %q, got %q in %q", name, want, value, status)
				}
			}
			checkProp("oc:link-type", tt.wantType)
			checkProp("oc:link-target", tt.wantTarget)
		})
	}

	t.Run("disabled", func(t *testing.T) {
		s := &svc{c: &Config{}}
		if links := s.resolveLinks(ctx, mds); links != nil {
			t.Errorf("expected no links when disabled, got %v", links)
		}
	})
}

func TestSpaceHref(t *testing.T) {
	space := "/eos/project/c/cernbox"
	info := func(p string, typ provider.ResourceType) *provider.ResourceInfo {
		return &provider.ResourceInfo{
			Path: p,
			Type: typ,
			Id:   &provider.ResourceId{StorageId: "eosproject", SpaceId: spaces.EncodeSpaceID(space), OpaqueId: "1"},
		}
	}
	driveID := spaces.EncodeStorageSpaceID("eosproject", spaces.EncodeSpaceID(space))

	got, ok := spaceHref("/remote.php/dav", info(space+"/docs/my file.txt", provider.ResourceType_RESOURCE_TYPE_FILE))
	if want := "/remote.php/dav/spaces/" + driveID + "/docs/my%20file.txt"; !ok || got != want {
		t.Errorf("file: got (%q, %v), want %q", got, ok, want)
	}
	got, ok = spaceHref("/remote.php/dav", info(space+"/docs", provider.ResourceType_RESOURCE_TYPE_CONTAINER))
	if want := "/remote.php/dav/spaces/" + driveID + "/docs/"; !ok || got != want {
		t.Errorf("folder: got (%q, %v), want %q", got, ok, want)
	}
	if _, ok := spaceHref("/remote.php/dav", info("/eos/project/c/other/x", provider.ResourceType_RESOURCE_TYPE_FILE)); ok {
		t.Errorf("a path outside of its space must not get an href")
	}
	if _, ok := spaceHref("", info(space+"/x", provider.ResourceType_RESOURCE_TYPE_FILE)); ok {
		t.Errorf("no dav base must not give an href")
	}
	noStorage := info(space+"/x", provider.ResourceType_RESOURCE_TYPE_FILE)
	noStorage.Id.StorageId = ""
	if _, ok := spaceHref("/remote.php/dav", noStorage); ok {
		t.Errorf("no storage id must not give an href")
	}
}

func TestResolveLinksPublicAbsolute(t *testing.T) {
	s := &svc{c: &Config{EnableLinkTargets: true}}
	ctx := context.WithValue(context.Background(), ctxPublicLink, "tok")
	ctx = context.WithValue(ctx, ctxKeyDavBaseURI, "/remote.php/dav")
	md := &provider.ResourceInfo{
		Path:   "/public/tok/l",
		Type:   provider.ResourceType_RESOURCE_TYPE_SYMLINK,
		Target: "/public/tok/x",
	}
	links := s.resolveLinks(ctx, []*provider.ResourceInfo{md})
	if li := links[md.Path]; li == nil || li.TargetPath != "" || li.TargetHref != "" {
		t.Errorf("absolute targets must stay opaque in public links, got %+v", li)
	}
}

// TestResolveLinkHref covers the redirect used by a direct GET or HEAD on a
// link, as opposed to the PROPFIND property exposed by resolveLinks/
// mdToPropResponse: it must land on the same href a PROPFIND-aware client
// would have navigated to.
func TestResolveLinkHref(t *testing.T) {
	const root = "/eos/user/e/einstein"
	s := &svc{c: &Config{EnableLinkTargets: true}}
	ctx := context.WithValue(context.Background(), ctxKeyDavBaseURI, "/remote.php/dav")
	spaceID := spaces.EncodeSpaceID(root)
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	t.Run("in-space absolute target", func(t *testing.T) {
		md := &provider.ResourceInfo{
			Path:   root + "/a/abs-in-space",
			Id:     &provider.ResourceId{SpaceId: spaceID, OpaqueId: "abs-in-space"},
			Type:   provider.ResourceType_RESOURCE_TYPE_SYMLINK,
			Target: root + "/b",
		}
		gatewayClient := mockgateway.NewMockGatewayAPIClient(t)
		gatewayClient.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
				if req.Ref.GetPath() != root+"/b" {
					t.Errorf("unexpected stat path %q", req.Ref.GetPath())
				}
				return &provider.StatResponse{
					Status: &rpc.Status{Code: rpc.Code_CODE_OK},
					Info: &provider.ResourceInfo{
						Path: root + "/b",
						Id:   &provider.ResourceId{StorageId: "eoshome-e", SpaceId: spaceID, OpaqueId: "2"},
						Type: provider.ResourceType_RESOURCE_TYPE_CONTAINER,
					},
				}, nil
			})
		stampGateway(gatewayClient)

		href, ok := s.resolveLinkHref(ctx, req, md)
		want := "/remote.php/dav/spaces/" + spaces.EncodeStorageSpaceID("eoshome-e", spaceID) + "/b/"
		if !ok || href != want {
			t.Errorf("got (%q, %v), want (%q, true)", href, ok, want)
		}
	})

	t.Run("relative target within root", func(t *testing.T) {
		md := &provider.ResourceInfo{
			Path:   root + "/a/rel",
			Id:     &provider.ResourceId{SpaceId: spaceID, OpaqueId: "rel"},
			Type:   provider.ResourceType_RESOURCE_TYPE_SYMLINK,
			Target: "../b/my file.txt",
		}
		gatewayClient := mockgateway.NewMockGatewayAPIClient(t)
		gatewayClient.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
				return &provider.StatResponse{
					Status: &rpc.Status{Code: rpc.Code_CODE_OK},
					Info: &provider.ResourceInfo{
						Path: req.Ref.GetPath(),
						Id:   &provider.ResourceId{StorageId: "eoshome-e", SpaceId: spaceID, OpaqueId: "3"},
						Type: provider.ResourceType_RESOURCE_TYPE_FILE,
					},
				}, nil
			})
		stampGateway(gatewayClient)

		href, ok := s.resolveLinkHref(ctx, req, md)
		want := "/remote.php/dav/spaces/" + spaces.EncodeStorageSpaceID("eoshome-e", spaceID) + "/b/my%20file.txt"
		if !ok || href != want {
			t.Errorf("got (%q, %v), want (%q, true)", href, ok, want)
		}
	})

	t.Run("not a link", func(t *testing.T) {
		md := &provider.ResourceInfo{
			Path: root + "/a/f",
			Id:   &provider.ResourceId{SpaceId: spaceID},
			Type: provider.ResourceType_RESOURCE_TYPE_FILE,
		}
		if _, ok := s.resolveLinkHref(ctx, req, md); ok {
			t.Errorf("a plain file must not resolve to a link href")
		}
	})

	t.Run("opaque link", func(t *testing.T) {
		md := &provider.ResourceInfo{
			Path:   root + "/a/out",
			Id:     &provider.ResourceId{SpaceId: spaceID, OpaqueId: "out"},
			Type:   provider.ResourceType_RESOURCE_TYPE_SYMLINK,
			Target: "../../x",
		}
		if _, ok := s.resolveLinkHref(ctx, req, md); ok {
			t.Errorf("a link escaping its root must stay opaque")
		}
	})

	t.Run("disabled", func(t *testing.T) {
		disabled := &svc{c: &Config{}}
		md := &provider.ResourceInfo{
			Path:   root + "/a/abs-in-space",
			Id:     &provider.ResourceId{SpaceId: spaceID, OpaqueId: "abs-in-space"},
			Type:   provider.ResourceType_RESOURCE_TYPE_SYMLINK,
			Target: root + "/b",
		}
		if _, ok := disabled.resolveLinkHref(ctx, req, md); ok {
			t.Errorf("a disabled config must not resolve any link href")
		}
	})
}

func TestPublicHref(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxPublicLink, "tok")
	ctx = context.WithValue(ctx, ctxKeyBaseURI, "/remote.php/dav/public-files")
	file := provider.ResourceType_RESOURCE_TYPE_FILE
	dir := provider.ResourceType_RESOURCE_TYPE_CONTAINER

	tests := []struct {
		name string
		path string
		typ  provider.ResourceType
		want string
		ok   bool
	}{
		{"file", "/public/tok/a/my file.txt", file, "/remote.php/dav/public-files/tok/a/my%20file.txt", true},
		{"folder", "/public/tok/a", dir, "/remote.php/dav/public-files/tok/a/", true},
		{"root of the link", "/public/tok", dir, "/remote.php/dav/public-files/tok/", true},
		{"other token", "/public/other/a", file, "", false},
		{"unrelated prefix", "/public/token2/a", file, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := publicHref(ctx, &provider.ResourceInfo{Path: tt.path, Type: tt.typ})
			if ok != tt.ok || got != tt.want {
				t.Errorf("got (%q, %v), want (%q, %v)", got, ok, tt.want, tt.ok)
			}
		})
	}
	if _, ok := publicHref(context.Background(), &provider.ResourceInfo{Path: "/public/tok/a"}); ok {
		t.Errorf("a request that is not a public link must not give a public href")
	}
}

// TestResolveLinkHrefPublic covers a link within a public link whose target
// is stat'ed under /public/<token> but, as the public storage provider
// reports it, carries the space id of the owner.
func TestResolveLinkHrefPublic(t *testing.T) {
	const root = "/eos/user/e/einstein"
	s := &svc{c: &Config{EnableLinkTargets: true, SigningKeySecret: "01234567890123456789012345678901"}}
	ctx := context.WithValue(context.Background(), ctxPublicLink, "tok")
	ctx = context.WithValue(ctx, ctxKeyBaseURI, "/remote.php/dav/public-files")
	ctx = context.WithValue(ctx, ctxKeyDavBaseURI, "/remote.php/dav")
	ctx = appctx.ContextSetUser(ctx, &userv1beta1.User{Username: "public"})
	spaceID := spaces.EncodeSpaceID(root)
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	md := &provider.ResourceInfo{
		Path:   "/public/tok/a/l",
		Id:     &provider.ResourceId{StorageId: "public", SpaceId: spaceID, OpaqueId: "l"},
		Type:   provider.ResourceType_RESOURCE_TYPE_SYMLINK,
		Target: "../x",
	}
	gatewayClient := mockgateway.NewMockGatewayAPIClient(t)
	gatewayClient.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
			if req.Ref.GetPath() != "/public/tok/x" {
				t.Errorf("unexpected stat path %q", req.Ref.GetPath())
			}
			return &provider.StatResponse{
				Status: &rpc.Status{Code: rpc.Code_CODE_OK},
				Info: &provider.ResourceInfo{
					Path: "/public/tok/x",
					Id:   &provider.ResourceId{StorageId: "public", SpaceId: spaceID, OpaqueId: "x"},
					Type: provider.ResourceType_RESOURCE_TYPE_CONTAINER,
				},
			}, nil
		})
	stampGateway(gatewayClient)

	href, ok := s.resolveLinkHref(ctx, req, md)
	// public-files is not behind the signed_url authentication: no signature
	const want = "/remote.php/dav/public-files/tok/x/"
	if !ok || href != want {
		t.Errorf("got (%q, %v), want (%q, true)", href, ok, want)
	}
}

// TestSignRedirectHref covers the credential a direct GET or HEAD redirect to
// a link's target carries, when the service is configured with a signing
// key secret: the request a client's browser issues natively when it
// follows the redirect does not carry whatever credential authenticated the
// request that triggered it (e.g. a signed URL, bound to that request's own
// URL), so the target href must carry its own.
func TestSignRedirectHref(t *testing.T) {
	const secret = "01234567890123456789012345678901"
	u := &userv1beta1.User{Username: "einstein"}
	ctx := appctx.ContextSetUser(context.Background(), u)
	const bareHref = "/remote.php/dav/spaces/x/Corner%20cases/"

	t.Run("not configured", func(t *testing.T) {
		s := &svc{c: &Config{}}
		req := httptest.NewRequest(http.MethodGet, "https://example.org/x", nil)
		if href := s.signRedirectHref(ctx, req, bareHref); href != bareHref {
			t.Errorf("an unconfigured secret must leave href untouched, got %q", href)
		}
	})

	t.Run("no user in context", func(t *testing.T) {
		s := &svc{c: &Config{SigningKeySecret: secret}}
		req := httptest.NewRequest(http.MethodGet, "https://example.org/x", nil)
		if href := s.signRedirectHref(context.Background(), req, bareHref); href != bareHref {
			t.Errorf("without a user in context href must stay untouched, got %q", href)
		}
	})

	t.Run("uppercases percent-encoding hex", func(t *testing.T) {
		// encodePath emits lowercase hex, the signed_url verifier signs uppercase
		s := &svc{c: &Config{SigningKeySecret: secret}}
		req := httptest.NewRequest(http.MethodGet, "https://cbox.example/x", nil)
		req.Host = "cbox.example"

		href := s.signRedirectHref(ctx, req, "/remote.php/dav/spaces/x/%c3%a9t%c3%a9%2b")
		hrefURL, err := url.Parse(href)
		if err != nil {
			t.Fatalf("invalid href %q: %v", href, err)
		}
		const wantPath = "/remote.php/dav/spaces/x/%C3%A9t%C3%A9%2B"
		if got := hrefURL.EscapedPath(); got != wantPath {
			t.Errorf("path = %q, want %q", got, wantPath)
		}
		q := hrefURL.Query()
		signingKey := signing.DeriveSigningKey(u, secret, q.Get("OC-Date"))
		toSign := "https://cbox.example" + wantPath + "?OC-Credential=" +
			url.QueryEscape(u.Username) + "&OC-Date=" + url.QueryEscape(q.Get("OC-Date")) +
			"&OC-Expires=" + linkRedirectExpirySeconds + "&OC-Verb=" + http.MethodGet
		if want := signing.Sign(toSign, signingKey); q.Get("OC-Signature") != want {
			t.Errorf("OC-Signature = %q, want %q", q.Get("OC-Signature"), want)
		}
	})

	t.Run("signs and verifies", func(t *testing.T) {
		s := &svc{c: &Config{SigningKeySecret: secret}}
		req := httptest.NewRequest(http.MethodGet, "https://cbox.example/remote.php/dav/x", nil)
		req.Host = "cbox.example"

		href := s.signRedirectHref(ctx, req, bareHref)

		hrefURL, err := url.Parse(href)
		if err != nil {
			t.Fatalf("invalid href %q: %v", href, err)
		}
		if got := hrefURL.EscapedPath(); got != "/remote.php/dav/spaces/x/Corner%20cases/" {
			t.Errorf("signing must not alter the path, got %q", got)
		}
		q := hrefURL.Query()
		if got := q.Get("OC-Credential"); got != u.Username {
			t.Errorf("OC-Credential = %q, want %q", got, u.Username)
		}
		if got := q.Get("OC-Verb"); got != http.MethodGet {
			t.Errorf("OC-Verb = %q, want %q", got, http.MethodGet)
		}
		date := q.Get("OC-Date")
		if _, err := time.Parse(time.RFC3339, date); err != nil {
			t.Errorf("OC-Date = %q is not RFC3339: %v", date, err)
		}
		if got := q.Get("OC-Expires"); got != linkRedirectExpirySeconds {
			t.Errorf("OC-Expires = %q, want %q", got, linkRedirectExpirySeconds)
		}

		// Recompute the signature with the same primitives the signed_url
		// authentication strategy verifies incoming requests with (see
		// SignedURLAuthenticator.signatureIsValid), to confirm the minted
		// href is actually acceptable, not just shaped like one.
		signingKey := signing.DeriveSigningKey(u, secret, date)
		toSign := "https://" + req.Host + hrefURL.EscapedPath() + "?OC-Credential=" +
			url.QueryEscape(u.Username) + "&OC-Date=" + url.QueryEscape(date) +
			"&OC-Expires=" + linkRedirectExpirySeconds + "&OC-Verb=" + http.MethodGet
		want := signing.Sign(toSign, signingKey)
		if got := q.Get("OC-Signature"); got != want {
			t.Errorf("OC-Signature = %q, want %q", got, want)
		}
	})
}
