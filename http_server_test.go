package gowk

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// TestMethodNotAllowedReturns405WithAllow 固定 405 的契约：
// 路径存在但方法不对时必须是 405 + Allow 头，而不是 404——把两者混为一谈
// 会让客户端以为资源不存在、去做无意义的路径检查。
func TestMethodNotAllowedReturns405WithAllow(t *testing.T) {
	engine := New()
	engine.GET("/api/v1/users/:id", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	engine.PATCH("/api/v1/users/:id", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	engine.DELETE("/api/v1/users/me", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })

	cases := []struct {
		method      string
		path        string
		wantAllowed []string
	}{
		{http.MethodPut, "/api/v1/users/1", []string{http.MethodGet, http.MethodPatch}},
		{http.MethodPost, "/api/v1/users/me", []string{http.MethodDelete}},
	}

	for _, c := range cases {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(c.method, c.path, nil)
		engine.ServeHTTP(recorder, request)

		if recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: status = %d, want 405", c.method, c.path, recorder.Code)
		}
		allow := recorder.Header().Get("Allow")
		for _, method := range c.wantAllowed {
			if !strings.Contains(allow, method) {
				t.Errorf("%s %s: Allow = %q, 缺少 %s", c.method, c.path, allow, method)
			}
		}

		var body ErrorCode
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s: 响应不是 JSON: %v", c.method, c.path, err)
		}
		if body.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: body.code = %d, want 405", c.method, c.path, body.Code)
		}
	}
}

// TestUnknownPathStillReturns404 确认 405 开关没有把真正的未知路径也变成 405。
func TestUnknownPathStillReturns404(t *testing.T) {
	engine := New()
	engine.GET("/api/v1/users", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })

	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/nothing-here", nil))

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
	if allow := recorder.Header().Get("Allow"); allow != "" {
		t.Errorf("404 不应带 Allow 头，得到 %q", allow)
	}
}

// TestCheckLoginUnauthorizedBody 固定 401 的响应体：code 与状态码一致、文案中文。
// 之前是 code=99 + "Authentication required"，前端按 code 分支时得特判。
func TestCheckLoginUnauthorizedBody(t *testing.T) {
	engine := New()
	engine.GET("/private", CheckLogin, func(ctx *gin.Context) { ctx.Status(http.StatusOK) })

	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/private", nil))

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}

	var body struct {
		Success bool   `json:"success"`
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if body.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401", body.Code)
	}
	if body.Success {
		t.Error("success 应为 false")
	}
	if strings.Contains(body.Message, "Authentication required") {
		t.Errorf("文案仍是英文默认值: %q", body.Message)
	}
}
