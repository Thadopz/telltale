package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Thadopz/telltale/internal/diagnosis"
	"github.com/Thadopz/telltale/internal/runner/eino"
	"github.com/gogf/gf/v2/net/ghttp"
)

func TestHTTPRoutes(t *testing.T) {
	s := ghttp.GetServer(t.Name())
	s.SetAddr("127.0.0.1:0")
	s.SetDumpRouterMap(false)
	bindRoutes(s, diagnosis.NewService(eino.Runner{}), t.TempDir(), nil)
	if err := s.Start(); err != nil {
		t.Fatalf("start HTTP adapter: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Shutdown(); err != nil {
			t.Errorf("shut down HTTP adapter: %v", err)
		}
	})

	registered := make(map[string]string)
	for _, route := range s.GetRoutes() {
		if route.IsServiceHandler {
			registered[route.Method+" "+route.Route] = route.Middleware
		}
	}
	for _, route := range []string{
		"POST /api/chat",
		"POST /api/chat_stream",
		"POST /api/upload",
		"POST /api/actions/prepare",
		"POST /api/actions/confirm",
		"POST /api/actions/execute",
		"GET /api/profiles",
		"DELETE /api/profiles/{ProfileId}",
		"GET /api/profile_candidates",
		"POST /api/profile_candidates/{CandidateId}/confirm",
		"POST /api/profile_candidates/{CandidateId}/reject",
		"GET /api/events",
		"DELETE /api/events/{EventId}",
		"POST /api/memory/buffers/{ConversationId}/flush",
		"POST /api/consolidation/run",
		"GET /api/consolidation/candidates",
		"POST /api/consolidation/candidates/{CandidateId}/approve",
		"POST /api/consolidation/candidates/{CandidateId}/reject",
	} {
		middlewares, ok := registered[route]
		if !ok {
			t.Errorf("route %s is missing", route)
			continue
		}
		if !strings.Contains(middlewares, "CORSMiddleware") || !strings.Contains(middlewares, "ResponseMiddleware") {
			t.Errorf("route %s middleware = %q", route, middlewares)
		}
	}

	request := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"Question":" "}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	s.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"message":"question is required"`) {
		t.Fatalf("invalid chat response: status=%d body=%s", response.Code, response.Body)
	}

	request.Header.Set("Origin", "https://untrusted.example")
	response = httptest.NewRecorder()
	s.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("cross-origin chat response: status=%d body=%s", response.Code, response.Body)
	}
}

func TestChatStreamEvents(t *testing.T) {
	s := ghttp.GetServer(t.Name())
	s.SetAddr("127.0.0.1:0")
	s.SetDumpRouterMap(false)
	bindRoutes(s, diagnosis.NewService(eino.Runner{}), t.TempDir(), nil)
	if err := s.Start(); err != nil {
		t.Fatalf("start HTTP adapter: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Shutdown(); err != nil {
			t.Errorf("shut down HTTP adapter: %v", err)
		}
	})

	request := httptest.NewRequest(http.MethodPost, "/api/chat_stream?client_id=stream-check", strings.NewReader(`{"Question":" "}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	s.ServeHTTP(response, request)
	result := response.Result()
	defer result.Body.Close()
	if result.StatusCode != http.StatusOK || result.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream response: status=%d headers=%v", result.StatusCode, result.Header)
	}
	body := response.Body.String()
	connected := "event: connected\ndata: {\"status\":\"connected\",\"client_id\":\"stream-check\"}\n\n"
	streamError := "event: error\ndata: question is required\n\n"
	if start, failure := strings.Index(body, connected), strings.Index(body, streamError); start < 0 || failure <= start {
		t.Fatalf("stream did not send the connection event before the diagnosis error: %s", body)
	}
}

func TestAddressHelpersUseLocalDefault(t *testing.T) {
	if got := hostFromAddress(":6872"); got != "127.0.0.1" {
		t.Fatalf("host = %q", got)
	}
	if got := portFromAddress("127.0.0.1:7000"); got != 7000 {
		t.Fatalf("port = %d", got)
	}
	if got := netAddress("127.0.0.1", 6872); got != "127.0.0.1:6872" {
		t.Fatalf("address = %q", got)
	}
}

func TestValidateListenAddressRejectsAccidentalRemoteExposure(t *testing.T) {
	if err := validateListenAddress(context.Background(), "127.0.0.1:6872"); err != nil {
		t.Fatalf("loopback address should be allowed: %v", err)
	}
	if err := validateListenAddress(context.Background(), "[::1]:6872"); err != nil {
		t.Fatalf("IPv6 loopback address should be allowed: %v", err)
	}
	if err := validateListenAddress(context.Background(), "0.0.0.0:6872"); err == nil {
		t.Fatal("expected wildcard address to require an explicit remote opt-in")
	}
}
