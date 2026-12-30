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

package ocmincoming

// This package implements the core OCM API for receiving external shares from remote EFSS systems.

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	ocmincoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	providerpb "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/ocm/share/repository/registry"
	"github.com/cs3org/reva/v3/pkg/plugin"
	"github.com/cs3org/reva/v3/pkg/rgrpc"
	"github.com/cs3org/reva/v3/pkg/rgrpc/status"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func init() {
	rgrpc.Register("ocmincoming", New)
	plugin.RegisterNamespace("grpc.services.ocmincoming.drivers", func(name string, newFunc any) {
		var f registry.NewFunc
		utils.Cast(newFunc, &f)
		registry.Register(name, f)
	})
}

type config struct {
	Driver  string                    `mapstructure:"driver"`
	Drivers map[string]map[string]any `mapstructure:"drivers"`
}

type service struct {
	conf *config
	repo share.Repository
}

func (c *config) ApplyDefaults() {
	if c.Driver == "" {
		c.Driver = "json"
	}
}

func (s *service) Register(ss *grpc.Server) {
	ocmincoming.RegisterOcmIncomingAPIServer(ss, s)
}

func getShareRepository(ctx context.Context, c *config) (share.Repository, error) {
	if f, ok := registry.NewFuncs[c.Driver]; ok {
		return f(ctx, c.Drivers[c.Driver])
	}
	return nil, errtypes.NotFound(fmt.Sprintf("driver not found: %s", c.Driver))
}

// New creates a new ocm core svc.
func New(ctx context.Context, m map[string]any) (rgrpc.Service, error) {
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}

	repo, err := getShareRepository(ctx, &c)
	if err != nil {
		return nil, err
	}

	service := &service{
		conf: &c,
		repo: repo,
	}

	return service, nil
}

func (s *service) Close() error {
	return nil
}

func (s *service) UnprotectedEndpoints() []string {
	return []string{"/cs3.ocm.incoming.v1beta1.OcmIncomingAPI/CreateOCMIncomingShare"}
}

// CreateOCMIncomingShare is called when a remote OCM request comes into this reva instance.
func (s *service) CreateOCMIncomingShare(ctx context.Context, req *ocmincoming.CreateOCMIncomingShareRequest) (*ocmincoming.CreateOCMIncomingShareResponse, error) {
	if req.GetRecipientType() != ocm.RecipientType_RECIPIENT_TYPE_USER {
		return nil, errtypes.NotSupported("share type not supported")
	}

	owner, sender := proto.CloneOf(req.Owner), proto.CloneOf(req.Sender)
	recipient := req.ShareWith.GetOpaqueId()
	if ocmd.CanonicalizeRemoteUserID(owner) != nil || ocmd.CanonicalizeRemoteUserID(sender) != nil ||
		strings.TrimSpace(recipient) == "" || !utf8.ValidString(recipient) || utf8.RuneCountInString(recipient) > ocmd.MaxOCMAddressLength {
		return &ocmincoming.CreateOCMIncomingShareResponse{Status: status.NewInvalidArg(ctx, "invalid incoming OCM identity")}, nil
	}

	now := &typesv1beta1.Timestamp{
		Seconds: uint64(time.Now().Unix()),
	}

	share, err := s.repo.StoreReceivedShare(ctx, &ocm.ReceivedShare{
		RemoteShareId: req.ResourceId,
		Name:          req.Name,
		Grantee: &providerpb.Grantee{
			Type: providerpb.GranteeType_GRANTEE_TYPE_USER,
			Id: &providerpb.Grantee_UserId{
				UserId: req.ShareWith,
			},
		},
		SharedResourceType: req.SharedResourceType,
		RecipientType:      req.RecipientType,
		Owner:              owner,
		Creator:            sender,
		Protocols:          req.Protocols,
		Ctime:              now,
		Mtime:              now,
		Expiration:         req.Expiration,
		State:              ocm.ShareState_SHARE_STATE_PENDING,
	})
	if err != nil {
		// TODO: identify errors
		return &ocmincoming.CreateOCMIncomingShareResponse{
			Status: status.NewInternal(ctx, err, err.Error()),
		}, nil
	}

	return &ocmincoming.CreateOCMIncomingShareResponse{
		Status:  status.NewOK(ctx),
		Id:      share.Id.OpaqueId,
		Created: share.Ctime,
	}, nil
}

func parseGrant(sender, id string, resource ocm.SharedResourceType, recipient ocm.RecipientType) (*share.Grant, error) {
	origin, err := providerdomain.CanonicalOCMHost(sender)
	if err != nil || id == "" {
		return nil, errtypes.BadRequest("invalid sender domain or provider ID")
	}
	if _, ok := ocm.SharedResourceType_name[int32(resource)]; !ok || resource == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_INVALID {
		return nil, errtypes.BadRequest("invalid resource type")
	}
	if _, ok := ocm.RecipientType_name[int32(recipient)]; !ok {
		return nil, errtypes.BadRequest("invalid recipient type")
	}
	return &share.Grant{Origin: origin, RemoteShareID: id, ResourceType: resource, RecipientType: recipient}, nil
}

// UpdateOCMIncomingShare changes the WebDAV rights of the shares that a provider sent.
func (s *service) UpdateOCMIncomingShare(ctx context.Context, req *ocmincoming.UpdateOCMIncomingShareRequest) (*ocmincoming.UpdateOCMIncomingShareResponse, error) {
	if !scope.HasMachineScope(ctx) {
		return &ocmincoming.UpdateOCMIncomingShareResponse{Status: status.NewPermissionDenied(ctx, nil, "only for reva services")}, nil
	}
	if req.NotificationType != ocmincoming.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION {
		return &ocmincoming.UpdateOCMIncomingShareResponse{Status: status.NewUnimplemented(ctx, nil, "share update not supported")}, nil
	}
	grant, err := parseGrant(req.SenderDomain, req.ProviderId, req.SharedResourceType, req.RecipientType)
	if err != nil {
		return &ocmincoming.UpdateOCMIncomingShareResponse{Status: status.NewInvalidArg(ctx, err.Error())}, nil
	}
	if req.Permissions == nil {
		return &ocmincoming.UpdateOCMIncomingShareResponse{Status: status.NewOK(ctx)}, nil
	}
	permissions := proto.CloneOf(req.Permissions)
	permissions.AddGrant = false
	err = s.repo.ChangeReceivedWebDAVPermissions(ctx, grant, &ocm.SharePermissions{Permissions: permissions, Reshare: req.Permissions.AddGrant})
	return &ocmincoming.UpdateOCMIncomingShareResponse{
		Status: status.NewStatusFromErrType(ctx, "error updating incoming share", err),
	}, nil
}

// DeleteOCMIncomingShare removes the shares that a provider took back.
func (s *service) DeleteOCMIncomingShare(ctx context.Context, req *ocmincoming.DeleteOCMIncomingShareRequest) (*ocmincoming.DeleteOCMIncomingShareResponse, error) {
	if !scope.HasMachineScope(ctx) {
		return &ocmincoming.DeleteOCMIncomingShareResponse{Status: status.NewPermissionDenied(ctx, nil, "only for reva services")}, nil
	}
	// The other fields are for collections.
	if req.NotificationType != ocmincoming.NotificationType_NOTIFICATION_TYPE_INVALID || req.CollectionId != "" || req.CollectionShareWith != nil {
		return &ocmincoming.DeleteOCMIncomingShareResponse{Status: status.NewUnimplemented(ctx, nil, "share deletion not supported")}, nil
	}
	grant, err := parseGrant(req.SenderDomain, req.ProviderId, req.SharedResourceType, req.RecipientType)
	if err != nil {
		return &ocmincoming.DeleteOCMIncomingShareResponse{Status: status.NewInvalidArg(ctx, err.Error())}, nil
	}
	err = s.repo.WithdrawReceivedGrant(ctx, grant)
	return &ocmincoming.DeleteOCMIncomingShareResponse{
		Status: status.NewStatusFromErrType(ctx, "error deleting incoming share", err),
	}, nil
}
