package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newSuperWagieTestServer builds a fake SuperWagie Web UI server that speaks
// the subset of the opencode v2 API the backend uses. The returned cleanup
// closes the server.
func newSuperWagieTestServer(t *testing.T, assistantText string) (*httptest.Server, chan<- struct{}) {
	t.Helper()

	promptReceived := make(chan struct{}, 1)
	mux := http.NewServeMux()

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ses_test123"}`))
	})

	mux.HandleFunc("/api/session/ses_test123/prompt", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if p.ID == "" || p.Text == "" {
			http.Error(w, "missing id/text", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"messageID":"msg_test"}`))
		promptReceived <- struct{}{}
	})

	mux.HandleFunc("/api/event", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		// Wait until the prompt has been submitted before emitting events,
		// mirroring the real app's turn lifecycle.
		select {
		case <-promptReceived:
		case <-r.Context().Done():
			return
		}

		events := []any{
			map[string]any{"type": "session.text.delta", "properties": map[string]any{
				"sessionID": "ses_test123", "assistantMessageID": "msg_a", "ordinal": 1, "delta": "你好，",
			}},
			map[string]any{"type": "session.text.delta", "properties": map[string]any{
				"sessionID": "ses_test123", "assistantMessageID": "msg_a", "ordinal": 1, "delta": "世界",
			}},
			map[string]any{"type": "session.text.ended", "properties": map[string]any{
				"sessionID": "ses_test123", "assistantMessageID": "msg_a", "ordinal": 1, "text": assistantText,
			}},
			map[string]any{"type": "session.idle", "properties": map[string]any{
				"sessionID": "ses_test123",
			}},
		}
		for _, ev := range events {
			data, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	})

	srv := httptest.NewServer(mux)
	return srv, promptReceived
}

func superWagieBackendForServer(t *testing.T, srv *httptest.Server) *superwagieBackend {
	t.Helper()
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	return &superwagieBackend{cfg: Config{
		Env: map[string]string{
			"SUPERWAGIE_PORT": strconv.Itoa(port),
			"SUPERWAGIE_DIR":  t.TempDir(),
		},
		Logger: slog.Default(),
	}}
}

func TestSuperWagieExecute(t *testing.T) {
	const fullText = "你好，世界"
	srv, _ := newSuperWagieTestServer(t, fullText)
	defer srv.Close()

	b := superWagieBackendForServer(t, srv)
	sess, err := b.Execute(context.Background(), "说你好", ExecOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	var streamed strings.Builder
	for msg := range sess.Messages {
		if msg.Type == MessageText {
			streamed.WriteString(msg.Content)
		}
	}

	res := <-sess.Result
	if res.Status != "completed" {
		t.Fatalf("status = %q, error = %q", res.Status, res.Error)
	}
	if res.Output != fullText {
		t.Fatalf("output = %q, want %q", res.Output, fullText)
	}
	if res.SessionID != "ses_test123" {
		t.Fatalf("sessionID = %q", res.SessionID)
	}
	if got := streamed.String(); got != "你好，世界" {
		t.Fatalf("streamed = %q", got)
	}
}

func TestSuperWagieExecuteFailure(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	b := superWagieBackendForServer(t, srv)
	_, err := b.Execute(context.Background(), "hi", ExecOptions{})
	if err == nil {
		t.Fatal("expected error when session creation fails")
	}
	if !strings.Contains(err.Error(), "create session") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSuperWagieBaseURLDefault(t *testing.T) {
	b := &superwagieBackend{cfg: Config{Env: map[string]string{}}}
	if got := b.baseURL(); got != "http://127.0.0.1:"+superwagieDefaultPort {
		t.Fatalf("baseURL = %q", got)
	}
	b.cfg.Env["SUPERWAGIE_PORT"] = "12345"
	if got := b.baseURL(); got != "http://127.0.0.1:12345" {
		t.Fatalf("baseURL = %q", got)
	}
}

func TestNewSuperWagieBackend(t *testing.T) {
	b, err := New("superwagie", Config{Logger: slog.Default()})
	if err != nil {
		t.Fatalf("New(superwagie): %v", err)
	}
	if _, ok := b.(*superwagieBackend); !ok {
		t.Fatalf("got %T, want *superwagieBackend", b)
	}
	if !IsSupportedType("superwagie") {
		t.Fatal("superwagie must be in SupportedTypes")
	}
}

func TestSuperWagieExecuteCancelled(t *testing.T) {
	srv, _ := newSuperWagieTestServer(t, "ignored")
	defer srv.Close()

	b := superWagieBackendForServer(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	sess, err := b.Execute(ctx, "hi", ExecOptions{})
	if err != nil {
		// Cancellation before Execute returns is acceptable.
		return
	}
	// Drain both channels to avoid goroutine leaks in the test.
	go func() {
		for range sess.Messages {
		}
	}()
	res := <-sess.Result
	if res.Status == "" {
		t.Fatal("expected a result status")
	}
}
