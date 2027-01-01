package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

// superwagieBackend drives SuperWagie (犇马) through its local Web UI HTTP
// server rather than spawning a CLI. The server exposes the full opencode v2
// API under /api: a turn is POST /api/session/{id}/prompt plus an SSE stream
// on GET /api/event, whose `session.text.delta` / `session.text.ended` events
// carry the assistant text and `session.idle` marks the end of the turn.
//
// Configuration is supplied through Config.Env (the agent's custom_env), so
// no schema migration is needed:
//
//   - SUPERWAGIE_EXE   absolute path to the SuperWagie desktop executable.
//                      Optional when the server is already running.
//   - SUPERWAGIE_PORT  Web UI port (default 60502, matching the app's
//                      desktopLocalPort setting).
//   - SUPERWAGIE_DIR   working directory for the opencode session (defaults
//                      to opts.Cwd). Must be a trusted directory in the app.
//   - SUPERWAGIE_TOKEN optional UI session cookie value / bearer token when
//                      the app has a desktop UI password set.
//
// The backend spawns and detaches the app when the server is unreachable, then
// polls /health until it is ready. It never depends on the
// SUPERWAGIE_MODEL_OPENCODE_URL / OPENCODE_SERVER_PASSWORD env vars: those are
// injected by the app into its own opencode child processes only, and are
// invisible to the daemon.
type superwagieBackend struct {
	cfg Config
}

const (
	superwagieDefaultPort  = "57123"
	superwagieReadyTimeout = 90 * time.Second
	superwagiePollInterval = 500 * time.Millisecond
	superwagieEventBufSize = 256
	superwagieHTTPTimeout  = 10 * time.Second
)

type superwagieEvent struct {
	Type       string              `json:"type"`
	Data       superwagieEventBody `json:"data"`
	Properties superwagieEventBody `json:"properties"`
}

type superwagieEventBody struct {
	SessionID          string          `json:"sessionID"`
	AssistantMessageID string          `json:"assistantMessageID"`
	Ordinal            int             `json:"ordinal"`
	Delta              string          `json:"delta"`
	Text               string          `json:"text"`
	Error              json.RawMessage `json:"error"`
}

func (e superwagieEvent) body() superwagieEventBody {
	if e.Data.SessionID != "" || e.Data.Delta != "" || e.Data.Text != "" || len(e.Data.Error) > 0 {
		return e.Data
	}
	return e.Properties
}

func superwagieErrorText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	var shaped struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &shaped) == nil {
		message := strings.TrimSpace(shaped.Message)
		kind := strings.TrimSpace(shaped.Type)
		if kind != "" && message != "" {
			return kind + ": " + message
		}
		if message != "" {
			return message
		}
		return kind
	}
	return trimmed
}

func (b *superwagieBackend) baseURL() string {
	port := strings.TrimSpace(b.cfg.Env["SUPERWAGIE_PORT"])
	if port == "" {
		port = superwagieDefaultPort
	}
	return "http://127.0.0.1:" + port
}

func (b *superwagieBackend) client() *http.Client {
	return &http.Client{Timeout: superwagieHTTPTimeout}
}

func (b *superwagieBackend) applyAuth(req *http.Request) {
	if tok := strings.TrimSpace(b.cfg.Env["SUPERWAGIE_TOKEN"]); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

// serverAlive reports whether the SuperWagie Web UI server accepts requests.
func (b *superwagieBackend) serverAlive(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.baseURL()+"/health", nil)
	if err != nil {
		return false
	}
	b.applyAuth(req)
	resp, err := b.client().Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode < 500
}

// ensureServer starts SuperWagie (detached) if it is not running, then waits
// for its HTTP server to become ready. exePath may be empty, in which case a
// set of common install locations is searched.
func (b *superwagieBackend) ensureServer(ctx context.Context) error {
	if b.serverAlive(ctx) {
		return nil
	}
	// The daemon passes the runtime's resolved executable path (the profile's
	// per-machine override) as cfg.ExecutablePath. Prefer it so the operator
	// only has to set the path once — as the profile's command path — and the
	// agent's custom_env need not repeat it.
	exe := strings.TrimSpace(b.cfg.ExecutablePath)
	if exe == "" {
		exe = strings.TrimSpace(b.cfg.Env["SUPERWAGIE_EXE"])
	}
	if exe == "" {
		exe = findSuperWagieExecutable()
	}
	if exe == "" {
		return fmt.Errorf("superwagie server unreachable at %s and no executable configured (set SUPERWAGIE_EXE in the agent's custom_env)", b.baseURL())
	}
	if _, err := os.Stat(exe); err != nil {
		return fmt.Errorf("superwagie executable not found at %q: %w", exe, err)
	}

	b.cfg.Logger.Info("superwagie: starting desktop app", "exe", exe)
	if err := startDetached(exe); err != nil {
		return fmt.Errorf("start superwagie: %w", err)
	}

	deadline := time.Now().Add(superwagieReadyTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if b.serverAlive(ctx) {
			b.cfg.Logger.Info("superwagie: server ready", "url", b.baseURL())
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(superwagiePollInterval):
		}
	}
	return fmt.Errorf("superwagie server did not become ready within %s", superwagieReadyTimeout)
}

// findSuperWagieExecutable searches common Windows install locations. It is
// deliberately conservative: a wrong binary is worse than asking the operator
// to configure SUPERWAGIE_EXE explicitly.
func findSuperWagieExecutable() string {
	candidates := []string{
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "SuperWagie", "SuperWagie.exe"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "SuperWagie", "SuperWagie.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "SuperWagie", "SuperWagie.exe"),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "SuperWagie", "SuperWagie.exe"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "犇马", "犇马.exe"),
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}

// startDetached launches a long-running GUI process that outlives the daemon's
// turn context. On Windows it uses `cmd /c start ""` so no console window is
// attached; elsewhere it uses setsid through `sh -c`.
func startDetached(exe string) error {
	if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/c", "start", `""`, `"`+exe+`"`)
		cmd.Dir = filepath.Dir(exe)
		return cmd.Start()
	}
	cmd := exec.Command("sh", "-c", `"`+exe+`" >/dev/null 2>&1 &`)
	cmd.Dir = filepath.Dir(exe)
	return cmd.Start()
}

func (b *superwagieBackend) postJSON(ctx context.Context, path string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL()+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	b.applyAuth(req)
	resp, err := b.client().Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("POST %s -> HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode %s: %w", path, err)
		}
	}
	return nil
}

// createSession opens a fresh opencode session in the trusted working dir.
func (b *superwagieBackend) createSession(ctx context.Context, directory string) (string, error) {
	var out struct {
		ID   string `json:"id"`
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	body := map[string]any{}
	if directory != "" {
		body["location"] = map[string]any{"directory": directory}
	}
	if err := b.postJSON(ctx, "/api/session", body, &out); err != nil {
		return "", err
	}
	sessionID := strings.TrimSpace(out.Data.ID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(out.ID)
	}
	if sessionID == "" {
		return "", fmt.Errorf("superwagie create session: empty id")
	}
	return sessionID, nil
}

// streamEvents connects to the SSE event stream and forwards assistant text
// deltas to msgCh. It stops at session.idle / session.error or on ctx cancel.
func (b *superwagieBackend) streamEvents(ctx context.Context, sessionID, directory string, msgCh chan<- Message) (string, error) {
	endpoint := b.baseURL() + "/api/event"
	if directory != "" {
		endpoint += "?directory=" + url.QueryEscape(directory)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "text/event-stream")
	b.applyAuth(req)
	// SSE is a long-lived stream: a client with a request Timeout would cut
	// the connection after 10s and truncate the turn. Lifetime is bounded by
	// ctx instead.
	streamClient := &http.Client{}
	resp, err := streamClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET /api/event: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("GET /api/event -> HTTP %d", resp.StatusCode)
	}

	var fullText strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 2<<20)
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return fullText.String(), ctx.Err()
		default:
		}
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var ev superwagieEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			continue
		}
		// /api/event is machine-wide: every opencode session on this host
		// publishes here. Ignore events belonging to other sessions or their
		// text would leak into this turn's output.
		body := ev.body()
		eventSession := strings.TrimSpace(body.SessionID)
		if eventSession != "" && eventSession != sessionID {
			continue
		}
		switch ev.Type {
		case "session.text.delta":
			if body.Delta != "" {
				fullText.WriteString(body.Delta)
				trySend(msgCh, Message{Type: MessageText, Content: body.Delta, SessionID: sessionID})
			}
		case "session.text.ended":
			// The final full text is authoritative; keep it as the result so a
			// dropped delta cannot lose output.
			if body.Text != "" {
				fullText.Reset()
				fullText.WriteString(body.Text)
			}
		case "session.idle", "session.execution.succeeded":
			if body.SessionID == "" || body.SessionID == sessionID {
				return fullText.String(), nil
			}
		case "session.error", "session.execution.failed", "session.execution.interrupted":
			msg := superwagieErrorText(body.Error)
			if msg == "" {
				msg = ev.Type
			}
			return fullText.String(), fmt.Errorf("superwagie session error: %s", msg)
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return fullText.String(), fmt.Errorf("read /api/event: %w", err)
	}
	return fullText.String(), nil
}

// Execute implements Backend.
func (b *superwagieBackend) Execute(ctx context.Context, prompt string, opts ExecOptions) (*Session, error) {
	runCtx, cancel := runContext(ctx, opts.Timeout)

	msgCh := make(chan Message, superwagieEventBufSize)
	resCh := make(chan Result, 1)
	var finished atomic.Bool

	if err := b.ensureServer(runCtx); err != nil {
		cancel()
		return nil, err
	}

	directory := strings.TrimSpace(b.cfg.Env["SUPERWAGIE_DIR"])
	if directory == "" {
		directory = opts.Cwd
	}

	sessionID, err := b.createSession(runCtx, directory)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("superwagie create session: %w", err)
	}

	go func() {
		defer close(msgCh)
		defer close(resCh)
		defer cancel()
		start := time.Now()

		// Connect the SSE stream first so no event is missed between prompt
		// submission and subscription.
		type streamResult struct {
			text string
			err  error
		}
		streamDone := make(chan streamResult, 1)
		go func() {
			text, err := b.streamEvents(runCtx, sessionID, directory, msgCh)
			streamDone <- streamResult{text: text, err: err}
		}()

		// Give the SSE handler a brief moment to establish the connection.
		time.Sleep(150 * time.Millisecond)

		msgID := fmt.Sprintf("msg_%d", time.Now().UnixNano())
		promptBody := map[string]any{
			"id":    msgID,
			"text":  prompt,
			"files": []any{},
		}
		if err := b.postJSON(runCtx, "/api/session/"+url.PathEscape(sessionID)+"/prompt", promptBody, nil); err != nil {
			finished.Store(true)
			resCh <- Result{Status: "failed", Error: err.Error(), DurationMs: time.Since(start).Milliseconds(), SessionID: sessionID}
			return
		}

		sr := <-streamDone
		finished.Store(true)
		duration := time.Since(start).Milliseconds()
		if sr.err != nil && sr.err != context.Canceled {
			resCh <- Result{Status: "failed", Error: sr.err.Error(), Output: sr.text, DurationMs: duration, SessionID: sessionID}
			return
		}
		text := strings.TrimSpace(sr.text)
		if text == "" {
			resCh <- Result{Status: "failed", Error: "superwagie returned no text", DurationMs: duration, SessionID: sessionID}
			return
		}
		resCh <- Result{Status: "completed", Output: text, DurationMs: duration, SessionID: sessionID}
	}()

	return &Session{
		Messages: msgCh,
		Result:   resCh,
		TerminalObserved: func() bool {
			return finished.Load()
		},
	}, nil
}

// compile-time interface check
var _ Backend = (*superwagieBackend)(nil)

// keep net imported on platforms where the client may need explicit dialing
var _ = net.JoinHostPort
