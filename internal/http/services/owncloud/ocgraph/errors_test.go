package ocgraph

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
)

func TestRpcCodeToHTTPStatus(t *testing.T) {
	tests := []struct {
		code rpcv1beta1.Code
		want int
	}{
		{rpcv1beta1.Code_CODE_OK, http.StatusOK},
		{rpcv1beta1.Code_CODE_NOT_FOUND, http.StatusNotFound},
		{rpcv1beta1.Code_CODE_PERMISSION_DENIED, http.StatusForbidden},
		{rpcv1beta1.Code_CODE_UNAUTHENTICATED, http.StatusUnauthorized},
		{rpcv1beta1.Code_CODE_INVALID_ARGUMENT, http.StatusBadRequest},
		{rpcv1beta1.Code_CODE_FAILED_PRECONDITION, http.StatusBadRequest},
		{rpcv1beta1.Code_CODE_ALREADY_EXISTS, http.StatusConflict},
		{rpcv1beta1.Code_CODE_ABORTED, http.StatusConflict},
		{rpcv1beta1.Code_CODE_RESOURCE_EXHAUSTED, http.StatusTooManyRequests},
		{rpcv1beta1.Code_CODE_INSUFFICIENT_STORAGE, http.StatusInsufficientStorage},
		{rpcv1beta1.Code_CODE_LOCKED, http.StatusLocked},
		{rpcv1beta1.Code_CODE_TOO_EARLY, http.StatusTooEarly},
		{rpcv1beta1.Code_CODE_DEADLINE_EXCEEDED, http.StatusGatewayTimeout},
		{rpcv1beta1.Code_CODE_UNAVAILABLE, http.StatusServiceUnavailable},
		{rpcv1beta1.Code_CODE_UNIMPLEMENTED, http.StatusNotImplemented},
		{rpcv1beta1.Code_CODE_INTERNAL, http.StatusInternalServerError},
		{rpcv1beta1.Code_CODE_INVALID, http.StatusInternalServerError},
	}

	for _, tt := range tests {
		if got := rpcCodeToHTTPStatus(tt.code); got != tt.want {
			t.Errorf("%s: got %d, want %d", tt.code, got, tt.want)
		}
	}
}

// A gateway status used to come out shifted, because the CS3 code was cast to a
// gRPC code before the conversion: NOT_FOUND answered 409, PERMISSION_DENIED 429.
func TestHandleRpcStatus(t *testing.T) {
	tests := []struct {
		code rpcv1beta1.Code
		want int
	}{
		{rpcv1beta1.Code_CODE_NOT_FOUND, http.StatusNotFound},
		{rpcv1beta1.Code_CODE_PERMISSION_DENIED, http.StatusForbidden},
		{rpcv1beta1.Code_CODE_UNAVAILABLE, http.StatusServiceUnavailable},
	}

	for _, tt := range tests {
		rec := httptest.NewRecorder()
		handleRpcStatus(context.Background(), &rpcv1beta1.Status{Code: tt.code}, "test", rec)
		if rec.Code != tt.want {
			t.Errorf("%s: got %d, want %d", tt.code, rec.Code, tt.want)
		}
	}
}
