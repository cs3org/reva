package ocgraph

import (
	"context"
	"net/http"

	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"google.golang.org/grpc/codes"
	rpcstatus "google.golang.org/grpc/status"
)

func handleError(ctx context.Context, err error, w http.ResponseWriter) {
	log := appctx.GetLogger(ctx)
	code := rpcstatus.Code(err)
	if code == codes.Internal {
		log.Error().Err(err).Msg("ocgraph error")
	} else {
		log.Info().Err(err).Msg("ocgraph error")
	}
	w.WriteHeader(GrpcCodeToHTTPStatus(code))
	w.Write([]byte("Error: " + err.Error()))
}

func handleCustomError(ctx context.Context, err error, status int, w http.ResponseWriter) {
	log := appctx.GetLogger(ctx)
	if status == http.StatusInternalServerError {
		log.Error().Err(err).Int("status", status).Msg("ocgraph error")
	} else {
		log.Info().Err(err).Int("status", status).Msg("ocgraph error")
	}
	w.WriteHeader(status)
	w.Write([]byte("Error: " + err.Error()))
}

func handleBadRequest(ctx context.Context, err error, w http.ResponseWriter) {
	log := appctx.GetLogger(ctx)
	w.WriteHeader(http.StatusBadRequest)
	log.Info().Err(err).Msg("ocgraph error")
	w.Write([]byte("Error: " + err.Error()))
}

func handleRpcStatus(ctx context.Context, status *rpcv1beta1.Status, msg string, w http.ResponseWriter) {
	log := appctx.GetLogger(ctx)
	if status == nil {
		log.Error().Str("Status", "nil").Msg(msg)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	log.Error().Str("Status", status.String()).Msg(msg)

	w.WriteHeader(rpcCodeToHTTPStatus(status.GetCode()))
}

// rpcCodeToHTTPStatus maps a CS3 status code to the HTTP status it stands for.
// The CS3 codes cannot be cast to gRPC codes: the two enums do not share their
// values (CODE_OK is 1 where gRPC OK is 0), so every status used to come out
// shifted - a NOT_FOUND was answered with 409, a PERMISSION_DENIED with 429.
func rpcCodeToHTTPStatus(code rpcv1beta1.Code) int {
	switch code {
	case rpcv1beta1.Code_CODE_INSUFFICIENT_STORAGE:
		return http.StatusInsufficientStorage
	case rpcv1beta1.Code_CODE_LOCKED:
		return http.StatusLocked
	case rpcv1beta1.Code_CODE_TOO_EARLY:
		return http.StatusTooEarly
	default:
		return GrpcCodeToHTTPStatus(rpcCodeToGRPCCode(code))
	}
}

// rpcCodeToGRPCCode maps a CS3 status code to the gRPC code it corresponds to.
func rpcCodeToGRPCCode(code rpcv1beta1.Code) codes.Code {
	switch code {
	case rpcv1beta1.Code_CODE_OK:
		return codes.OK
	case rpcv1beta1.Code_CODE_CANCELLED:
		return codes.Canceled
	case rpcv1beta1.Code_CODE_UNKNOWN:
		return codes.Unknown
	case rpcv1beta1.Code_CODE_INVALID_ARGUMENT:
		return codes.InvalidArgument
	case rpcv1beta1.Code_CODE_DEADLINE_EXCEEDED:
		return codes.DeadlineExceeded
	case rpcv1beta1.Code_CODE_NOT_FOUND:
		return codes.NotFound
	case rpcv1beta1.Code_CODE_ALREADY_EXISTS:
		return codes.AlreadyExists
	case rpcv1beta1.Code_CODE_PERMISSION_DENIED:
		return codes.PermissionDenied
	case rpcv1beta1.Code_CODE_UNAUTHENTICATED:
		return codes.Unauthenticated
	case rpcv1beta1.Code_CODE_RESOURCE_EXHAUSTED, rpcv1beta1.Code_CODE_INSUFFICIENT_STORAGE:
		return codes.ResourceExhausted
	case rpcv1beta1.Code_CODE_FAILED_PRECONDITION:
		return codes.FailedPrecondition
	case rpcv1beta1.Code_CODE_ABORTED:
		return codes.Aborted
	case rpcv1beta1.Code_CODE_OUT_OF_RANGE:
		return codes.OutOfRange
	case rpcv1beta1.Code_CODE_UNIMPLEMENTED:
		return codes.Unimplemented
	case rpcv1beta1.Code_CODE_INTERNAL:
		return codes.Internal
	case rpcv1beta1.Code_CODE_UNAVAILABLE:
		return codes.Unavailable
	case rpcv1beta1.Code_CODE_DATA_LOSS:
		return codes.DataLoss
	default:
		// CODE_INVALID, CODE_REDIRECTION, CODE_LOCKED and CODE_TOO_EARLY have
		// no gRPC counterpart
		return codes.Unknown
	}
}

func GrpcCodeToHTTPStatus(code codes.Code) int {
	switch code {
	case codes.OK:
		return http.StatusOK
	case codes.Canceled:
		return 499 // Client Closed Request (non-standard)
	case codes.Unknown:
		return http.StatusInternalServerError
	case codes.InvalidArgument:
		return http.StatusBadRequest
	case codes.DeadlineExceeded:
		return http.StatusGatewayTimeout
	case codes.NotFound:
		return http.StatusNotFound
	case codes.AlreadyExists:
		return http.StatusConflict
	case codes.PermissionDenied:
		return http.StatusForbidden
	case codes.ResourceExhausted:
		return http.StatusTooManyRequests
	case codes.FailedPrecondition:
		return http.StatusBadRequest
	case codes.Aborted:
		return http.StatusConflict
	case codes.OutOfRange:
		return http.StatusBadRequest
	case codes.Unimplemented:
		return http.StatusNotImplemented
	case codes.Internal:
		return http.StatusInternalServerError
	case codes.Unavailable:
		return http.StatusServiceUnavailable
	case codes.DataLoss:
		return http.StatusInternalServerError
	case codes.Unauthenticated:
		return http.StatusUnauthorized
	default:
		return http.StatusInternalServerError
	}
}
