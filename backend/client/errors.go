package devmaster

import (
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type ErrorCode string

const (
	CodeUnauthenticated ErrorCode = "UNAUTHENTICATED"
	CodePermission      ErrorCode = "PERMISSION"
	CodeNotFound        ErrorCode = "NOT_FOUND"
	CodeConflict        ErrorCode = "CONFLICT"
	CodeInvalid         ErrorCode = "INVALID"
	CodeRetryable       ErrorCode = "RETRYABLE"
	CodeInternal        ErrorCode = "INTERNAL"
)

type Error struct {
	Code      ErrorCode
	Message   string
	Retryable bool
	GRPC      codes.Code
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

func wrapError(err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	out := &Error{Message: st.Message(), GRPC: st.Code()}
	switch st.Code() {
	case codes.Unauthenticated:
		out.Code = CodeUnauthenticated
	case codes.PermissionDenied:
		out.Code = CodePermission
	case codes.NotFound:
		out.Code = CodeNotFound
	case codes.AlreadyExists, codes.Aborted, codes.FailedPrecondition:
		out.Code = CodeConflict
	case codes.InvalidArgument, codes.OutOfRange:
		out.Code = CodeInvalid
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
		out.Code = CodeRetryable
		out.Retryable = true
	default:
		out.Code = CodeInternal
	}
	return out
}

func IsNotFound(err error) bool        { return hasCode(err, CodeNotFound) }
func IsConflict(err error) bool        { return hasCode(err, CodeConflict) }
func IsPermission(err error) bool      { return hasCode(err, CodePermission) }
func IsUnauthenticated(err error) bool { return hasCode(err, CodeUnauthenticated) }
func IsRetryable(err error) bool {
	var target *Error
	return errors.As(err, &target) && target.Retryable
}

func hasCode(err error, code ErrorCode) bool {
	var target *Error
	return errors.As(err, &target) && target.Code == code
}
