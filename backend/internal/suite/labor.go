// Package suite 实现 devmaster 的套件（suite/）契约生产。
//
// 当前只有 C-C 套件劳务（suite/labor-work/v1，canonical 在 PPM 仓
// contracts/suite/labor-work/v1，本仓 contracts/ 为逐字节副本）：
// 与 dev.v1.work.* 双发同一业务事实——dev.v1 是已交付的 C9 链路，
// labor.work.* 是套件词汇；PPM 切换后 dev.v1 退役（契约 README 迁移纪律）。
// 两路事件共用同一 work_record_ref 空间（= work_logs.id），PPM 按
// (source_system, source_event_id) 幂等，天然不双计。
//
// 金额纪律（契约头等红线）：事件里永远没有金额；载荷不含姓名/联系方式，
// person_ref 是 Keycloak sub（本地为 demo subject）。company_ref 是组织
// code（PPM labor_company_org 显式登记的映射键），不是人身份键。
package suite

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/outbox"
)

const (
	// SubjectLogged / SubjectReversed 是 C-C 劳务事件的 subject（同时作 event_type）。
	SubjectLogged   = "labor.work.logged.v1"
	SubjectReversed = "labor.work.reversed.v1"
	// StreamName 是套件劳务事实流（PPM 只读消费；本仓 relay 只校验存在）。
	StreamName = "LABOR_EVENTS"

	schemaVersion = 1
	sourceNode    = "devmaster"
)

// laborNamespace 是 C-C 事件 event_id 的确定性派生命名空间
// （envelope.schema.json 约定：UUIDv5(ns, "labor.work.logged:"+work_record_ref)）。
// 各生产者互不重迭：engagement 8d3f1a26-…、talents 7b2e4d18-…、
// workforce c0e69f0e-…、devmaster fcbfc842-…（plaas docs/18 §4.3 中央登记）。
var laborNamespace = uuid.MustParse("fcbfc842-5cfc-4b0e-9531-4c3770c98b44")

// WorkLoggedInput 是一条 labor.work.logged.v1 所需的事实。
type WorkLoggedInput struct {
	OrganizationID uuid.UUID // RLS 归属；outbox 行必须带，不能落零值
	WorkLogID      uuid.UUID // work_record_ref（与 dev.v1 的 work_log_id 同空间）
	PersonRef      string    // author_id（Keycloak sub，无姓名）
	Minutes        int
	WorkDate       time.Time
	ProjectCode    string // 可空
	WBSCode        string // 可空
	GradeCode      string // 可空；缺省时 PPM 按来源兜底职级或暂存
}

// WorkReversedInput 是一条 labor.work.reversed.v1 所需的事实。
// WorkLogID 是红冲记录自身 id（不是原单）；ReversalOf 钉原 work_record_ref。
type WorkReversedInput struct {
	OrganizationID uuid.UUID
	WorkLogID      uuid.UUID
	ReversalOf     uuid.UUID
	PersonRef      string
	Minutes        int // 必须为负（红冲记录本身即负）
	ProjectCode    string
	WBSCode        string
}

func eventID(kind string, workRecordRef string) uuid.UUID {
	return uuid.NewSHA1(laborNamespace, []byte("labor.work."+kind+":"+workRecordRef))
}

// LoggedEvent 装配 logged 信封并打成 outbox 行（事务内与业务写一起落库）。
// Nats-Msg-Id = event_id：JetStream duplicates 窗口内重投被去重。
func LoggedEvent(in WorkLoggedInput, companyRef string, occurredAt time.Time) (outbox.Event, error) {
	companyRef = strings.TrimSpace(companyRef)
	if companyRef == "" {
		return outbox.Event{}, fmt.Errorf("suite labor event requires company_ref")
	}
	if in.OrganizationID == uuid.Nil {
		return outbox.Event{}, fmt.Errorf("suite labor event requires organization_id")
	}
	if in.Minutes < 1 || in.Minutes > 24*60 {
		return outbox.Event{}, fmt.Errorf("minutes %d 超出 C-C 单条上界 [1,1440]", in.Minutes)
	}
	payload := map[string]any{
		"work_record_ref": in.WorkLogID.String(),
		"person_ref":      in.PersonRef,
		"minutes":         in.Minutes,
		"work_date":       in.WorkDate.UTC().Format("2006-01-02"),
	}
	if in.ProjectCode != "" {
		payload["project_code"] = in.ProjectCode
	}
	if in.WBSCode != "" {
		payload["wbs_code"] = in.WBSCode
	}
	if in.GradeCode != "" {
		payload["grade_code"] = in.GradeCode
	}
	return buildEvent(in.OrganizationID, eventID("logged", in.WorkLogID.String()), SubjectLogged,
		companyRef, in.WorkLogID.String(), occurredAt, payload)
}

// ReversedEvent 装配 reversed 信封（红冲=独立反向记录，minutes 取负）。
func ReversedEvent(in WorkReversedInput, companyRef string, occurredAt time.Time) (outbox.Event, error) {
	companyRef = strings.TrimSpace(companyRef)
	if companyRef == "" {
		return outbox.Event{}, fmt.Errorf("suite labor event requires company_ref")
	}
	if in.OrganizationID == uuid.Nil {
		return outbox.Event{}, fmt.Errorf("suite labor event requires organization_id")
	}
	if in.Minutes > -1 || in.Minutes < -24*60 {
		return outbox.Event{}, fmt.Errorf("minutes %d 超出 C-C 红冲上界 [-1440,-1]", in.Minutes)
	}
	payload := map[string]any{
		"work_record_ref": in.WorkLogID.String(),
		"reversal_of":     in.ReversalOf.String(),
		"minutes":         in.Minutes,
		"person_ref":      in.PersonRef,
	}
	if in.ProjectCode != "" {
		payload["project_code"] = in.ProjectCode
	}
	if in.WBSCode != "" {
		payload["wbs_code"] = in.WBSCode
	}
	return buildEvent(in.OrganizationID, eventID("reversed", in.WorkLogID.String()), SubjectReversed,
		companyRef, in.WorkLogID.String(), occurredAt, payload)
}

// buildEvent 组装 humanres 式样公开信封（套件统一九键；载荷无金额无姓名）。
// aggregate_id 用 work_logs.id（uuid 形态契约要求）；aggregate_version 恒 1
// （记录不可变，更正走 reversed + 新 logged）。
func buildEvent(organizationID, eventUUID uuid.UUID, eventType, companyRef, aggregateID string, occurredAt time.Time, payload map[string]any) (outbox.Event, error) {
	envelope := map[string]any{
		"event_id":          eventUUID.String(),
		"schema_version":    schemaVersion,
		"source_node":       sourceNode,
		"company_ref":       companyRef,
		"aggregate_id":      aggregateID,
		"aggregate_version": 1,
		"occurred_at":       occurredAt.UTC().Format(time.RFC3339),
		"event_type":        eventType,
		"payload":           payload,
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return outbox.Event{}, fmt.Errorf("marshal suite labor envelope: %w", err)
	}
	return outbox.Event{
		OrganizationID: organizationID,
		EventID:        eventUUID,
		Subject:        eventType,
		Payload:        raw,
		Headers: map[string]string{
			"event_type":  eventType,
			"event_id":    eventUUID.String(),
			"Nats-Msg-Id": eventUUID.String(),
		},
	}, nil
}
