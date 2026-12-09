// 套件劳务（suite/labor-work/v1，C-C）守卫测试：钉住镜像字节一致、
// event_id 确定性派生、分钟上界、信封形状与金额排除。任何单侧契约或
// 实现改动即红，逼使双仓同步修订。
package suite_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/suite"
)

// mirrorDir 是 PPM canonical 的逐字节副本（UPSTREAM.sha256 溯源）。
const mirrorDir = "../../../contracts/suite/labor-work/v1"

func readMirror(t *testing.T, rel string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(mirrorDir, rel))
	if err != nil {
		t.Fatalf("读取契约镜像 %s 失败：%v", rel, err)
	}
	return raw
}

func TestMirrorMatchesUpstream(t *testing.T) {
	upstream := string(readMirror(t, "UPSTREAM.sha256"))
	lines := strings.Split(upstream, "\n")
	checked := 0
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) != 2 {
			continue
		}
		sum := sha256.Sum256(readMirror(t, parts[1]))
		if got := hex.EncodeToString(sum[:]); got != parts[0] {
			t.Fatalf("镜像漂移 %s：sha256 = %s，UPSTREAM 登记 %s（副本必须整目录替换）",
				parts[1], got, parts[0])
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("UPSTREAM.sha256 没有任何登记行")
	}
}

func TestPayloadFieldSetAndMoneyBan(t *testing.T) {
	loggedSchema := map[string]any{}
	if err := json.Unmarshal(readMirror(t, "payloads/labor.work.logged.v1.schema.json"), &loggedSchema); err != nil {
		t.Fatalf("解析 logged schema 失败：%v", err)
	}
	reversedSchema := map[string]any{}
	if err := json.Unmarshal(readMirror(t, "payloads/labor.work.reversed.v1.schema.json"), &reversedSchema); err != nil {
		t.Fatalf("解析 reversed schema 失败：%v", err)
	}
	banned := []string{"amount", "rateamount", "piecerateamount", "totalcost", "standardlaborcost", "standardlaborhours", "cost", "price"}
	props := func(schema map[string]any) map[string]any {
		p, _ := schema["properties"].(map[string]any)
		return p
	}
	for name, schema := range map[string]map[string]any{"logged": loggedSchema, "reversed": reversedSchema} {
		for field := range props(schema) {
			lower := strings.ToLower(field)
			for _, word := range banned {
				if strings.Contains(lower, word) {
					t.Fatalf("%s schema 出现金额形态字段 %q（契约头等红线）", name, field)
				}
			}
		}
	}
}

func loggedInput() suite.WorkLoggedInput {
	return suite.WorkLoggedInput{
		OrganizationID: uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		WorkLogID:      uuid.MustParse("6f1c2a54-3f0e-4d2b-9c5a-1a2b3c4d5e6f"),
		PersonRef:      "local-dev",
		Minutes:        90,
		WorkDate:       time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC),
		ProjectCode:    "ETO-2026-001",
		WBSCode:        "",
		GradeCode:      "P5",
	}
}

func TestLoggedEnvelope(t *testing.T) {
	event, err := suite.LoggedEvent(loggedInput(), "C001", time.Date(2026, 11, 21, 9, 5, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("装配 logged 信封失败：%v", err)
	}
	if event.Subject != suite.SubjectLogged {
		t.Fatalf("subject = %q", event.Subject)
	}
	// event_id 确定性：同一 work_record_ref 恒同 id（PPM 按它幂等）。
	again, _ := suite.LoggedEvent(loggedInput(), "C001", time.Now())
	if again.EventID != event.EventID {
		t.Fatal("event_id 应确定性派生")
	}
	var envelope map[string]any
	if err := json.Unmarshal(event.Payload, &envelope); err != nil {
		t.Fatalf("信封不是合法 JSON：%v", err)
	}
	for _, key := range []string{"event_id", "schema_version", "source_node", "company_ref",
		"aggregate_id", "aggregate_version", "occurred_at", "event_type", "payload"} {
		if _, ok := envelope[key]; !ok {
			t.Fatalf("信封缺键 %q", key)
		}
	}
	if envelope["source_node"] != "devmaster" || envelope["schema_version"] != float64(1) {
		t.Fatalf("source_node/schema_version 不对：%v", envelope)
	}
	payload, _ := envelope["payload"].(map[string]any)
	if payload["work_record_ref"] != "6f1c2a54-3f0e-4d2b-9c5a-1a2b3c4d5e6f" ||
		payload["minutes"] != float64(90) ||
		payload["work_date"] != "2026-11-21" ||
		payload["grade_code"] != "P5" {
		t.Fatalf("payload 不对：%v", payload)
	}
	if _, ok := payload["wbs_code"]; ok {
		t.Fatal("空 wbs_code 不应落键")
	}
	if event.Headers["Nats-Msg-Id"] == "" {
		t.Fatal("Nats-Msg-Id 头缺失（去重窗幂等）")
	}
	// 序列化全文不得出现任何金额形态字段。
	raw := strings.ToLower(string(event.Payload))
	for _, word := range []string{"\"amount", "\"cost", "\"price", "\"rate\""} {
		if strings.Contains(raw, word) {
			t.Fatalf("信封出现金额形态键 %q", word)
		}
	}
}

func TestReversedEnvelope(t *testing.T) {
	reversalID := uuid.MustParse("7a2d3b65-4f1e-4e3c-8d6b-2b3c4d5e6f70")
	originalID := uuid.MustParse("6f1c2a54-3f0e-4d2b-9c5a-1a2b3c4d5e6f")
	event, err := suite.ReversedEvent(suite.WorkReversedInput{
		OrganizationID: uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		WorkLogID:      reversalID,
		ReversalOf:     originalID,
		PersonRef:      "local-dev",
		Minutes:        -90,
		ProjectCode:    "ETO-2026-001",
	}, "C001", time.Now())
	if err != nil {
		t.Fatalf("装配 reversed 信封失败：%v", err)
	}
	if event.Subject != suite.SubjectReversed {
		t.Fatalf("subject = %q", event.Subject)
	}
	var envelope map[string]any
	if err := json.Unmarshal(event.Payload, &envelope); err != nil {
		t.Fatalf("信封不是合法 JSON：%v", err)
	}
	payload, _ := envelope["payload"].(map[string]any)
	if payload["work_record_ref"] != reversalID.String() ||
		payload["reversal_of"] != originalID.String() ||
		payload["minutes"] != float64(-90) {
		t.Fatalf("红冲 payload 不对：%v", payload)
	}
}

func TestMinutesBounds(t *testing.T) {
	in := loggedInput()
	in.Minutes = 0
	if _, err := suite.LoggedEvent(in, "C001", time.Now()); err == nil {
		t.Fatal("零分钟应拒绝")
	}
	in.Minutes = 24*60 + 1
	if _, err := suite.LoggedEvent(in, "C001", time.Now()); err == nil {
		t.Fatal("超一天应拒绝")
	}
	if _, err := suite.ReversedEvent(suite.WorkReversedInput{
		WorkLogID: uuid.New(), ReversalOf: uuid.New(), PersonRef: "x", Minutes: 30,
	}, "C001", time.Now()); err == nil {
		t.Fatal("正数分钟的红冲应拒绝")
	}
	if _, err := suite.LoggedEvent(loggedInput(), "  ", time.Now()); err == nil {
		t.Fatal("空 company_ref 应拒绝")
	}
}
