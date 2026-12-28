package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestNewAPIServerFailsClosedWithoutToken(t *testing.T) {
	for _, tok := range []string{"", "   "} {
		_, err := NewAPIServer(APIConfig{APIToken: tok}, http.NotFoundHandler())
		if !errors.Is(err, ErrMissingAPIToken) {
			t.Fatalf("token %q: err = %v, want ErrMissingAPIToken", tok, err)
		}
	}
}

func TestNormalizeAndStripBasePath(t *testing.T) {
	if got := NormalizeBasePath("workspaces/container/1/"); got != "/workspaces/container/1" {
		t.Fatalf("NormalizeBasePath = %q", got)
	}
	if got := NormalizeBasePath("/"); got != "" {
		t.Fatalf("NormalizeBasePath('/') = %q", got)
	}
	if got := NormalizeBasePath("  "); got != "" {
		t.Fatalf("NormalizeBasePath('  ') = %q", got)
	}

	cases := []struct {
		base, path string
		want       string
		ok         bool
	}{
		{"", "/files", "/files", true},
		{"/workspaces/container/1", "/workspaces/container/1/files", "/files", true},
		{"/workspaces/container/1", "/workspaces/container/1", "/", true},
		{"/workspaces/container/1", "/workspaces/container/12/files", "", false},
		{"/projects/container/abc", "/other/commands", "", false},
	}
	for _, tc := range cases {
		got, ok := StripBasePath(tc.base, tc.path)
		if ok != tc.ok || got != tc.want {
			t.Errorf("StripBasePath(%q, %q) = (%q, %v), want (%q, %v)", tc.base, tc.path, got, ok, tc.want, tc.ok)
		}
	}
}

func TestAPIServerAuthBasePathHeadersAndWebSocketHijack(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/commands", func(w http.ResponseWriter, r *http.Request) {
		_ = WriteJSON(w, http.StatusOK, map[string]string{"path": r.URL.Path})
	})
	mux.HandleFunc("/terminal/commands/c1", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("websocket.Accept failed (hijack broken?): %v", err)
			return
		}
		defer conn.CloseNow()
		typ, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), typ, append([]byte("ack:"), data...))
	})

	srv, err := NewAPIServer(APIConfig{
		APIToken: "super-secret",
		BasePath: "/workspaces/container/123/",
	}, mux)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Serve(ln); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	}()

	baseURL := "http://" + srv.Addr()

	// Missing token -> 401 + nosniff + no CORS.
	resp, err := http.Get(baseURL + "/workspaces/container/123/commands")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", resp.StatusCode)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unexpected CORS header")
	}

	// Wrong token -> 401.
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/workspaces/container/123/commands", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
	}

	// Valid token + mismatched base prefix (1234 vs 123) -> 404.
	req, _ = http.NewRequest(http.MethodGet, baseURL+"/workspaces/container/1234/commands", nil)
	req.Header.Set("Authorization", "Bearer super-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong base prefix status = %d, want 404", resp.StatusCode)
	}

	// Valid token + matching base prefix -> 200 with stripped path.
	req, _ = http.NewRequest(http.MethodGet, baseURL+"/workspaces/container/123/commands", nil)
	req.Header.Set("Authorization", "Bearer super-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || payload["path"] != "/commands" {
		t.Fatalf("got status=%d payload=%v, want 200 /commands", resp.StatusCode, payload)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unexpected CORS header on 200")
	}

	// WebSocket upgrade through base path + auth must succeed (http.Hijacker intact).
	wsURL := "ws://" + srv.Addr() + "/workspaces/container/123/terminal/commands/c1"
	wsConn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer super-secret"}},
	})
	if err != nil {
		t.Fatalf("websocket.Dial failed: %v", err)
	}
	defer wsConn.CloseNow()
	if err := wsConn.Write(context.Background(), websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	_, msg, err := wsConn.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if string(msg) != "ack:hi" {
		t.Fatalf("ws got %q, want ack:hi", string(msg))
	}
}

func TestHooksServer(t *testing.T) {
	var (
		gotCmdID string
		gotBody  []byte
		calls    int
	)
	srv, err := NewHooksServer(HooksConfig{MaxBodyBytes: 64}, func(commandID string, body []byte) []byte {
		gotCmdID = commandID
		gotBody = body
		calls++
		if commandID == "answered" {
			return []byte(`{"a":1}`)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Serve(ln); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	}()

	baseURL := "http://" + srv.Addr()

	// Wrong method / path -> 404.
	resp, err := http.Get(baseURL + HooksPath + "?commandId=c1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET status = %d, want 404", resp.StatusCode)
	}

	// Valid POST -> 200.
	resp, err = http.Post(baseURL+HooksPath+"?commandId=cmd-42", "application/json", strings.NewReader(`{"hook_event_name":"Stop"}`))
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST status = %d, want 200", resp.StatusCode)
	}
	if len(bodyBytes) != 0 {
		t.Fatalf("expected empty 200 body, got %q", string(bodyBytes))
	}
	if calls != 1 || gotCmdID != "cmd-42" || string(gotBody) != `{"hook_event_name":"Stop"}` {
		t.Fatalf("handler got calls=%d id=%q body=%q", calls, gotCmdID, string(gotBody))
	}

	// What the handler returns is the answer.
	resp, err = http.Post(baseURL+HooksPath+"?commandId=answered", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(bodyBytes) != `{"a":1}` || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("answered %d %q %v", resp.StatusCode, bodyBytes, resp.Header)
	}

	// Oversized body -> 413.
	resp, err = http.Post(baseURL+HooksPath+"?commandId=cmd-big", "application/json", bytes.NewReader(bytes.Repeat([]byte("x"), 128)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", resp.StatusCode)
	}
}

func TestReadJSON(t *testing.T) {
	var dst struct {
		Name string `json:"name"`
	}
	req, _ := http.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"qits"}`))
	if err := ReadJSON(req, &dst, 64); err != nil {
		t.Fatalf("ReadJSON unexpected error: %v", err)
	}
	if dst.Name != "qits" {
		t.Fatalf("dst.Name = %q, want qits", dst.Name)
	}

	// Too big.
	req2, _ := http.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"0123456789"}`))
	if err := ReadJSON(req2, &dst, 8); err == nil {
		t.Fatal("expected size error")
	}

	// Invalid JSON.
	req3, _ := http.NewRequest(http.MethodPost, "/", strings.NewReader(`{not json`))
	if err := ReadJSON(req3, &dst, 64); err == nil {
		t.Fatal("expected JSON error")
	}
}

func TestTheRegistrationIsUnknownUnlessThereIsOne(t *testing.T) {
	for _, launches := range []http.HandlerFunc{nil, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }} {
		srv, err := NewHooksServer(HooksConfig{Launches: launches}, func(string, []byte) []byte { t.Error("a hook"); return nil })
		if err != nil {
			t.Fatal(err)
		}
		for method, want := range map[string]int{http.MethodPost: http.StatusAccepted, http.MethodGet: http.StatusNotFound} {
			if launches == nil {
				want = http.StatusNotFound
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, httptest.NewRequest(method, LaunchesPath, strings.NewReader("{}")))
			if w.Code != want {
				t.Errorf("%s: %d, not %d", method, w.Code, want)
			}
		}
	}
}
