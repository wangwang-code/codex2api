package security

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestDashboardGatekeeper_IsOpenAndTTL(t *testing.T) {
	g := NewDashboardGatekeeper(false, "secret123")
	if g.IsOpen() {
		t.Fatal("expected closed by default")
	}

	// 开启无 TTL
	g.Set(true, 0)
	if !g.IsOpen() {
		t.Fatal("expected open")
	}

	// 开启带 50ms TTL
	g.Set(true, 50*time.Millisecond)
	if !g.IsOpen() {
		t.Fatal("expected open within TTL")
	}

	time.Sleep(70 * time.Millisecond)
	if g.IsOpen() {
		t.Fatal("expected closed after TTL expiry")
	}

	// 手动关
	g.Set(true, 0)
	g.Set(false, 0)
	if g.IsOpen() {
		t.Fatal("expected closed after manual disable")
	}
}

func TestIsLoopback(t *testing.T) {
	testCases := []struct {
		addr     string
		expected bool
	}{
		{"127.0.0.1:8080", true},
		{"[::1]:8080", true},
		{"127.0.0.1", true},
		{"localhost:1234", true},
		{"192.168.1.100:8080", false},
		{"10.0.0.5:8080", false},
		{"43.155.202.55:22", false},
	}

	for _, tc := range testCases {
		res := IsLoopback(tc.addr)
		if res != tc.expected {
			t.Errorf("IsLoopback(%s) = %v; want %v", tc.addr, res, tc.expected)
		}
	}
}

func TestInternalDashboardRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()

	gatekeeper := NewDashboardGatekeeper(false, "my-secret-token")
	gatekeeper.RegisterInternalRoutes(r)

	// 受保护的业务面板
	r.GET("/admin", DashboardGateMiddleware(gatekeeper), func(c *gin.Context) {
		c.String(http.StatusOK, "admin page")
	})

	// 1. 默认状态下访问 /admin 应该 404
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/admin", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when closed, got %d", w.Code)
	}

	// 2. 非回环 IP 访问内部控制端点应返回 403
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "/internal/dashboard", nil)
	req.RemoteAddr = "1.2.3.4:12345"
	req.Header.Set("Authorization", "Bearer my-secret-token")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback, got %d", w.Code)
	}

	// 3. 回环 IP 但无 token 访问内部控制端点应返回 401
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "/internal/dashboard", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing token, got %d", w.Code)
	}

	// 4. 回环 IP + 错误 token 应返回 401
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "/internal/dashboard", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Internal-Token", "wrong-token")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong token, got %d", w.Code)
	}

	// 5. 正确鉴权查询状态
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "/internal/dashboard", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer my-secret-token")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	// 6. 开启面板
	body := []byte(`{"enable": true, "ttl_seconds": 3600}`)
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodPost, "/internal/dashboard", bytes.NewBuffer(body))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer my-secret-token")
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["enabled"] != true {
		t.Fatalf("expected enabled=true, got %v", resp["enabled"])
	}

	// 7. 现在访问 /admin 应该能打开了 (200)
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "/admin", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 when opened, got %d", w.Code)
	}

	// 8. 关闭面板
	body = []byte(`{"enable": false}`)
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodPost, "/internal/dashboard", bytes.NewBuffer(body))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer my-secret-token")
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	// 9. 再次访问 /admin 应该重新变为 404
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "/admin", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after close, got %d", w.Code)
	}
}
