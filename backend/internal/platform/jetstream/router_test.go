package jetstream

import (
	"context"
	"strings"
	"testing"
)

type fakeRoute struct {
	prefix string
	called int
}

func (f *fakeRoute) Publish(_ context.Context, _ string, _ []byte, _ map[string]string) error {
	f.called++
	return nil
}

func (f *fakeRoute) Matches(subject string) bool {
	prefix := strings.TrimSpace(f.prefix)
	return subject == prefix || strings.HasPrefix(subject, prefix+".")
}

func TestRouterRoutesByPrefix(t *testing.T) {
	dev := &fakeRoute{prefix: "dev"}
	labor := &fakeRoute{prefix: "labor"}
	router := NewRouter(dev, labor)

	if err := router.Publish(context.Background(), "dev.v1.work.logged", nil, nil); err != nil {
		t.Fatalf("dev 路由失败：%v", err)
	}
	if err := router.Publish(context.Background(), "labor.work.logged.v1", nil, nil); err != nil {
		t.Fatalf("labor 路由失败：%v", err)
	}
	if dev.called != 1 || labor.called != 1 {
		t.Fatalf("路由计数不对：dev=%d labor=%d", dev.called, labor.called)
	}
	// 前缀相近但不属于任何流：laborx 不匹配 labor。
	if err := router.Publish(context.Background(), "laborx.y", nil, nil); err == nil {
		t.Fatal("无匹配 subject 应报错而不是猜一条流")
	}
	// 空 Router 一律报错。
	if err := NewRouter().Publish(context.Background(), "dev.v1", nil, nil); err == nil {
		t.Fatal("空 Router 应报错")
	}
}

func TestClientMatches(t *testing.T) {
	c := &Client{prefix: "dev"}
	for subject, want := range map[string]bool{
		"dev":                  true,
		"dev.v1.work.logged":   true,
		"devx.v1":              false,
		"labor.work.logged.v1": false,
	} {
		if got := c.Matches(subject); got != want {
			t.Fatalf("Matches(%q) = %v，want %v", subject, got, want)
		}
	}
	// 空前缀永不匹配（防止 Router 把无主客户端当默认路由）。
	if (&Client{}).Matches("dev.v1") {
		t.Fatal("空前缀不应匹配任何 subject")
	}
}
