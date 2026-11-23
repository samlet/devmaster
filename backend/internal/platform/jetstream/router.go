package jetstream

import (
	"context"
	"fmt"
	"strings"
)

// routeClient 是 Router 的路由单元抽象：*Client 天然满足（Publish + Matches）。
type routeClient interface {
	Publish(ctx context.Context, subject string, data []byte, headers map[string]string) error
	Matches(subject string) bool
}

// Router 按 subject 前缀把投递路由到绑定了对应流的 Client。
//
// 为什么需要它：一个 jetstream.Client 只绑一条流（CreateStream 按
// SubjectPrefix 建/校验），而 outbox 里现在有两套词汇——dev.v1.* 走
// DEVMASTER_EVENTS，labor.work.* 走 LABOR_EVENTS（套件流归 PPM 消费方/
// 平台持有）。往 dev 的 js 上发 labor 主题会因 "no stream matches subject"
// 永久滞留。Router 让 relay 持有两个只读客户端，按前缀分流。
type Router struct {
	clients []routeClient
}

// NewRouter 构造前缀路由。clients 顺序即匹配顺序（先登记优先）。
func NewRouter(clients ...routeClient) *Router {
	return &Router{clients: clients}
}

// Publish 选出 subject 前缀匹配的 Client 投递；无匹配返回错误而不是
// 猜一条流（猜错 = 事件静默滞留 outbox）。
func (r *Router) Publish(ctx context.Context, subject string, data []byte, headers map[string]string) error {
	subject = strings.TrimSpace(subject)
	for _, client := range r.clients {
		if client != nil && client.Matches(subject) {
			return client.Publish(ctx, subject, data, headers)
		}
	}
	return fmt.Errorf("jetstream: no stream client matches subject %q", subject)
}
