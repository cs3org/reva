package sql

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"

	//permissions "github.com/cs3org/reva/v3/pkg/cbox/utils"
	"github.com/cs3org/reva/v3/pkg/permissions"

	"github.com/cs3org/reva/v3/pkg/appctx"
	invitesql "github.com/cs3org/reva/v3/pkg/ocm/invite/repository/sql"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"google.golang.org/genproto/protobuf/field_mask"
	"google.golang.org/protobuf/proto"
)

// ===========================
// Helper functions for tests
// ===========================

// You can use testing.T, if you want to test the code without benchmarking
func setupSuiteOcmShares(tb testing.TB) (share.Repository, error, func(tb testing.TB)) {
	ctx := context.Background()
	dbName := "test_db.sqlite"
	cfg := map[string]any{
		"db_engine": "sqlite",
		"db_name":   dbName,
	}
	mgr, err := NewOCMShareManager(ctx, cfg)
	if err != nil {
		return nil, err, nil
	}

	// Return a function to teardown the test
	return mgr, nil, func(tb testing.TB) {
		log.Println("teardown suite")
		os.Remove(dbName)
	}
}

// Add resourceId parameter
func getOcmShare(accessMethods []*ocm.AccessMethod, grantee *provider.Grantee, creator *userpb.UserId, resourceId *provider.ResourceId, token string) *ocm.Share {

	return &ocm.Share{
		ResourceId: resourceId,
		Name:       "testshare",
		Token:      token,
		Grantee:    grantee,
		Owner:      creator,
		Creator:    creator,
		Ctime: &typesv1beta1.Timestamp{
			Seconds: uint64(time.Now().Unix()),
		},
		Mtime: &typesv1beta1.Timestamp{
			Seconds: uint64(time.Now().Unix()),
		},
		Expiration: &typesv1beta1.Timestamp{
			Seconds: uint64(time.Now().Add(24 * time.Hour).Unix()),
		},
		ShareType:     ocm.ShareType_SHARE_TYPE_USER,
		AccessMethods: accessMethods,
	}
}

// storeOcmShareWithID reserves an ID and stores the share, mirroring how the
// service always sets a pre-generated ID before calling StoreShare.
func storeOcmShareWithID(mgr share.Repository, ctx context.Context, s *ocm.Share) (*ocm.Share, error) {
	id, err := mgr.GenerateID(ctx)
	if err != nil {
		return nil, err
	}
	s.Id = id
	return mgr.StoreShare(ctx, s)
}

func getWebDavProtocol(uri string, sharedsecret string, perms *ocm.SharePermissions, role string) *ocm.Protocol {
	switch role {
	case "viewer":
		return share.NewWebDAVProtocol(uri, sharedsecret, perms, []ocm.AccessType{}, []string{})
	case "editor":
		return share.NewWebDAVProtocol(uri, sharedsecret, perms, []ocm.AccessType{}, []string{})
	}
	return nil
}

func getWebAppProtocol(appURL string, role string) *ocm.Protocol {
	var perms *provider.ResourcePermissions
	switch role {
	case "viewer":
		perms = permissions.NewViewerRole().CS3ResourcePermissions()
	case "editor":
		perms = permissions.NewEditorRole().CS3ResourcePermissions()
	default:
		return nil
	}
	return share.NewWebappProtocol(appURL, "sharedsecret", perms,
		share.DefaultWebappRequirements, share.DefaultWebappTargets, "", nil)
}

func getProtocols(ocsPermissions permissions.OcsPermissions, resource_type string, role string) []*ocm.Protocol {
	perms := &ocm.SharePermissions{
		Permissions: permissions.RoleFromOCSPermissions(ocsPermissions).CS3ResourcePermissions(), //conversions.IntTosharePerm(permissions, resource_type),
	}
	protocols := []*ocm.Protocol{
		getWebDavProtocol("https://webdav.example.com/remote.php/dav/shares/someid", "sharedsecret", perms, role),
		getWebAppProtocol("https://webapp.example.com/apps/files/?dir=/Shares/someid", role),
	}
	return protocols
}

func getOCMReceivedShare(user *userpb.User, grantee *provider.Grantee, resource_type string, role string, received_share_id string) *ocm.ReceivedShare {

	receivedShare := &ocm.ReceivedShare{

		Name:          "receivedshare",
		RemoteShareId: received_share_id,
		Grantee:       grantee,
		Owner:         user.Id,
		Creator:       user.Id,
		Ctime: &typesv1beta1.Timestamp{
			Seconds: uint64(time.Now().Unix()),
		},
		Mtime: &typesv1beta1.Timestamp{
			Seconds: uint64(time.Now().Unix()),
		},
		Expiration: &typesv1beta1.Timestamp{
			Seconds: uint64(time.Now().Add(24 * time.Hour).Unix()),
		},
		ShareType:    ocm.ShareType_SHARE_TYPE_USER,
		Protocols:    getProtocols(1, resource_type, role),
		ResourceType: provider.ResourceType_RESOURCE_TYPE_FILE,
	}
	return receivedShare
}

func getUserOcmShareGrantee(shareeId string) *provider.Grantee {
	sharee := &provider.Grantee{
		Type: provider.GranteeType_GRANTEE_TYPE_USER,
		Id: &provider.Grantee_UserId{
			UserId: &userpb.UserId{
				Type:     userpb.UserType_USER_TYPE_APPLICATION,
				OpaqueId: shareeId,
			},
		},
	}

	return sharee
}

func getOcmAccessMethods(role string) []*ocm.AccessMethod {
	switch role {
	case "viewer":
		return []*ocm.AccessMethod{
			share.NewWebDavAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), []ocm.AccessType{}, []string{}),
			share.NewWebappAccessMethod(
				permissions.NewViewerRole().CS3ResourcePermissions(),
				share.DefaultWebappRequirements),
		}
	case "editor":
		return []*ocm.AccessMethod{
			share.NewWebDavAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), []ocm.AccessType{}, []string{}),
			share.NewWebappAccessMethod(
				permissions.NewEditorRole().CS3ResourcePermissions(),
				share.DefaultWebappRequirements),
		}
	}
	return []*ocm.AccessMethod{}
}

func getResourceId() *provider.ResourceId {
	return &provider.ResourceId{
		StorageId: "storageid",
		OpaqueId:  "opaqueid",
	}
}

func getOcmAccessMethodsWithCodeFlow(role string) []*ocm.AccessMethod {
	reqs := []string{"must-exchange-token"}
	ats := []ocm.AccessType{ocm.AccessType_ACCESS_TYPE_REMOTE}
	switch role {
	case "viewer":
		return []*ocm.AccessMethod{
			share.NewWebDavAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), ats, reqs),
			share.NewWebappAccessMethod(
				permissions.NewViewerRole().CS3ResourcePermissions(),
				share.DefaultWebappRequirements),
		}
	case "editor":
		return []*ocm.AccessMethod{
			share.NewWebDavAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), ats, reqs),
			share.NewWebappAccessMethod(
				permissions.NewEditorRole().CS3ResourcePermissions(),
				share.DefaultWebappRequirements),
		}
	}
	return []*ocm.AccessMethod{}
}

func getOCMReceivedShareWithCodeFlow(user *userpb.User, grantee *provider.Grantee, receivedShareID string) *ocm.ReceivedShare {
	perms := &ocm.SharePermissions{
		Permissions: permissions.NewViewerRole().CS3ResourcePermissions(),
	}
	reqs := []string{"must-exchange-token"}
	ats := []ocm.AccessType{ocm.AccessType_ACCESS_TYPE_REMOTE}

	return &ocm.ReceivedShare{
		Name:          "receivedshare",
		RemoteShareId: receivedShareID,
		Grantee:       grantee,
		Owner:         user.Id,
		Creator:       user.Id,
		Ctime:         &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Unix())},
		Mtime:         &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Unix())},
		Expiration:    &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Add(24 * time.Hour).Unix())},
		ShareType:     ocm.ShareType_SHARE_TYPE_USER,
		ResourceType:  provider.ResourceType_RESOURCE_TYPE_FILE,
		Protocols: []*ocm.Protocol{
			share.NewWebDAVProtocol("https://webdav.example.com/remote.php/dav/shares/someid", "sharedsecret", perms, ats, reqs),
			share.NewWebappProtocol("https://webapp.example.com/apps/files/?dir=/Shares/someid", "sharedsecret",
				permissions.NewViewerRole().CS3ResourcePermissions(),
				share.DefaultWebappRequirements, share.DefaultWebappTargets, "", nil),
		},
	}
}

func findWebDAVAccessMethod(methods []*ocm.AccessMethod) *ocm.WebDAVAccessMethod {
	for _, m := range methods {
		if wdav, ok := m.Term.(*ocm.AccessMethod_WebdavOptions); ok {
			return wdav.WebdavOptions
		}
	}
	return nil
}

func findWebDAVProtocol(protocols []*ocm.Protocol) *ocm.WebDAVProtocol {
	for _, p := range protocols {
		if wdav, ok := p.Term.(*ocm.Protocol_WebdavOptions); ok {
			return wdav.WebdavOptions
		}
	}
	return nil
}

// ===========================
//        Actual tests
// ===========================

// The stores print failed queries to stdout.
func TestFailedQueriesDoNotPrintSecrets(t *testing.T) {
	out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer func(old *os.File) { os.Stdout = old }(os.Stdout)
	os.Stdout = out

	conf := map[string]any{"db_engine": "sqlite", "db_name": filepath.Join(t.TempDir(), "ocm.sqlite")}
	shares, err := NewOCMShareManager(t.Context(), conf)
	if err != nil {
		t.Fatal(err)
	}
	invites, err := invitesql.New(t.Context(), conf)
	if err != nil {
		t.Fatal(err)
	}
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Token{Token: "share-secret"}}
	if _, err := shares.GetShare(getUserContext("123456"), nil, ref); err == nil {
		t.Fatal("found a share")
	}
	if _, err := invites.GetToken(t.Context(), "invite-secret"); err == nil {
		t.Fatal("found an invite")
	}
	logs, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(logs), "record not found") != 2 || strings.Contains(string(logs), "-secret") {
		t.Fatalf("logs %s", logs)
	}
}

func TestGetOCMShareById(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethods("viewer")

	share, err := storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	ref := ocm.ShareReference{
		Spec: &ocm.ShareReference_Id{
			Id: share.Id,
		},
	}

	retrievedShare, err := mgr.GetShare(userctx, user, &ref)
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	if retrievedShare.Id.OpaqueId != share.Id.OpaqueId {
		t.Errorf("Expected share ID %s, got %s", share.Id.OpaqueId, retrievedShare.Id.OpaqueId)
	}
}

func TestStoreOCMShareWithPregeneratedID(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethods("viewer")

	id, err := mgr.GenerateID(userctx)
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	ocmshare := getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "sometoken")
	ocmshare.Id = id

	stored, err := mgr.StoreShare(userctx, ocmshare)
	if err != nil {
		t.Error(err)
		t.FailNow()
	}
	if stored.Id.OpaqueId != id.OpaqueId {
		t.Errorf("Expected share to be stored under pre-generated ID %s, got %s", id.OpaqueId, stored.Id.OpaqueId)
	}

	retrievedShare, err := mgr.GetShare(userctx, user, &ocm.ShareReference{
		Spec: &ocm.ShareReference_Id{
			Id: id,
		},
	})
	if err != nil {
		t.Error(err)
		t.FailNow()
	}
	if retrievedShare.Id.OpaqueId != id.OpaqueId {
		t.Errorf("Expected share ID %s, got %s", id.OpaqueId, retrievedShare.Id.OpaqueId)
	}
}

func TestGetOCMShareByIdAllowsFederatedGrantee(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	ownerCtx := getUserContext("owner1")
	owner, _ := appctx.ContextGetUser(ownerCtx)
	owner.Id.Idp = "cernbox1.docker"

	grantee := getUserOcmShareGrantee("michiel")
	grantee.GetUserId().Idp = "nextcloud1.docker"
	accessMethods := getOcmAccessMethods("viewer")

	share, err := storeOcmShareWithID(mgr, ownerCtx, getOcmShare(accessMethods, grantee, owner.Id, getResourceId(), "federatedtoken"))
	if err != nil {
		t.Fatal(err)
	}

	recipientCtx := getUserContext("michiel")
	recipient, _ := appctx.ContextGetUser(recipientCtx)
	recipient.Id.Idp = "nextcloud1.docker"

	ref := ocm.ShareReference{
		Spec: &ocm.ShareReference_Id{
			Id: share.Id,
		},
	}

	retrievedShare, err := mgr.GetShare(recipientCtx, recipient, &ref)
	if err != nil {
		t.Fatal(err)
	}

	if retrievedShare.Id.OpaqueId != share.Id.OpaqueId {
		t.Errorf("Expected share ID %s, got %s", share.Id.OpaqueId, retrievedShare.Id.OpaqueId)
	}
}

func TestGetOcmShareByKey(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethods("viewer")

	ref := ocm.ShareReference{
		Spec: &ocm.ShareReference_Key{
			Key: &ocm.ShareKey{
				Owner:      user.Id,
				ResourceId: getResourceId(),
				Grantee:    grantee,
			},
		},
	}

	share, err := storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	retrievedShare, err := mgr.GetShare(userctx, user, &ref)
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	if retrievedShare.Id.OpaqueId != share.Id.OpaqueId {
		t.Errorf("Expected share ID %s, got %s", share.Id.OpaqueId, retrievedShare.Id.OpaqueId)
	}
}

func TestGetOCMShareByToken(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethods("viewer")

	ref := ocm.ShareReference{
		Spec: &ocm.ShareReference_Token{
			Token: "sometoken",
		},
	}

	share, err := storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	retrievedShare, err := mgr.GetShare(userctx, user, &ref)
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	if retrievedShare.Id.OpaqueId != share.Id.OpaqueId {
		t.Errorf("Expected share ID %s, got %s", share.Id.OpaqueId, retrievedShare.Id.OpaqueId)
	}
}

func TestDoNotCreateTheSameShareTwice(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethods("viewer")

	_, err = storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	_, err = storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "sometoken"))
	if err == nil {
		t.Error("Expected error when creating the same share twice, but got none")
		t.FailNow()
	}
}

func TestListOCMShares(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee1 := getUserOcmShareGrantee("sharee1")
	grantee2 := getUserOcmShareGrantee("sharee2")
	accessMethods := getOcmAccessMethods("viewer")

	_, err = storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee1, user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	_, err = storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee2, user.Id, getResourceId(), "someothertoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	shares, err := mgr.ListShares(userctx, user, []*ocm.ListOCMSharesRequest_Filter{share.ResourceIDFilter(getResourceId())})
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	if len(shares) != 2 {
		t.Errorf("Expected 2 shares, got %d", len(shares))
	}
}

func TestStoreReceivedOCMShare(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("sharee1")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")

	receivedShare := getOCMReceivedShare(user, grantee, "file", "viewer", "someremoteshareid")

	storedReceivedShare, err := mgr.StoreReceivedShare(userctx, receivedShare)
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	ref := &ocm.ShareReference{
		Spec: &ocm.ShareReference_Id{
			Id: &ocm.ShareId{
				OpaqueId: storedReceivedShare.Id.OpaqueId,
			},
		},
	}

	share, err := mgr.GetReceivedShare(userctx, user, ref)

	if storedReceivedShare.Id.OpaqueId != share.Id.OpaqueId {
		t.Errorf("Expected received share ID %s, got %s", share.Id.OpaqueId, storedReceivedShare.Id.OpaqueId)
	}
}

func TestListOCMSharesReceived(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("sharee1")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")

	receivedShare1 := getOCMReceivedShare(user, grantee, "file", "viewer", "someremoteshareid")
	receivedShare2 := getOCMReceivedShare(user, grantee, "file", "editor", "someotherremoteshareid")
	receivedShare2.SharedResourceType = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER

	_, err = mgr.StoreReceivedShare(userctx, receivedShare1)
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	_, err = mgr.StoreReceivedShare(userctx, receivedShare2)
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	shares, err := mgr.ListReceivedShares(userctx, user, []*ocm.ListReceivedOCMSharesRequest_Filter{})
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	if len(shares) != 2 {
		t.Errorf("Expected 2 received shares, got %d", len(shares))
	}

	folders, err := mgr.ListReceivedShares(userctx, user, []*ocm.ListReceivedOCMSharesRequest_Filter{{
		Term: &ocm.ListReceivedOCMSharesRequest_Filter_SharedResourceType{SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER},
	}})
	if err != nil || len(folders) != 1 || folders[0].RemoteShareId != "someotherremoteshareid" {
		t.Errorf("Expected the shared folder, got %v, error %v", folders, err)
	}
}

func TestDeleteOCMShare(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethods("viewer")

	share, err := storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	ref := ocm.ShareReference{
		Spec: &ocm.ShareReference_Id{
			Id: share.Id,
		},
	}

	_, err = mgr.DeleteShare(userctx, user, &ref)
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	_, err = mgr.GetShare(userctx, user, &ref)
	if err == nil {
		t.Error("Expected error when getting a deleted share, but got none")
		t.FailNow()
	}
}

func TestDeleteOCMShareReturnsTheShare(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	if err != nil {
		t.Fatal(err)
	}
	defer teardown(t)

	userctx := getUserContext("123456")
	user := appctx.ContextMustGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	grantee.GetUserId().Idp = "peer.example.org"
	for token, byKey := range map[string]bool{"token1": false, "token2": true} {
		s, err := storeOcmShareWithID(mgr, userctx, getOcmShare(getOcmAccessMethods("viewer"), grantee, user.Id, getResourceId(), token))
		if err != nil {
			t.Fatal(err)
		}
		ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: s.Id}}
		if byKey {
			ref = &ocm.ShareReference{Spec: &ocm.ShareReference_Key{Key: &ocm.ShareKey{Owner: s.Owner, ResourceId: s.ResourceId, Grantee: s.Grantee}}}
		}
		// The recipient may read the share, but not delete it.
		if _, err := mgr.DeleteShare(userctx, &userpb.User{Id: grantee.GetUserId()}, ref); !errors.Is(err, share.ErrShareNotFound) {
			t.Fatalf("recipient: %v", err)
		}
		removed, err := mgr.DeleteShare(userctx, user, ref)
		if err != nil {
			t.Fatal(err)
		}
		if removed.Id.OpaqueId != s.Id.OpaqueId || removed.Grantee.GetUserId().GetIdp() != "peer.example.org" {
			t.Fatalf("removed %v", removed)
		}
		if _, err := mgr.DeleteShare(userctx, user, ref); !errors.Is(err, share.ErrShareNotFound) {
			t.Fatalf("second removal: %v", err)
		}
	}
}

func TestUpdateOCMShare(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethods("viewer")

	share, err := storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	ref := ocm.ShareReference{
		Spec: &ocm.ShareReference_Id{
			Id: share.Id,
		},
	}

	updatedShare, err := mgr.UpdateShare(userctx, user, &ref, &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{
			Expiration: &typesv1beta1.Timestamp{
				Seconds: uint64(time.Now().Add(48 * time.Hour).Unix()),
			},
		},
	})
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	if updatedShare.After.Expiration.Seconds <= share.Expiration.Seconds {
		t.Error("Expected expiration to be updated to a later time")
		t.FailNow()
	}
}

// A share whose expiration is removed has no expiration, not one in 1970.
func TestUpdateExpiration(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	if err != nil {
		t.Fatal(err)
	}
	defer teardown(t)

	ctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(ctx)
	stored, err := storeOcmShareWithID(mgr, ctx, getOcmShare(getOcmAccessMethods("viewer"), getUserOcmShareGrantee("sharee1"), user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Fatal(err)
	}
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: stored.Id}}
	date := &typesv1beta1.Timestamp{Seconds: 1900000000}
	// Over grpc a removed expiration arrives as an empty timestamp.
	for _, exp := range []*typesv1beta1.Timestamp{date, {}, date, nil} {
		if _, err := mgr.UpdateShare(ctx, user, ref, &ocm.UpdateOCMShareRequest_UpdateField{
			Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{Expiration: exp},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := mgr.GetShare(ctx, user, ref)
		if err != nil {
			t.Fatal(err)
		}
		want := date
		if exp.GetSeconds() == 0 {
			want = nil
		}
		if !proto.Equal(got.Expiration, want) {
			t.Errorf("set to %v: got %v, want %v", exp, got.Expiration, want)
		}
	}
}

func TestListOCMSharesWithOwnerFilter(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee1 := getUserOcmShareGrantee("sharee1")
	grantee2 := getUserOcmShareGrantee("sharee2")
	accessMethods := getOcmAccessMethods("viewer")

	_, err = storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee1, user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	u := &userpb.UserId{
		OpaqueId: "somename",
		Type:     userpb.UserType_USER_TYPE_APPLICATION,
	}

	_, err = storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee2, u, getResourceId(), "someothertoken"))
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	shares, err := mgr.ListShares(userctx, user, []*ocm.ListOCMSharesRequest_Filter{
		{
			Type: ocm.ListOCMSharesRequest_Filter_TYPE_OWNER,
			Term: &ocm.ListOCMSharesRequest_Filter_Owner{
				Owner: user.Id,
			},
		},
	})
	if err != nil {
		t.Error(err)
		t.FailNow()
	}

	if len(shares) != 1 {
		t.Errorf("Expected 2 shares, got %d", len(shares))
	}
}

func TestOutgoingShareRoundTripsRequirementsAndAccessTypes(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethodsWithCodeFlow("viewer")

	stored, err := storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "codeflowtoken"))
	if err != nil {
		t.Fatal(err)
	}

	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: stored.Id}}
	retrieved, err := mgr.GetShare(userctx, user, ref)
	if err != nil {
		t.Fatal(err)
	}

	wdav := findWebDAVAccessMethod(retrieved.AccessMethods)
	if wdav == nil {
		t.Fatal("expected WebDAV access method on retrieved share")
	}
	if len(wdav.Requirements) != 1 || wdav.Requirements[0] != "must-exchange-token" {
		t.Errorf("requirements: got %v, want [must-exchange-token]", wdav.Requirements)
	}
	if len(wdav.AccessTypes) != 1 || wdav.AccessTypes[0] != ocm.AccessType_ACCESS_TYPE_REMOTE {
		t.Errorf("access_types: got %v, want [ACCESS_TYPE_REMOTE]", wdav.AccessTypes)
	}
}

func TestReceivedShareRoundTripsRequirementsAndAccessTypes(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("sharee1")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")

	receivedShare := getOCMReceivedShareWithCodeFlow(user, grantee, "remote-cf-1")
	stored, err := mgr.StoreReceivedShare(userctx, receivedShare)
	if err != nil {
		t.Fatal(err)
	}

	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: stored.Id}}
	retrieved, err := mgr.GetReceivedShare(userctx, user, ref)
	if err != nil {
		t.Fatal(err)
	}

	wdav := findWebDAVProtocol(retrieved.Protocols)
	if wdav == nil {
		t.Fatal("expected WebDAV protocol on retrieved received share")
	}
	if len(wdav.Requirements) != 1 || wdav.Requirements[0] != "must-exchange-token" {
		t.Errorf("requirements: got %v, want [must-exchange-token]", wdav.Requirements)
	}
	if len(wdav.AccessTypes) != 1 || wdav.AccessTypes[0] != ocm.AccessType_ACCESS_TYPE_REMOTE {
		t.Errorf("access_types: got %v, want [ACCESS_TYPE_REMOTE]", wdav.AccessTypes)
	}
}

func TestUpdatePreservesRequirementsWhenFieldsOmitted(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethodsWithCodeFlow("viewer")

	stored, err := storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "cftoken-ocs"))
	if err != nil {
		t.Fatal(err)
	}

	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: stored.Id}}

	// OCS caller shape: sends Permissions only, omits Requirements and AccessTypes
	_, err = mgr.UpdateShare(userctx, user, ref, &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
			AccessMethods: &ocm.AccessMethod{
				Term: &ocm.AccessMethod_WebdavOptions{
					WebdavOptions: &ocm.WebDAVAccessMethod{
						Permissions: permissions.NewEditorRole().CS3ResourcePermissions(),
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	retrieved, err := mgr.GetShare(userctx, user, ref)
	if err != nil {
		t.Fatal(err)
	}

	wdav := findWebDAVAccessMethod(retrieved.AccessMethods)
	if wdav == nil {
		t.Fatal("expected WebDAV access method after update")
	}
	if len(wdav.Requirements) != 1 || wdav.Requirements[0] != "must-exchange-token" {
		t.Errorf("requirements lost after OCS-shape update: got %v", wdav.Requirements)
	}
	if len(wdav.AccessTypes) != 1 || wdav.AccessTypes[0] != ocm.AccessType_ACCESS_TYPE_REMOTE {
		t.Errorf("access_types lost after OCS-shape update: got %v", wdav.AccessTypes)
	}
}

func TestUpdatePreservesRequirementsWithExplicitEmptySlice(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethodsWithCodeFlow("viewer")

	stored, err := storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "cftoken-graph"))
	if err != nil {
		t.Fatal(err)
	}

	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: stored.Id}}

	// ocGraph/CLI caller shape: sends explicit Requirements: []string{}
	_, err = mgr.UpdateShare(userctx, user, ref, &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
			AccessMethods: &ocm.AccessMethod{
				Term: &ocm.AccessMethod_WebdavOptions{
					WebdavOptions: &ocm.WebDAVAccessMethod{
						Permissions:  permissions.NewEditorRole().CS3ResourcePermissions(),
						Requirements: []string{},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	retrieved, err := mgr.GetShare(userctx, user, ref)
	if err != nil {
		t.Fatal(err)
	}

	wdav := findWebDAVAccessMethod(retrieved.AccessMethods)
	if wdav == nil {
		t.Fatal("expected WebDAV access method after update")
	}
	if len(wdav.Requirements) != 1 || wdav.Requirements[0] != "must-exchange-token" {
		t.Errorf("requirements lost after ocGraph-shape update: got %v", wdav.Requirements)
	}
	if len(wdav.AccessTypes) != 1 || wdav.AccessTypes[0] != ocm.AccessType_ACCESS_TYPE_REMOTE {
		t.Errorf("access_types lost after ocGraph-shape update: got %v", wdav.AccessTypes)
	}
}

func TestUpdateRejectsDifferentRequirements(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	accessMethods := getOcmAccessMethodsWithCodeFlow("viewer")

	stored, err := storeOcmShareWithID(mgr, userctx, getOcmShare(accessMethods, grantee, user.Id, getResourceId(), "cftoken-reject"))
	if err != nil {
		t.Fatal(err)
	}

	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: stored.Id}}

	_, err = mgr.UpdateShare(userctx, user, ref, &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
			AccessMethods: &ocm.AccessMethod{
				Term: &ocm.AccessMethod_WebdavOptions{
					WebdavOptions: &ocm.WebDAVAccessMethod{
						Permissions:  permissions.NewEditorRole().CS3ResourcePermissions(),
						Requirements: []string{"something-different"},
					},
				},
			},
		},
	})
	if err == nil {
		t.Fatal("expected error when updating with different requirements, got nil")
	}
}

// webappCS3Permissions mirrors ocmd.Webapp.ToOCMProtocol. The SQL package
// does not import that HTTP package, so the expected flags live here.
func webappCS3Permissions(names []string) *provider.ResourcePermissions {
	perms := &provider.ResourcePermissions{}
	for _, name := range names {
		switch name {
		case "view":
			perms.GetPath = true
			perms.ListContainer = true
			perms.Stat = true
		case "read":
			perms.GetPath = true
			perms.ListContainer = true
			perms.Stat = true
			perms.InitiateFileDownload = true
		case "write":
			perms.InitiateFileUpload = true
		case "share":
			perms.AddGrant = true
		}
	}
	return perms
}

func findWebappAccessMethod(methods []*ocm.AccessMethod) *ocm.WebappAccessMethod {
	for _, method := range methods {
		if webapp, ok := method.Term.(*ocm.AccessMethod_WebappOptions); ok {
			return webapp.WebappOptions
		}
	}
	return nil
}

func findWebappProtocol(protocols []*ocm.Protocol) *ocm.WebappProtocol {
	for _, protocol := range protocols {
		if webapp, ok := protocol.Term.(*ocm.Protocol_WebappOptions); ok {
			return webapp.WebappOptions
		}
	}
	return nil
}

func TestWebappPermissionsRoundTrip(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	if err != nil {
		t.Fatal(err)
	}
	defer teardown(t)

	cases := []struct {
		name  string
		perms []string
	}{
		{name: "view", perms: []string{"view"}},
		{name: "read", perms: []string{"read"}},
		{name: "write", perms: []string{"write"}},
		{name: "share", perms: []string{"share"}},
		{name: "read-write-share", perms: []string{"read", "write", "share"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := webappCS3Permissions(tc.perms)

			userctx := getUserContext("123456")
			user, _ := appctx.ContextGetUser(userctx)
			grantee := getUserOcmShareGrantee("sharee1")
			sent := getOcmShare(
				[]*ocm.AccessMethod{
					share.NewWebappAccessMethod(want, share.DefaultWebappRequirements),
				},
				grantee,
				user.Id,
				&provider.ResourceId{StorageId: "storageid", OpaqueId: "webapp-" + tc.name},
				"webapp-token-"+tc.name,
			)
			stored, err := storeOcmShareWithID(mgr, userctx, sent)
			if err != nil {
				t.Fatal(err)
			}
			retrieved, err := mgr.GetShare(userctx, user, &ocm.ShareReference{
				Spec: &ocm.ShareReference_Id{Id: stored.Id},
			})
			if err != nil {
				t.Fatal(err)
			}
			gotSent := findWebappAccessMethod(retrieved.AccessMethods)
			if gotSent == nil {
				t.Fatal("expected webapp access method")
			}
			if !proto.Equal(gotSent.GetPermissions(), webappCS3Permissions(tc.perms)) {
				t.Fatalf(
					"sent permissions = %v, want %v",
					gotSent.GetPermissions(),
					webappCS3Permissions(tc.perms),
				)
			}

			recvCtx := getUserContext("sharee1")
			recvUser, _ := appctx.ContextGetUser(recvCtx)
			received := &ocm.ReceivedShare{
				Name:          "receivedshare",
				RemoteShareId: "remote-webapp-" + tc.name,
				Grantee:       getUserOcmShareGrantee("sharee1"),
				Owner:         recvUser.Id,
				Creator:       recvUser.Id,
				Ctime:         &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Unix())},
				Mtime:         &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Unix())},
				ShareType:     ocm.ShareType_SHARE_TYPE_USER,
				ResourceType:  provider.ResourceType_RESOURCE_TYPE_FILE,
				Protocols: []*ocm.Protocol{
					share.NewWebappProtocol(
						"https://app.example/hub",
						"sharedsecret",
						want,
						share.DefaultWebappRequirements,
						share.DefaultWebappTargets,
						"",
						[]*ocm.WebappApp{{Name: "app", MediaTypes: []string{"text/plain"}}},
					),
				},
			}
			storedRecv, err := mgr.StoreReceivedShare(recvCtx, received)
			if err != nil {
				t.Fatal(err)
			}
			retrievedRecv, err := mgr.GetReceivedShare(recvCtx, recvUser, &ocm.ShareReference{
				Spec: &ocm.ShareReference_Id{Id: storedRecv.Id},
			})
			if err != nil {
				t.Fatal(err)
			}
			gotRecv := findWebappProtocol(retrievedRecv.Protocols)
			if gotRecv == nil {
				t.Fatal("expected webapp protocol")
			}
			if !proto.Equal(gotRecv.GetSharePermissions(), webappCS3Permissions(tc.perms)) {
				t.Fatalf(
					"received permissions = %v, want %v",
					gotRecv.GetSharePermissions(),
					webappCS3Permissions(tc.perms),
				)
			}
		})
	}
}

func TestUpdateWebappPermissionsRoundTrip(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	if err != nil {
		t.Fatal(err)
	}
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	sent := getOcmShare(
		[]*ocm.AccessMethod{
			share.NewWebappAccessMethod(
				webappCS3Permissions([]string{"view"}),
				share.DefaultWebappRequirements,
			),
		},
		grantee,
		user.Id,
		&provider.ResourceId{StorageId: "storageid", OpaqueId: "webapp-update"},
		"webapp-update-token",
	)
	stored, err := storeOcmShareWithID(mgr, userctx, sent)
	if err != nil {
		t.Fatal(err)
	}
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: stored.Id}}
	updated, err := mgr.UpdateShare(userctx, user, ref, &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
			AccessMethods: share.NewWebappAccessMethod(
				webappCS3Permissions([]string{"share"}),
				share.DefaultWebappRequirements,
			),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := findWebappAccessMethod(updated.After.AccessMethods)
	if got == nil {
		t.Fatal("expected webapp access method")
	}
	if !proto.Equal(got.GetPermissions(), webappCS3Permissions([]string{"share"})) {
		t.Fatalf("updated permissions = %v", got.GetPermissions())
	}
}

func TestWebDAVViewOnlyPermissionsStayOCSDerived(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	if err != nil {
		t.Fatal(err)
	}
	defer teardown(t)

	viewOnly := &provider.ResourcePermissions{
		GetPath:       true,
		ListContainer: true,
		Stat:          true,
	}

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")
	sent := getOcmShare(
		[]*ocm.AccessMethod{
			share.NewWebDavAccessMethod(
				viewOnly,
				[]ocm.AccessType{ocm.AccessType_ACCESS_TYPE_REMOTE},
				[]string{"must-exchange-token"},
			),
		},
		grantee,
		user.Id,
		&provider.ResourceId{StorageId: "storageid", OpaqueId: "webdav-view-only"},
		"webdav-view-token",
	)
	stored, err := storeOcmShareWithID(mgr, userctx, sent)
	if err != nil {
		t.Fatal(err)
	}
	retrieved, err := mgr.GetShare(userctx, user, &ocm.ShareReference{
		Spec: &ocm.ShareReference_Id{Id: stored.Id},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotSent := findWebDAVAccessMethod(retrieved.AccessMethods)
	if gotSent == nil {
		t.Fatal("expected webdav access method")
	}
	if !proto.Equal(gotSent.GetPermissions(), &provider.ResourcePermissions{}) {
		t.Fatalf("sent webdav permissions = %v, want empty", gotSent.GetPermissions())
	}

	recvCtx := getUserContext("sharee1")
	recvUser, _ := appctx.ContextGetUser(recvCtx)
	received := &ocm.ReceivedShare{
		Name:          "receivedshare",
		RemoteShareId: "remote-webdav-view-only",
		Grantee:       getUserOcmShareGrantee("sharee1"),
		Owner:         recvUser.Id,
		Creator:       recvUser.Id,
		Ctime:         &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Unix())},
		Mtime:         &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Unix())},
		ShareType:     ocm.ShareType_SHARE_TYPE_USER,
		ResourceType:  provider.ResourceType_RESOURCE_TYPE_FILE,
		Protocols: []*ocm.Protocol{
			share.NewWebDAVProtocol(
				"https://dav.example/dav",
				"sharedsecret",
				&ocm.SharePermissions{Permissions: viewOnly},
				[]ocm.AccessType{ocm.AccessType_ACCESS_TYPE_REMOTE},
				[]string{"must-exchange-token"},
			),
		},
	}
	storedRecv, err := mgr.StoreReceivedShare(recvCtx, received)
	if err != nil {
		t.Fatal(err)
	}
	retrievedRecv, err := mgr.GetReceivedShare(recvCtx, recvUser, &ocm.ShareReference{
		Spec: &ocm.ShareReference_Id{Id: storedRecv.Id},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotRecv := findWebDAVProtocol(retrievedRecv.Protocols)
	if gotRecv == nil || gotRecv.Permissions == nil {
		t.Fatal("expected webdav protocol permissions")
	}
	if !proto.Equal(gotRecv.Permissions.Permissions, &provider.ResourcePermissions{}) {
		t.Fatalf("received webdav permissions = %v, want empty", gotRecv.Permissions.Permissions)
	}
}

func TestUpdateReceivedOCMShareHidden(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	defer teardown(t)

	userctx := getUserContext("sharee1")
	user, _ := appctx.ContextGetUser(userctx)
	grantee := getUserOcmShareGrantee("sharee1")

	stored, err := mgr.StoreReceivedShare(userctx, getOCMReceivedShare(user, grantee, "file", "viewer", "remoteshareid-hidden"))
	if err != nil {
		t.Fatal(err)
	}

	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: &ocm.ShareId{OpaqueId: stored.Id.OpaqueId}}}

	// Newly stored share must not be hidden.
	got, err := mgr.GetReceivedShare(userctx, user, ref)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetHidden() {
		t.Fatal("expected freshly stored share to not be hidden")
	}

	// Hide the share via the dedicated hidden flag.
	toUpdate := &ocm.ReceivedShare{Id: &ocm.ShareId{OpaqueId: stored.Id.OpaqueId}, Hidden: true}
	if _, err := mgr.UpdateReceivedShare(userctx, user, toUpdate, &field_mask.FieldMask{Paths: []string{"hidden"}}); err != nil {
		t.Fatal(err)
	}

	// Re-read from the DB and verify the hidden flag was persisted.
	got, err = mgr.GetReceivedShare(userctx, user, ref)
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetHidden() {
		t.Fatal("expected share to be hidden after update")
	}

	// Unhide and verify it round-trips back.
	toUpdate = &ocm.ReceivedShare{Id: &ocm.ShareId{OpaqueId: stored.Id.OpaqueId}, Hidden: false}
	if _, err := mgr.UpdateReceivedShare(userctx, user, toUpdate, &field_mask.FieldMask{Paths: []string{"hidden"}}); err != nil {
		t.Fatal(err)
	}
	got, err = mgr.GetReceivedShare(userctx, user, ref)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetHidden() {
		t.Fatal("expected share to not be hidden after unhide")
	}
}

func TestWebappAppNamesSurviveStorageAndUpdate(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	if err != nil {
		t.Fatal(err)
	}
	defer teardown(t)

	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	method := share.NewWebappAccessMethod(
		webappCS3Permissions([]string{"view"}),
		share.DefaultWebappRequirements,
	)
	method.GetWebappOptions().AppNames = []string{"Collabora", "CodiMD"}
	sent := getOcmShare(
		[]*ocm.AccessMethod{method},
		getUserOcmShareGrantee("sharee1"),
		user.Id,
		&provider.ResourceId{StorageId: "storageid", OpaqueId: "webapp-names"},
		"webapp-names-token",
	)
	stored, err := storeOcmShareWithID(mgr, userctx, sent)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Collabora", "CodiMD"}
	if got := findWebappAccessMethod(stored.AccessMethods).GetAppNames(); !slices.Equal(got, want) {
		t.Fatalf("stored app names = %v, want %v", got, want)
	}

	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: stored.Id}}
	updated, err := mgr.UpdateShare(userctx, user, ref, &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
			AccessMethods: share.NewWebappAccessMethod(
				webappCS3Permissions([]string{"share"}),
				share.DefaultWebappRequirements,
			),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := findWebappAccessMethod(updated.After.AccessMethods).GetAppNames(); !slices.Equal(got, want) {
		t.Fatalf("app names after permission update = %v, want %v", got, want)
	}
}

func TestOCMFileEditorRoundTrip(t *testing.T) {
	mgr, err, teardown := setupSuiteOcmShares(t)
	if err != nil {
		t.Fatal(err)
	}
	defer teardown(t)
	userctx := getUserContext("123456")
	user, _ := appctx.ContextGetUser(userctx)
	fileEditor := permissions.NewFileEditorRole().CS3ResourcePermissions()

	sent, err := storeOcmShareWithID(mgr, userctx, getOcmShare(getOcmAccessMethods("editor"), getUserOcmShareGrantee("sharee1"), user.Id, getResourceId(), "sometoken"))
	if err != nil {
		t.Fatal(err)
	}
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: sent.Id}}
	for _, want := range []*provider.ResourcePermissions{permissions.NewEditorRole().CS3ResourcePermissions(), fileEditor} {
		if _, err := mgr.UpdateShare(userctx, user, ref, &ocm.UpdateOCMShareRequest_UpdateField{
			Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
				AccessMethods: share.NewWebDavAccessMethod(want, nil, nil),
			},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := mgr.GetShare(userctx, user, ref)
		if err != nil {
			t.Fatal(err)
		}
		if p := findWebDAVAccessMethod(got.AccessMethods).GetPermissions(); !proto.Equal(p, want) {
			t.Errorf("sent share has %v, want %v", p, want)
		}
	}

	received := getOCMReceivedShare(user, getUserOcmShareGrantee("123456"), "file", "viewer", "remote-file-editor")
	received.Protocols = []*ocm.Protocol{share.NewWebDAVProtocol("https://dav.example/dav", "sharedsecret", &ocm.SharePermissions{Permissions: fileEditor}, nil, nil)}
	storedRecv, err := mgr.StoreReceivedShare(userctx, received)
	if err != nil {
		t.Fatal(err)
	}
	gotRecv, err := mgr.GetReceivedShare(userctx, user, &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: storedRecv.Id}})
	if err != nil {
		t.Fatal(err)
	}
	if p := findWebDAVProtocol(gotRecv.Protocols).GetPermissions().GetPermissions(); !proto.Equal(p, fileEditor) {
		t.Errorf("received share has %v, want %v", p, fileEditor)
	}
}
