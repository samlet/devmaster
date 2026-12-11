package main

// 契约形命令：submit / status / operations。
//
// 形状照 pump 的「新 CLI 契约形模板」（pump docs/error-codes.md §2），身份沿用
// 本人会话——pump 不碰凭据，CLI 自己从 keyring / DEVMASTER_TOKEN 读。
//
//	devmaster operations [--json]
//	devmaster submit --op <op> --file F --key K [--yes] [--json]
//	devmaster status --op <op> --key K [--json]
//
// 退出码（只这一族；既有命令的退出码不变）：
//
//	0  COMMITTED
//	2  PERMANENT（用法/本地错/意图问题；stderr 是结构化 JSON 信封）
//	4  UNKNOWN（连接/超时/取消/内部——写可能已生效）
//	6  确认门（不带 --yes）：零请求、零凭据，本地校验通过
//
// stderr JSON 信封：{"error":{"category","code","message","outcomeKnown"}}。
// 同键异体的 code 是 Aborted（gRPC 既有映射），pump 归 REJECTED 并提示 fork。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	devmaster "github.com/xiaofeiwu/devmaster/backend/client"
	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
	workitemdomain "github.com/xiaofeiwu/devmaster/backend/internal/workitem/domain"
)

const (
	exitCommitted = 0
	exitPermanent = 2
	exitUnknown   = 4
	exitConfirm   = 6
)

// 本地错误码（stderr 信封的 code）。
const (
	codeUsage         = "USAGE"
	codeLocal         = "LOCAL"
	codeNoCredentials = "NO_CREDENTIALS"
	codeBadIntent     = "BAD_INTENT"
	codeMissingKey    = "MISSING_KEY"
)

// opSpec 是一张 op 的单一事实源：gRPC 方法、幂等 scope、意图解析与提交。
type opSpec struct {
	name   string
	scope  string
	method string
	// schema 只用于 operations 的输出与文档。
	schema map[string]string
	// resolve 把意图解析成一次 RPC 需要的全部输入。
	// 返回的 sat 描述"本地解析"要用的东西（目前只有产品编码）。
	resolve func(ctx context.Context, client *devmaster.Client, intent map[string]any) (*opRequest, error)
}

// opRequest 是一次已解析的写。
type opRequest struct {
	method  string
	verify  func(ctx context.Context, client *devmaster.Client) error
	send    func(ctx context.Context, client *devmaster.Client, key string) (proto.Message, error)
	receipt func(response proto.Message) (map[string]any, error)
	// workItemKey 用于 status 的回执核对：回执里必须出现同一个工作项编号。
	workItemKey string
}

// opRegistry 是 op 的注册表。新增写意图在这里加一行，pump 那边同步加一个目标。
var opRegistry = map[string]opSpec{
	"work-item.create": {
		name:   "work-item.create",
		scope:  "workitem.create",
		method: "/dev.v1.WorkItemService/CreateWorkItem",
		schema: map[string]string{
			"product_code":   "必填。产品编号（如 HOSP），提交前解析成产品 UUID",
			"type":           "必填。EPIC / STORY / TASK / BUG / SUBTASK",
			"title":          "必填，≤500 字符",
			"description_md": "可选。Markdown 正文（不外发到事件）",
			"priority":       "可选。P0 / P1 / P2 / P3，默认 P2",
			"severity":       "BUG 必填：BLOCKER / CRITICAL / MAJOR / MINOR / TRIVIAL",
			"project_code":   "可选。PPM 项目编号，场景聚合按它取数",
			"wbs_code":       "可选",
			"external_ref":   "可选。组织内唯一，可作业务级去重键",
		},
		resolve: resolveWorkItemCreate,
	},
}

// workItemCreateIntent 是 work-item.create 意图的严格形状。
//
// 严格解析：未知字段一律拒绝。意图里不得出现 options / idempotency_key——
// 键由 pump 派生、经 --key 交给 CLI，意图携带它就是两份真相。
type workItemCreateIntent struct {
	ProductCode   string `json:"product_code"`
	Type          string `json:"type"`
	Title         string `json:"title"`
	DescriptionMD string `json:"description_md"`
	Priority      string `json:"priority"`
	Severity      string `json:"severity"`
	ProjectCode   string `json:"project_code"`
	WBSCode       string `json:"wbs_code"`
	ExternalRef   string `json:"external_ref"`
}

func resolveWorkItemCreate(ctx context.Context, client *devmaster.Client, intent map[string]any) (*opRequest, error) {
	var parsed workItemCreateIntent
	if err := decodeStrict(intent, &parsed); err != nil {
		return nil, err
	}
	itemType, err := parseIntentType(parsed.Type)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(parsed.Title) == "" {
		return nil, localError{code: codeBadIntent, message: "title 必填"}
	}
	if utf8.RuneCountInString(parsed.Title) > 500 {
		return nil, localError{code: codeBadIntent, message: "title 不得超过 500 字符"}
	}
	priority, err := parseIntentPriority(parsed.Priority)
	if err != nil {
		return nil, err
	}
	var severity *workitemdomain.Severity
	if raw := strings.TrimSpace(parsed.Severity); raw != "" {
		value, err := workitemdomain.ParseSeverity(raw)
		if err != nil {
			return nil, localError{code: codeBadIntent, message: fmt.Sprintf("severity 无效：%s", raw)}
		}
		severity = &value
	}
	if itemType == workitemdomain.TypeBug && severity == nil {
		return nil, localError{code: codeBadIntent, message: "BUG 必须带 severity"}
	}
	if itemType != workitemdomain.TypeBug && severity != nil {
		return nil, localError{code: codeBadIntent, message: "只有 BUG 可以带 severity"}
	}
	productCode := strings.TrimSpace(parsed.ProductCode)
	if productCode == "" {
		return nil, localError{code: codeBadIntent, message: "product_code 必填"}
	}
	externalRef := strings.TrimSpace(parsed.ExternalRef)
	if externalRef != "" && utf8.RuneCountInString(externalRef) > 200 {
		return nil, localError{code: codeBadIntent, message: "external_ref 不得超过 200 字符"}
	}

	request := &devv1.CreateWorkItemRequest{
		Type:          devmaster.WorkItemTypeProto(itemType),
		Title:         strings.TrimSpace(parsed.Title),
		DescriptionMd: parsed.DescriptionMD,
		Priority:      devmaster.PriorityProto(int(priority)),
		ProjectCode:   strings.TrimSpace(parsed.ProjectCode),
		WbsCode:       strings.TrimSpace(parsed.WBSCode),
		ExternalRef:   externalRef,
	}
	if severity != nil {
		request.Severity = devmaster.SeverityProto(*severity)
	}

	return &opRequest{
		method:      "/dev.v1.WorkItemService/CreateWorkItem",
		workItemKey: "",
		verify: func(ctx context.Context, client *devmaster.Client) error {
			return verifyProductCode(ctx, client, productCode)
		},
		send: func(ctx context.Context, client *devmaster.Client, key string) (proto.Message, error) {
			product, err := findProduct(ctx, client, productCode)
			if err != nil {
				return nil, err
			}
			request.ProductId = product.GetId()
			request.Options = &devv1.WriteOptions{IdempotencyKey: key}
			response, err := client.WorkItems().CreateWorkItem(ctx, request)
			if err != nil {
				return nil, err
			}
			return response, nil
		},
		receipt: func(response proto.Message) (map[string]any, error) {
			created, ok := response.(*devv1.CreateWorkItemResponse)
			if !ok || created.GetWorkItem().GetKey() == "" {
				return nil, fmt.Errorf("回执里没有工作项编号")
			}
			return map[string]any{
				"ok": true,
				"workItem": map[string]any{
					"key":    created.GetWorkItem().GetKey(),
					"id":     created.GetWorkItem().GetId(),
					"status": strings.TrimPrefix(created.GetWorkItem().GetStatus().String(), "WORK_ITEM_STATUS_"),
				},
			}, nil
		},
	}, nil
}

func verifyProductCode(ctx context.Context, client *devmaster.Client, productCode string) error {
	_, err := findProduct(ctx, client, productCode)
	return err
}

func findProduct(ctx context.Context, client *devmaster.Client, productCode string) (*devv1.Product, error) {
	products, err := client.ListProducts(ctx, "ACTIVE", 100)
	if err != nil {
		return nil, err
	}
	for _, product := range products {
		if product.GetKey() == productCode {
			return product, nil
		}
	}
	return nil, localError{
		code:    codeBadIntent,
		message: fmt.Sprintf("产品 %s 不存在或不可用", productCode),
	}
}

func decodeStrict(intent map[string]any, target any) error {
	raw, err := json.Marshal(intent)
	if err != nil {
		return localError{code: codeBadIntent, message: fmt.Sprintf("意图无法序列化：%v", err)}
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return localError{code: codeBadIntent, message: fmt.Sprintf("意图字段不合法：%v", err)}
	}
	return nil
}

func parseIntentType(raw string) (workitemdomain.Type, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "EPIC":
		return workitemdomain.TypeEpic, nil
	case "STORY":
		return workitemdomain.TypeStory, nil
	case "TASK":
		return workitemdomain.TypeTask, nil
	case "BUG":
		return workitemdomain.TypeBug, nil
	case "SUBTASK":
		return workitemdomain.TypeSubtask, nil
	}
	return "", localError{code: codeBadIntent, message: "type 必须是 EPIC / STORY / TASK / BUG / SUBTASK"}
}

func parseIntentPriority(raw string) (workitemdomain.Priority, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "", "P2":
		return workitemdomain.Priority(2), nil
	case "P0":
		return workitemdomain.Priority(0), nil
	case "P1":
		return workitemdomain.Priority(1), nil
	case "P3":
		return workitemdomain.Priority(3), nil
	}
	return 0, localError{code: codeBadIntent, message: "priority 必须是 P0 / P1 / P2 / P3"}
}

// localError 在拨号之前就确定"请求没发出去"。
type localError struct {
	code    string
	message string
}

func (e localError) Error() string { return e.message }

// --- 命令 ---

func runContractCommand(ctx context.Context, cfg settings, args []string) int {
	if len(args) == 0 {
		return contractFail(codeUsage, "submit|status|operations 需要一个子命令", nil)
	}
	switch args[0] {
	case "operations":
		return runOperations(args[1:])
	case "submit":
		return runSubmit(ctx, cfg, args[1:])
	case "status":
		return runStatus(ctx, cfg, args[1:])
	default:
		return contractFail(codeUsage, fmt.Sprintf("未知的契约形命令 %q", args[0]), nil)
	}
}

func runOperations(args []string) int {
	fs := newFlagSet("operations")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return contractFail(codeUsage, err.Error(), nil)
	}
	names := make([]string, 0, len(opRegistry))
	for name := range opRegistry {
		names = append(names, name)
	}
	sortStrings(names)
	if *jsonOut {
		ops := make([]map[string]any, 0, len(names))
		for _, name := range names {
			spec := opRegistry[name]
			ops = append(ops, map[string]any{"op": spec.name, "scope": spec.scope, "method": spec.method, "intent": spec.schema})
		}
		return emitJSON(map[string]any{"operations": ops})
	}
	for _, name := range names {
		spec := opRegistry[name]
		fmt.Printf("%-20s %s\n", spec.name, spec.method)
	}
	return exitCommitted
}

func runSubmit(ctx context.Context, cfg settings, args []string) int {
	fs := newFlagSet("submit")
	op := fs.String("op", "", "operation name (see devmaster operations)")
	file := fs.String("file", "", "intent JSON file")
	key := fs.String("key", "", "idempotency key (derived by the submitter, never in the intent)")
	yes := fs.Bool("yes", false, "actually submit; without it nothing is sent")
	jsonOut := addJSONFlag(fs, cfg)
	if err := fs.Parse(args); err != nil {
		return contractFail(codeUsage, err.Error(), nil)
	}
	applyJSON(*jsonOut, &cfg)

	spec, err := specFor(*op)
	if err != nil {
		return contractFail(errorCode(err), err.Error(), nil)
	}
	if strings.TrimSpace(*key) == "" {
		return contractFail(codeMissingKey, "缺少 --key：幂等键由提交方从草稿身份派生，不能由 CLI 生成", nil)
	}
	intent, err := readIntent(*file)
	if err != nil {
		return contractFail(errorCode(err), err.Error(), nil)
	}
	if !*yes {
		// 确认门：零请求、零凭据。产品编码这类目标侧存在性校验留给提交时。
		if _, err := spec.resolve(context.Background(), nil, intent); err != nil {
			return contractFail(errorCode(err), err.Error(), nil)
		}
		fmt.Fprintln(os.Stderr, "意图本地校验通过；提交需要重新运行并带 --yes")
		return exitConfirm
	}

	client, err := newClient(ctx, cfg)
	if err != nil {
		return contractFail(errorCode(err), err.Error(), nil)
	}
	defer client.Close()
	request, err := spec.resolve(ctx, client, intent)
	if err != nil {
		return contractFail(errorCode(err), err.Error(), nil)
	}
	response, err := request.send(ctx, client, strings.TrimSpace(*key))
	if err != nil {
		return contractFail(errorCode(err), err.Error(), err)
	}
	receipt, err := request.receipt(response)
	if err != nil {
		return contractFail(codeLocal, err.Error(), nil)
	}
	return emitReceipt(cfg, receipt)
}

func runStatus(ctx context.Context, cfg settings, args []string) int {
	fs := newFlagSet("status")
	op := fs.String("op", "", "operation name")
	key := fs.String("key", "", "idempotency key")
	jsonOut := addJSONFlag(fs, cfg)
	if err := fs.Parse(args); err != nil {
		return contractFail(codeUsage, err.Error(), nil)
	}
	applyJSON(*jsonOut, &cfg)

	spec, err := specFor(*op)
	if err != nil {
		return contractFail(errorCode(err), err.Error(), nil)
	}
	if strings.TrimSpace(*key) == "" {
		return contractFail(codeMissingKey, "缺少 --key", nil)
	}
	client, err := newClient(ctx, cfg)
	if err != nil {
		return contractFail(errorCode(err), err.Error(), nil)
	}
	defer client.Close()
	outcome, err := client.Idempotency().GetWriteOutcome(ctx, &devv1.GetWriteOutcomeRequest{
		Scope: spec.scope, IdempotencyKey: strings.TrimSpace(*key),
	})
	if err != nil {
		return contractFail(errorCode(err), err.Error(), err)
	}
	// 回查到的是当时缓存的响应；从里面取出回执要的字段。
	var cached devv1.CreateWorkItemResponse
	if spec.name == "work-item.create" {
		if outcome.GetResponse() == nil || !outcome.GetResponse().MessageIs(&cached) {
			return contractFail(codeLocal, "缓存响应不是工作项创建结果", nil)
		}
		if err := outcome.GetResponse().UnmarshalTo(&cached); err != nil {
			return contractFail(codeLocal, fmt.Sprintf("缓存响应无法解出：%v", err), nil)
		}
		created := cached.GetWorkItem()
		if created.GetKey() == "" {
			return contractFail(codeLocal, "缓存响应里没有工作项编号", nil)
		}
		return emitReceipt(cfg, map[string]any{
			"ok": true,
			"workItem": map[string]any{
				"key":    created.GetKey(),
				"id":     created.GetId(),
				"status": strings.TrimPrefix(created.GetStatus().String(), "WORK_ITEM_STATUS_"),
			},
		})
	}
	return contractFail(codeLocal, "这个 op 暂不支持按键回查", nil)
}

// --- 输入/输出 ---

func readIntent(path string) (map[string]any, error) {
	if strings.TrimSpace(path) == "" {
		return nil, localError{code: codeUsage, message: "缺少 --file"}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, localError{code: codeLocal, message: fmt.Sprintf("读取意图文件失败：%v", err)}
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var intent map[string]any
	if err := decoder.Decode(&intent); err != nil {
		return nil, localError{code: codeBadIntent, message: fmt.Sprintf("意图不是合法 JSON 对象：%v", err)}
	}
	if len(intent) == 0 {
		return nil, localError{code: codeBadIntent, message: "意图是空对象"}
	}
	return intent, nil
}

func specFor(name string) (registeredOp, error) {
	spec, ok := opRegistry[strings.TrimSpace(name)]
	if !ok {
		return registeredOp{}, localError{code: codeUsage, message: fmt.Sprintf("未知的 op %q（运行 devmaster operations 查看）", name)}
	}
	return registeredOp{opSpec: spec}, nil
}

// registeredOp 是注册表中的一项。名字在 opSpec.name 里，status 按它决定
// 怎么解缓存响应。
type registeredOp struct {
	opSpec
}

func sortStrings(values []string) { sort.Strings(values) }

func emitReceipt(cfg settings, receipt map[string]any) int {
	if cfg.Output == "json" {
		return emitJSON(receipt)
	}
	if item, ok := receipt["workItem"].(map[string]any); ok {
		fmt.Printf("key=%v status=%v id=%v\n", item["key"], item["status"], item["id"])
		return exitCommitted
	}
	_ = json.NewEncoder(os.Stdout).Encode(receipt)
	return exitCommitted
}

func emitJSON(value any) int {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return contractFail(codeLocal, fmt.Sprintf("输出编码失败：%v", err), nil)
	}
	return exitCommitted
}

// contractFail 打结构化信封并给出这一族的退出码。
func contractFail(code, message string, cause error) int {
	category := "PERMANENT"
	exit := exitPermanent
	outcomeKnown := true
	if cause != nil {
		switch status.Code(cause) {
		case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted,
			codes.Internal, codes.Unknown, codes.Canceled:
			category, exit, outcomeKnown = "UNKNOWN", exitUnknown, false
		}
	} else if code == codeLocal && errorsIsNetwork(cause) {
		category, exit, outcomeKnown = "UNKNOWN", exitUnknown, false
	}
	envelope := map[string]any{"error": map[string]any{
		"category": category, "code": code, "message": message, "outcomeKnown": outcomeKnown,
	}}
	encoded, _ := json.Marshal(envelope)
	fmt.Fprintln(os.Stderr, string(encoded))
	return exit
}

func errorsIsNetwork(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "get token") || strings.Contains(message, "connection") ||
		strings.Contains(message, "deadline") || errors.Is(err, context.DeadlineExceeded)
}

// errorCode 把错误落成信封里的 code：gRPC 错误用码名，本地错误用本地码。
func errorCode(err error) string {
	var local localError
	if errors.As(err, &local) {
		return local.code
	}
	var authErr authError
	if errors.As(err, &authErr) {
		return codeNoCredentials
	}
	var sdkErr *devmaster.Error
	if errors.As(err, &sdkErr) {
		if sdkErr.GRPC != codes.OK {
			return grpcCodeName(sdkErr.GRPC)
		}
	}
	if code := status.Code(err); code != codes.OK && code != codes.Unknown {
		return grpcCodeName(code)
	}
	return codeLocal
}

func grpcCodeName(code codes.Code) string {
	switch code {
	case codes.InvalidArgument:
		return "InvalidArgument"
	case codes.NotFound:
		return "NotFound"
	case codes.AlreadyExists:
		return "AlreadyExists"
	case codes.Aborted:
		return "Aborted"
	case codes.FailedPrecondition:
		return "FailedPrecondition"
	case codes.PermissionDenied:
		return "PermissionDenied"
	case codes.Unauthenticated:
		return "Unauthenticated"
	case codes.Unavailable:
		return "Unavailable"
	case codes.DeadlineExceeded:
		return "DeadlineExceeded"
	case codes.ResourceExhausted:
		return "ResourceExhausted"
	case codes.Internal:
		return "Internal"
	case codes.Canceled:
		return "Canceled"
	case codes.Unknown:
		return "Unknown"
	}
	return code.String()
}
