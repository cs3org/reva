package eosgrpc

import (
	"fmt"
	"strings"
	"syscall"

	erpc "github.com/cern-eos/go-eosgrpc"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/storage/fs/eos/acl"
	eosclient "github.com/cs3org/reva/v3/pkg/storage/fs/eos/client"
)

// If the error is not nil, take that
// If there is an error coming from EOS, return a descriptive error.
func (c *Client) getRespError(rsp *erpc.NSResponse, err error) error {
	if err != nil {
		return err
	}
	if rsp == nil || rsp.Error == nil || rsp.Error.Code == 0 {
		return nil
	}

	switch rsp.Error.Code {
	case int64(syscall.EBUSY):
		return eosclient.FileIsLockedError
	case int64(syscall.EEXIST):
		return eosclient.AttrAlreadyExistsError
	case int64(syscall.ENODATA):
		return eosclient.NoDataError
	case int64(syscall.EPERM), int64(syscall.EACCES):
		return errtypes.PermissionDenied(fmt.Sprintf("%s (code: %d)", rsp.Error.Msg, rsp.Error.Code))
	case int64(syscall.ENOENT):
		return errtypes.NotFound(fmt.Sprintf("%s (code: %d)", rsp.Error.Msg, rsp.Error.Code))
	default:
		return errtypes.InternalError(fmt.Sprintf("%s (code: %d)", rsp.Error.Msg, rsp.Error.Code))
	}
}

func aclAttrToAclStruct(aclAttr string) *acl.ACLs {
	entries := strings.Split(aclAttr, ",")

	acl := &acl.ACLs{}

	for _, entry := range entries {
		parts := strings.Split(entry, ":")
		if len(parts) != 3 {
			continue
		}
		aclType := parts[0]
		qualifier := parts[1]
		permissions := parts[2]

		acl.SetEntry(aclType, qualifier, permissions)
	}

	return acl
}

func attrTypeToString(at eosclient.AttrType) string {
	switch at {
	case eosclient.SystemAttr:
		return "sys"
	case eosclient.UserAttr:
		return "user"
	default:
		return "invalid"
	}
}
