package http

import (
	"bytes"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestBFFSignatureV2CoversMethodPathQueryAndOrganization(t *testing.T) {
	const secret = "test-bff-secret-at-least-32-bytes-long"
	organization := uuid.MustParse("00000000-0000-0000-0000-000000000001").String()
	body := []byte(`{"hello":"world"}`)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature := bffSignature(secret, timestamp, "POST", "/api/products", "limit=10", body, organization)

	request := httptest.NewRequest("POST", "/api/products?limit=10", bytes.NewReader(body))
	request.Header.Set("X-BFF-Timestamp", timestamp)
	request.Header.Set("X-BFF-Signature", signature)
	request.Header.Set("X-BFF-Organization", organization)

	server := &Server{bffSecret: secret, defaultOrganizationID: uuid.Nil}
	if !server.validBFFSignature(request, body) {
		t.Fatal("v2 签名应当通过")
	}
	org, err := server.organizationFrom(request)
	if err != nil || org.String() != organization {
		t.Fatalf("organizationFrom=%v err=%v", org, err)
	}

	// 改 query 必须失败：query 在签名覆盖范围内。
	tampered := httptest.NewRequest("POST", "/api/products?limit=100", bytes.NewReader(body))
	tampered.Header = request.Header.Clone()
	if server.validBFFSignature(tampered, body) {
		t.Fatal("改 query 后签名不应通过")
	}
}

func TestLegacyBFFSignatureRejectedWhenOrganizationIsRequired(t *testing.T) {
	const secret = "test-bff-secret-at-least-32-bytes-long"
	body := []byte(`{}`)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	// 旧格式：ts + "\n" + body，没有 method/path/query/org。
	legacy := bffSignature(secret, timestamp, "", "", "", body, "")
	// bffSignature 的 v2 结果不是 legacy；这里直接构造旧格式。
	_ = legacy

	request := httptest.NewRequest("POST", "/api/products", bytes.NewReader(body))
	request.Header.Set("X-BFF-Timestamp", timestamp)
	request.Header.Set("X-BFF-Signature", signLegacyForTest(secret, timestamp, body))

	server := &Server{bffSecret: secret, defaultOrganizationID: uuid.Nil}
	if server.validBFFSignature(request, body) {
		t.Fatal("生产（无默认组织）下旧格式必须拒绝")
	}

	devServer := &Server{bffSecret: secret, defaultOrganizationID: uuid.MustParse("00000000-0000-0000-0000-000000000001")}
	if !devServer.validBFFSignature(request, body) {
		t.Fatal("开发态应兼容旧格式")
	}
}

func TestBFFSignatureKnownVector(t *testing.T) {
	// 由 web/lib/bff.ts 的同一条 message 计算出的固定值；跨语言改格式时先改这里。
	got := bffSignature("secret", "1700000000", "POST", "/api/products", "limit=10",
		[]byte(`{"a":1}`), "00000000-0000-0000-0000-000000000001")
	want := "cccae47b488c9a300e8e48e5d66ddc2d22f2b0fc7c97e046810f4df243972f58"
	if got != want {
		t.Fatalf("signature=%s want=%s", got, want)
	}
}
