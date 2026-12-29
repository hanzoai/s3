// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"errors"
	"fmt"
	"strings"

	objectwire "hanzo.ai/s3/s3/wire/object"
	"zap-proto.io/go/rpc"
)

// Error is a structured S3 error carried across the ZAP wire so callers can
// test sentinels with errors.Is (e.g. errors.Is(err, object.ErrNoSuchKey))
// without string-matching error prose.
type Error struct {
	Code    string
	Status  uint32
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("[S3:%s] %s", e.Code, e.Message)
	}
	return fmt.Sprintf("[S3:%s]", e.Code)
}

// RPCStatus implements objectwire.StatusError so DispatchHanzoS3Object encodes
// the corresponding HTTP-aligned ZAP status code on the wire.
func (e *Error) RPCStatus() uint32 {
	if e.Status != 0 {
		return e.Status
	}
	return rpc.StatusInternal
}

// Is matches another *Error with the same S3 error Code.
func (e *Error) Is(target error) bool {
	if o, ok := target.(*Error); ok {
		return e.Code == o.Code
	}
	return false
}

// Standard S3 error sentinels, matching the S3 error codes expected by
// hanzo-cloud (internal/driver/s3) and standard S3 clients.
var (
	ErrNotImplemented             = &Error{Code: "NotImplemented", Status: 501, Message: "the requested operation is not supported"}
	ErrNoSuchBucket               = &Error{Code: "NoSuchBucket", Status: rpc.StatusNotFound, Message: "the specified bucket does not exist"}
	ErrBucketAlreadyExists        = &Error{Code: "BucketAlreadyExists", Status: 409, Message: "the requested bucket name is not available"}
	ErrBucketAlreadyOwnedByYou    = &Error{Code: "BucketAlreadyOwnedByYou", Status: 409, Message: "your previous request to create the named bucket succeeded and you already own it"}
	ErrBucketNotEmpty             = &Error{Code: "BucketNotEmpty", Status: 409, Message: "the bucket you tried to delete is not empty"}
	ErrNoSuchKey                  = &Error{Code: "NoSuchKey", Status: rpc.StatusNotFound, Message: "the specified key does not exist"}
	ErrNoSuchUpload               = &Error{Code: "NoSuchUpload", Status: rpc.StatusNotFound, Message: "the specified multipart upload does not exist"}
	ErrPreconditionFailed         = &Error{Code: "PreconditionFailed", Status: 412, Message: "at least one of the pre-conditions you specified did not hold"}
	ErrConditionalRequestConflict = &Error{Code: "ConditionalRequestConflict", Status: 409, Message: "a conflicting conditional operation is currently in progress against this resource"}
	ErrNotModified                = &Error{Code: "NotModified", Status: 304, Message: "not modified"}
	ErrAccessDenied               = &Error{Code: "AccessDenied", Status: rpc.StatusForbidden, Message: "access denied"}
	ErrInvalidRange               = &Error{Code: "InvalidRange", Status: 416, Message: "the requested range is not satisfiable"}
	ErrInvalidPart                = &Error{Code: "InvalidPart", Status: rpc.StatusBadRequest, Message: "one or more of the specified parts could not be found or did not match"}
	ErrInvalidPartOrder           = &Error{Code: "InvalidPartOrder", Status: rpc.StatusBadRequest, Message: "the list of parts was not in ascending order"}
	ErrInvalidArgument            = &Error{Code: "InvalidArgument", Status: rpc.StatusBadRequest, Message: "invalid argument"}
	ErrEntityTooSmall             = &Error{Code: "EntityTooSmall", Status: rpc.StatusBadRequest, Message: "your proposed upload is smaller than the minimum allowed object size"}
	ErrEntityTooLarge             = &Error{Code: "EntityTooLarge", Status: 413, Message: "your proposed request exceeds the maximum allowed size"}

	// Canonical contract aliases matching object-store consumers (e.g. hanzo.ai/vfs).
	ErrNotFound = ErrNoSuchKey
	ErrTooLarge = ErrEntityTooLarge
	ErrConflict = ErrPreconditionFailed
)

// Errorf returns a new *Error sharing base's Code and Status with a formatted
// detail message.
func Errorf(base *Error, format string, args ...any) *Error {
	return &Error{
		Code:    base.Code,
		Status:  base.Status,
		Message: fmt.Sprintf(format, args...),
	}
}

// ErrorCode extracts the S3 error code from err, or "" if err is not an *Error.
func ErrorCode(err error) string {
	var se *Error
	if errors.As(err, &se) {
		return se.Code
	}
	return ""
}

// decodeRPCError turns an objectwire.RPCError carrying a structured "[S3:Code]"
// body back into a typed *Error so errors.Is works transparently on the client.
func decodeRPCError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *objectwire.RPCError
	if !errors.As(err, &rpcErr) {
		return err
	}
	body := strings.TrimSpace(rpcErr.Body)
	if strings.HasPrefix(body, "[S3:") {
		if end := strings.IndexByte(body, ']'); end > 4 {
			code := body[4:end]
			msg := strings.TrimSpace(body[end+1:])
			return &Error{Code: code, Status: rpcErr.Status, Message: msg}
		}
	}
	return err
}
