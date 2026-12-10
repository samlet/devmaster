package devmaster

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
)

func TestParseStatus(t *testing.T) {
	status, err := ParseStatus("in_review")
	if err != nil || status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_REVIEW {
		t.Fatalf("status=%v err=%v", status, err)
	}
	if _, err := ParseStatus("nope"); err == nil {
		t.Fatal("unknown status must fail")
	}
}

func TestStaticToken(t *testing.T) {
	token, err := StaticToken(" abc ").Token(context.Background())
	if err != nil || token != "abc" {
		t.Fatalf("token=%q err=%v", token, err)
	}
}

func TestWrapError(t *testing.T) {
	cases := []struct {
		code codes.Code
		want ErrorCode
	}{
		{codes.Unauthenticated, CodeUnauthenticated},
		{codes.PermissionDenied, CodePermission},
		{codes.NotFound, CodeNotFound},
		{codes.Aborted, CodeConflict},
		{codes.InvalidArgument, CodeInvalid},
		{codes.Unavailable, CodeRetryable},
	}
	for _, tc := range cases {
		err := wrapError(status.Error(tc.code, "x"))
		var target *Error
		if !errors.As(err, &target) || target.Code != tc.want {
			t.Fatalf("code=%s got=%+v", tc.code, err)
		}
	}
	if IsRetryable(wrapError(status.Error(codes.Unavailable, "x"))) != true {
		t.Fatal("unavailable should be retryable")
	}
}
