package gateway

import (
	"context"
	"testing"

	appprovider "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	appregistry "github.com/cs3org/go-cs3apis/cs3/app/registry/v1beta1"
	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/service"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type recordingApp struct {
	appregistry.RegistryAPIClient
	address string
	opened  []*provider.ResourceInfo
}

func (a *recordingApp) GetDefaultAppProviderForMimeType(context.Context, *appregistry.GetDefaultAppProviderForMimeTypeRequest, ...grpc.CallOption) (*appregistry.GetDefaultAppProviderForMimeTypeResponse, error) {
	return &appregistry.GetDefaultAppProviderForMimeTypeResponse{
		Status:   okStatus(),
		Provider: &appregistry.ProviderInfo{Address: a.address},
	}, nil
}

func (a *recordingApp) OpenInApp(_ context.Context, req *appprovider.OpenInAppRequest, _ ...grpc.CallOption) (*appprovider.OpenInAppResponse, error) {
	a.opened = append(a.opened, req.GetResourceInfo())
	return &appprovider.OpenInAppResponse{Status: okStatus()}, nil
}

func TestOpenInAppOpensFileInSharedFolder(t *testing.T) {
	const dir = "/home/MyShares/dir"
	const file = dir + "/a.txt"
	fileID := &provider.ResourceId{OpaqueId: "file-id"}
	storage := &pathStorage{infos: map[string]*provider.ResourceInfo{
		dir:  {Id: &provider.ResourceId{OpaqueId: "dir-id"}, Path: dir, Type: provider.ResourceType_RESOURCE_TYPE_CONTAINER},
		file: {Id: fileID, Path: file, Type: provider.ResourceType_RESOURCE_TYPE_FILE, MimeType: "text/plain"},
	}}
	endpoint := t.Name() + "/storage"
	app := &recordingApp{address: t.Name() + "/app"}
	service.SetClientAt(endpoint, storage)
	service.SetClientAt(app.address, app)
	t.Cleanup(func() {
		service.SetClientAt(endpoint, nil)
		service.SetClientAt(app.address, nil)
	})
	stampAppPeers(t, &fakeStorageRegistryServer{storageEndpoint: endpoint}, app)

	s := &svc{c: &config{ShareFolder: "MyShares"}}
	ctx := appctx.ContextSetToken(t.Context(), "test-token")
	res, err := s.OpenInApp(ctx, &gateway.OpenInAppRequest{Ref: &provider.Reference{Path: file}})
	if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK {
		t.Fatalf("OpenInApp: got %v, %v, want OK", res.GetStatus(), err)
	}
	if len(app.opened) != 1 {
		t.Fatalf("app received %d requests, want 1", len(app.opened))
	}
	got := app.opened[0]
	if got.GetPath() != file || !proto.Equal(got.GetId(), fileID) {
		t.Fatalf("app received %q (%v), want %q (%v)", got.GetPath(), got.GetId(), file, fileID)
	}
}

func TestOpenInAppRejectsUnresolvedReference(t *testing.T) {
	ctx := appctx.ContextSetToken(t.Context(), "test-token")
	ri := &provider.ResourceInfo{Type: provider.ResourceType_RESOURCE_TYPE_REFERENCE}
	res, err := (&svc{}).openLocalResources(ctx, ri, &gateway.OpenInAppRequest{})
	if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_INVALID_ARGUMENT {
		t.Fatalf("OpenInApp on an unresolved reference: got %v, %v, want INVALID_ARGUMENT", res.GetStatus(), err)
	}
}

func ocmScopeCtx(t *testing.T, appNames []string, withWebapp bool) context.Context {
	t.Helper()
	methods := []*ocm.AccessMethod{ocmshare.NewWebDavAccessMethod(nil, nil, nil)}
	if withWebapp {
		m := ocmshare.NewWebappAccessMethod(nil, nil)
		m.GetWebappOptions().AppNames = appNames
		methods = append(methods, m)
	}
	scopes, err := scope.AddCodeFlowOCMShareScope(&ocm.Share{
		Id:            &ocm.ShareId{OpaqueId: "share1"},
		Creator:       &userpb.UserId{OpaqueId: "owner"},
		AccessMethods: methods,
	}, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatal(err)
	}
	return appctx.ContextSetScopes(context.Background(), scopes)
}

func TestOfferedAppRestrictsRemoteOCMUsers(t *testing.T) {
	s := &svc{}

	t.Run("app offered on the share is accepted", func(t *testing.T) {
		got, err := s.offeredApp(ocmScopeCtx(t, []string{"Collabora", "CodiMD"}, true), nil, "CodiMD")
		if err != nil || got != "CodiMD" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("app not offered on the share is refused", func(t *testing.T) {
		if _, err := s.offeredApp(ocmScopeCtx(t, []string{"Collabora"}, true), nil, "CodiMD"); err == nil {
			t.Fatal("expected an error")
		}
	})
	t.Run("a share that offers no app refuses every app", func(t *testing.T) {
		if _, err := s.offeredApp(ocmScopeCtx(t, nil, true), nil, "CodiMD"); err == nil {
			t.Fatal("expected an error")
		}
	})
	t.Run("a share without a webapp offer is not restricted", func(t *testing.T) {
		got, err := s.offeredApp(ocmScopeCtx(t, nil, false), nil, "Anything")
		if err != nil || got != "Anything" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("a caller without OCM scopes is not restricted", func(t *testing.T) {
		got, err := s.offeredApp(context.Background(), nil, "Anything")
		if err != nil || got != "Anything" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}
