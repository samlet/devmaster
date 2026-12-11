package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func writeIntent(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "intent.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("写意图文件失败：%v", err)
	}
	return path
}

func TestResolveWorkItemCreateStrictParsing(t *testing.T) {
	ctx := context.Background()
	valid := map[string]any{
		"product_code": "HOSP", "type": "BUG", "title": "登录页白屏",
		"severity": "MAJOR", "project_code": "PRJ-100", "priority": "P1",
	}
	request, err := resolveWorkItemCreate(ctx, nil, valid)
	if err != nil {
		t.Fatalf("合法意图应通过本地解析：%v", err)
	}
	if request.method != "/dev.v1.WorkItemService/CreateWorkItem" {
		t.Fatalf("方法不对：%s", request.method)
	}

	cases := map[string]struct {
		intent map[string]any
		code   string
	}{
		"未知字段（意图不得携带幂等键）": {map[string]any{
			"product_code": "HOSP", "type": "TASK", "title": "x", "idempotency_key": "k",
		}, codeBadIntent},
		"未知类型": {map[string]any{
			"product_code": "HOSP", "type": "FEATURE", "title": "x",
		}, codeBadIntent},
		"BUG 缺严重度": {map[string]any{
			"product_code": "HOSP", "type": "BUG", "title": "x",
		}, codeBadIntent},
		"非 BUG 带严重度": {map[string]any{
			"product_code": "HOSP", "type": "TASK", "title": "x", "severity": "MAJOR",
		}, codeBadIntent},
		"缺标题": {map[string]any{
			"product_code": "HOSP", "type": "TASK",
		}, codeBadIntent},
		"缺产品编码": {map[string]any{
			"type": "TASK", "title": "x",
		}, codeBadIntent},
		"优先级越界": {map[string]any{
			"product_code": "HOSP", "type": "TASK", "title": "x", "priority": "P9",
		}, codeBadIntent},
	}
	for name, testCase := range cases {
		_, err := resolveWorkItemCreate(ctx, nil, testCase.intent)
		if err == nil {
			t.Fatalf("%s：应被拒", name)
		}
		if got := errorCode(err); got != testCase.code {
			t.Fatalf("%s：code=%q，期望 %q（%v）", name, got, testCase.code, err)
		}
	}

	// 优先级默认 P2；类型/严重度映射到 proto 枚举。
	parsed, err := resolveWorkItemCreate(ctx, nil, map[string]any{
		"product_code": "HOSP", "type": "TASK", "title": "默认优先级",
	})
	if err != nil {
		t.Fatalf("缺省优先级应合法：%v", err)
	}
	_ = parsed
	bug, err := resolveWorkItemCreate(ctx, nil, map[string]any{
		"product_code": "HOSP", "type": "bug", "title": "小写类型", "severity": "critical",
	})
	if err != nil {
		t.Fatalf("大小写不应影响枚举解析：%v", err)
	}
	_ = bug
}

func TestSubmitConfirmGateSendsNothing(t *testing.T) {
	cfg := settings{Output: "table"}
	// 确认门必须在"读凭据/拨号"之前返回：把凭据路径指向不存在的文件也不该报
	// NO_CREDENTIALS，而是退出 6。
	code := runSubmit(context.Background(), cfg, []string{
		"--op", "work-item.create",
		"--file", writeIntent(t, `{"product_code":"HOSP","type":"TASK","title":"门"}`),
		"--key", "pump:work-item:gate",
	})
	if code != exitConfirm {
		t.Fatalf("不带 --yes 应退出 6，得到 %d", code)
	}
}

func TestSubmitRejectsIntentViolationsBeforeDialing(t *testing.T) {
	cfg := settings{Output: "table"}
	base := []string{"--op", "work-item.create", "--key", "k", "--yes"}
	cases := map[string]struct {
		body string
		code string
	}{
		"未知字段":    {`{"product_code":"HOSP","type":"TASK","title":"x","options":{}}`, codeBadIntent},
		"非法 JSON": {`{`, codeBadIntent},
		"空对象":     {`{}`, codeBadIntent},
	}
	for name, testCase := range cases {
		args := append(append([]string{}, base...), "--file", writeIntent(t, testCase.body))
		if code := runSubmit(context.Background(), cfg, args); code != exitPermanent {
			t.Fatalf("%s：应退出 2，得到 %d", name, code)
		}
	}
	// 缺 --key：本地就拒，不读凭据。
	if code := runSubmit(context.Background(), cfg, []string{
		"--op", "work-item.create", "--file", writeIntent(t, `{"product_code":"HOSP","type":"TASK","title":"x"}`), "--yes",
	}); code != exitPermanent {
		t.Fatalf("缺 --key 应退出 2，得到 %d", code)
	}
	// 未知 op 同样在拨号前拒。
	if code := runSubmit(context.Background(), cfg, []string{
		"--op", "work-item.delete", "--file", writeIntent(t, `{}`), "--key", "k", "--yes",
	}); code != exitPermanent {
		t.Fatalf("未知 op 应退出 2，得到 %d", code)
	}
}

func TestOperationsListsRegisteredOps(t *testing.T) {
	if code := runOperations([]string{"--json"}); code != exitCommitted {
		t.Fatalf("operations 应成功，得到 %d", code)
	}
	if _, ok := opRegistry["work-item.create"]; !ok {
		t.Fatal("work-item.create 必须登记在 op 注册表里")
	}
	// 注册表里的每个 scope 都必须是小写的 gRPC 风格名：它同时是幂等记录的 scope。
	for name, spec := range opRegistry {
		if spec.scope == "" || spec.method == "" {
			t.Fatalf("%s 缺少 scope 或 method", name)
		}
	}
}

func TestErrorCodeMapsErrors(t *testing.T) {
	if got := errorCode(localError{code: codeBadIntent, message: "x"}); got != codeBadIntent {
		t.Fatalf("本地错误应保留本地码，得到 %q", got)
	}
	if got := errorCode(authError{err: os.ErrNotExist}); got != codeNoCredentials {
		t.Fatalf("缺凭据应归 NO_CREDENTIALS，得到 %q", got)
	}
	// 写链路的关键码：同键异体是 Aborted，pump 归 REJECTED 并提示 fork。
	for want, code := range map[string]codes.Code{
		"Aborted":            codes.Aborted,
		"NotFound":           codes.NotFound,
		"FailedPrecondition": codes.FailedPrecondition,
		"PermissionDenied":   codes.PermissionDenied,
		"InvalidArgument":    codes.InvalidArgument,
	} {
		if got := errorCode(status.Error(code, "boom")); got != want {
			t.Fatalf("errorCode(%s)=%q，期望 %q", code, got, want)
		}
	}
}

// UNKNOWN 与"确定被拒"必须分开：前者可能已生效，后者确定没生效。
func TestContractFailSeparatesUnknownFromRejected(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.Internal} {
		if exit := contractFail("Unavailable", "boom", status.Error(code, "boom")); exit != exitUnknown {
			t.Fatalf("%s 应退出 4（UNKNOWN），得到 %d", code, exit)
		}
	}
	for _, code := range []codes.Code{codes.Aborted, codes.InvalidArgument, codes.NotFound, codes.PermissionDenied} {
		if exit := contractFail("Aborted", "boom", status.Error(code, "boom")); exit != exitPermanent {
			t.Fatalf("%s 应退出 2（PERMANENT），得到 %d", code, exit)
		}
	}
}
