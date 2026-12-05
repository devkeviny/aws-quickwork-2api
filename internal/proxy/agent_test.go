package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quickwork-openai/internal/accounts"
	"quickwork-openai/internal/config"
	"quickwork-openai/internal/outbound"
	"quickwork-openai/internal/store"
)

func TestNormalizeChatAgentShortID(t *testing.T) {
	cases := []struct{ in, want string }{
		{"arn:aws:quicksight:us-east-1:123456789012:agent/abc-123", "abc-123"},
		{"abc-123", "abc-123"},
		{"  abc-123  ", "abc-123"},
		{"", ""},
		{"a/b/c", "c"},
		{"trailing/", "trailing/"},
	}
	for _, tc := range cases {
		if got := NormalizeChatAgentShortID(tc.in); got != tc.want {
			t.Errorf("NormalizeChatAgentShortID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEncodeParseAgentFrame(t *testing.T) {
	body, err := encodeAgentFrame("get_chat_agents", map[string]any{})
	if err != nil {
		t.Fatalf("encodeAgentFrame: %v", err)
	}
	ev, err := parseAgentEvent(body)
	if err != nil {
		t.Fatalf("parseAgentEvent: %v", err)
	}
	if ev.Type != "get_chat_agents" {
		t.Errorf("event type = %q, want %q", ev.Type, "get_chat_agents")
	}
	if _, err := parseAgentEvent([]byte("{not json")); err == nil {
		t.Errorf("parseAgentEvent(invalid) should fail")
	}
	if _, err := parseAgentEvent([]byte(`{"payload":{}}`)); err == nil {
		t.Errorf("parseAgentEvent(no type) should fail")
	}
}

func TestParseChatAgents(t *testing.T) {
	payload := json.RawMessage(`{"agents":[
		{"agentId":"arn:aws:quicksight:us-east-1:1:agent/aaa","name":"Default","isSystem":true},
		{"agent_id":"bbb","name":"Coding Assistant","description":"d","systemPrompt":"p","is_system":false},
		{"agentId":"","name":"nameless"},
		{"agentId":"ccc","name":"Other"}
	]}`)
	agents, err := parseChatAgents(payload)
	if err != nil {
		t.Fatalf("parseChatAgents: %v", err)
	}
	if len(agents) != 3 {
		t.Fatalf("got %d agents, want 3 (empty id skipped)", len(agents))
	}
	if agents[0].ShortID != "aaa" || !agents[0].IsSystem {
		t.Errorf("agent[0] = %+v, want short id aaa and system", agents[0])
	}
	if agents[1].ShortID != "bbb" || agents[1].Name != "Coding Assistant" || agents[1].SystemPrompt != "p" {
		t.Errorf("agent[1] = %+v, want bbb / Coding Assistant / p", agents[1])
	}
	if agents[2].ShortID != "ccc" {
		t.Errorf("agent[2] = %+v, want ccc", agents[2])
	}
}

func TestFindCodingAgent(t *testing.T) {
	agents := []ChatAgentInfo{
		{AgentID: "sys-1", ShortID: "sys-1", Name: "Default", IsSystem: true},
		{AgentID: "x", ShortID: "x", Name: "Quick2API Bridge"},
		{AgentID: "y", ShortID: "y", Name: "Coding Assistant"},
	}
	// Legacy names are checked in order; "Coding Assistant" is first.
	if got := findCodingAgent(agents); got == nil || got.ShortID != "y" {
		t.Errorf("findCodingAgent = %v, want y", got)
	}
	if got := findCodingAgent(agents[:1]); got != nil {
		t.Errorf("findCodingAgent(system only) = %v, want nil", got)
	}
	if got := findCodingAgent(nil); got != nil {
		t.Errorf("findCodingAgent(nil) = %v, want nil", got)
	}
}

// mockAgentServer is a fake QuickWork control-plane WebSocket. It speaks the
// AIDP envelope (the test session uses provider "social") and answers agent
// frames from a scripted agent list. Received frame types are recorded.
type mockAgentServer struct {
	t *testing.T

	mu       sync.Mutex
	agents   []ChatAgentInfo
	received []string
	// failGet, when set, makes get_chat_agents answer with an error event.
	failGet bool
	// silent, when set, makes the server never answer agent frames.
	silent bool
	// created records the agent created by create_agent_draft.
	created string
}

func (m *mockAgentServer) setAgents(agents []ChatAgentInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.agents = agents
}

func (m *mockAgentServer) getAgents() []ChatAgentInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ChatAgentInfo, len(m.agents))
	copy(out, m.agents)
	return out
}

func (m *mockAgentServer) record(frameType string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.received = append(m.received, frameType)
}

func (m *mockAgentServer) saw(frameType string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.received {
		if r == frameType {
			return true
		}
	}
	return false
}

func (m *mockAgentServer) sendEvent(conn *websocket.Conn, eventType string, payload any) {
	body, err := json.Marshal(map[string]any{"type": eventType, "payload": payload})
	if err != nil {
		m.t.Fatalf("mock marshal: %v", err)
	}
	outer, err := json.Marshal(map[string]any{
		"payload": base64.StdEncoding.EncodeToString(body),
	})
	if err != nil {
		m.t.Fatalf("mock marshal outer: %v", err)
	}
	frame := eventStreamEncode(map[string]string{":message-type": "event"}, outer)
	if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		m.t.Logf("mock write: %v", err)
	}
}

func (m *mockAgentServer) readFrame(conn *websocket.Conn) (string, error) {
	_, data, err := conn.ReadMessage()
	if err != nil {
		return "", err
	}
	var env struct {
		Payload struct {
			Payload string `json:"payload"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return "", err
	}
	inner, err := base64.StdEncoding.DecodeString(env.Payload.Payload)
	if err != nil {
		return "", err
	}
	var msg struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(inner, &msg); err != nil {
		return "", err
	}
	return msg.Type, nil
}

func (m *mockAgentServer) handle(conn *websocket.Conn) {
	defer conn.Close()
	for {
		frameType, err := m.readFrame(conn)
		if err != nil {
			return
		}
		m.record(frameType)
		switch frameType {
		case "session_connect", "federate_status":
			// No reply needed; the client does not wait for one.
		case "get_chat_agents":
			if m.silent {
				continue
			}
			if m.failGet {
				m.sendEvent(conn, "error", map[string]any{"message": "boom"})
				continue
			}
			agents := m.getAgents()
			list := make([]map[string]any, 0, len(agents))
			for _, a := range agents {
				list = append(list, map[string]any{
					"agentId": a.AgentID, "name": a.Name,
					"description": a.Description, "systemPrompt": a.SystemPrompt,
					"isSystem": a.IsSystem,
				})
			}
			m.sendEvent(conn, "chat_agents_updated", map[string]any{"agents": list})
		case "create_agent_draft":
			if m.silent {
				continue
			}
			m.mu.Lock()
			m.created = "agent-new-1"
			m.mu.Unlock()
			m.sendEvent(conn, "agent_draft_created", map[string]any{"agent_id": "agent-new-1"})
		case "update_chat_agent_config", "publish_agent_draft":
			// No confirming event: the client verifies via get_chat_agents.
			if frameType == "publish_agent_draft" {
				m.mu.Lock()
				created := m.created
				m.mu.Unlock()
				if created != "" {
					m.mu.Lock()
					found := false
					for _, a := range m.agents {
						if a.ShortID == created {
							found = true
						}
					}
					if !found {
						m.agents = append(m.agents, ChatAgentInfo{
							AgentID: created, ShortID: created,
							Name: DefaultCodingAgentName,
							Description: DefaultCodingAgentDescription,
						})
					}
					m.mu.Unlock()
				}
			}
		}
	}
}

func startMockAgentServer(t *testing.T, mock *mockAgentServer) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Logf("mock upgrade: %v", err)
			return
		}
		go mock.handle(conn)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// testAgentSetup builds a config, a temp store with one account, a manager,
// and a mock server. It returns the pieces plus the session for the account.
func testAgentSetup(t *testing.T, mock *mockAgentServer) (*config.Config, *accounts.Manager, *Session, int64) {
	t.Helper()
	srv := startMockAgentServer(t, mock)
	wsURL := strings.Replace(srv.URL, "http://", "ws://", 1)

	cfg := config.Default()
	cfg.Proxies = outbound.New(nil, "direct")
	cfg.AutoEnsureCodingAgent = true
	cfg.CustomAgentPrompt = config.DefaultCustomAgentPrompt

	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	acct := &store.Account{
		Email: "test@example.com", Provider: "social",
		WSHost: wsURL, WSPath: "/streaming/quickwork-chat-bidirectional-stream",
		AccessToken: "test-jwt", ActorARN: "arn:aws:iam::1:user/test",
	}
	if err := st.Save(context.Background(), acct); err != nil {
		t.Fatalf("save account: %v", err)
	}
	mgr := accounts.New(st, &cfg)
	sess := SessionFromAccount(acct, &cfg)
	return &cfg, mgr, sess, acct.ID
}

func TestEnsureCodingAgentFoundExisting(t *testing.T) {
	mock := &mockAgentServer{t: t}
	mock.setAgents([]ChatAgentInfo{
		{AgentID: "sys-1", ShortID: "sys-1", Name: "Default", IsSystem: true},
		{AgentID: "arn:aws:quicksight:us-east-1:1:agent/agent-existing", ShortID: "agent-existing", Name: "Coding Assistant"},
	})
	cfg, mgr, sess, accountID := testAgentSetup(t, mock)
	up := NewUpstream(cfg)

	id, err := EnsureCodingAgent(context.Background(), up, sess, accountID, mgr, cfg)
	if err != nil {
		t.Fatalf("EnsureCodingAgent: %v", err)
	}
	if id != "agent-existing" {
		t.Fatalf("agent id = %q, want %q", id, "agent-existing")
	}
	if mock.saw("create_agent_draft") {
		t.Errorf("existing agent must not trigger create_agent_draft")
	}
	// Second call reuses the stored binding without touching the server.
	mock.mu.Lock()
	mock.received = nil
	mock.mu.Unlock()
	id2, err := EnsureCodingAgent(context.Background(), up, sess, accountID, mgr, cfg)
	if err != nil || id2 != "agent-existing" {
		t.Fatalf("second EnsureCodingAgent = %q, %v; want agent-existing, nil", id2, err)
	}
	if len(mock.received) != 0 {
		t.Errorf("second ensure hit the server: %v", mock.received)
	}
}

func TestEnsureCodingAgentCreatesAndPublishes(t *testing.T) {
	mock := &mockAgentServer{t: t}
	mock.setAgents([]ChatAgentInfo{
		{AgentID: "sys-1", ShortID: "sys-1", Name: "Default", IsSystem: true},
	})
	cfg, mgr, sess, accountID := testAgentSetup(t, mock)
	up := NewUpstream(cfg)

	id, err := EnsureCodingAgent(context.Background(), up, sess, accountID, mgr, cfg)
	if err != nil {
		t.Fatalf("EnsureCodingAgent: %v", err)
	}
	if id != "agent-new-1" {
		t.Fatalf("agent id = %q, want %q", id, "agent-new-1")
	}
	for _, want := range []string{"get_chat_agents", "create_agent_draft", "update_chat_agent_config", "publish_agent_draft"} {
		if !mock.saw(want) {
			t.Errorf("expected frame %q to be sent", want)
		}
	}
	binding, err := mgr.AgentBinding(context.Background(), accountID)
	if err != nil {
		t.Fatalf("AgentBinding: %v", err)
	}
	if binding.AgentID != "agent-new-1" || binding.AgentName != DefaultCodingAgentName {
		t.Errorf("binding = %+v, want agent-new-1 / %q", binding, DefaultCodingAgentName)
	}
}

func TestEnsureCodingAgentFailureFallsBack(t *testing.T) {
	mock := &mockAgentServer{t: t, failGet: true}
	cfg, mgr, sess, accountID := testAgentSetup(t, mock)
	up := NewUpstream(cfg)

	// Ensure returns the error; the caller (ResolveChatAgentID) falls back.
	if _, err := EnsureCodingAgent(context.Background(), up, sess, accountID, mgr, cfg); err == nil {
		t.Fatalf("EnsureCodingAgent should fail when the server errors")
	}
	// ResolveChatAgentID must never break the chat: empty id, not custom.
	id, custom := ResolveChatAgentID(context.Background(), up, sess, accountID, mgr, cfg)
	if id != "" || custom {
		t.Errorf("ResolveChatAgentID on failure = (%q, %v), want (\"\", false)", id, custom)
	}
}

func TestEnsureCodingAgentTimeout(t *testing.T) {
	mock := &mockAgentServer{t: t, silent: true}
	cfg, mgr, sess, accountID := testAgentSetup(t, mock)
	up := NewUpstream(cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := EnsureCodingAgent(ctx, up, sess, accountID, mgr, cfg); err == nil {
		t.Fatalf("EnsureCodingAgent should fail on timeout")
	} else if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "deadline") && !strings.Contains(err.Error(), "timeout") {
		t.Logf("timeout error: %v", err)
	}
}

func TestEnsureCodingAgentDisabled(t *testing.T) {
	mock := &mockAgentServer{t: t}
	cfg, mgr, sess, accountID := testAgentSetup(t, mock)
	cfg.AutoEnsureCodingAgent = false
	up := NewUpstream(cfg)

	id, err := EnsureCodingAgent(context.Background(), up, sess, accountID, mgr, cfg)
	if err != nil {
		t.Fatalf("EnsureCodingAgent disabled: %v", err)
	}
	if id != "" {
		t.Errorf("disabled ensure returned id %q, want empty", id)
	}
	if len(mock.received) != 0 {
		t.Errorf("disabled ensure must not touch the server: %v", mock.received)
	}
	id, custom := ResolveChatAgentID(context.Background(), up, sess, accountID, mgr, cfg)
	if id != "" || custom {
		t.Errorf("ResolveChatAgentID disabled = (%q, %v), want (\"\", false)", id, custom)
	}
}

func TestResolveChatAgentIDGlobalOverride(t *testing.T) {
	mock := &mockAgentServer{t: t}
	cfg, mgr, sess, accountID := testAgentSetup(t, mock)
	cfg.ChatAgentID = "arn:aws:quicksight:us-east-1:1:agent/agent-manual"
	up := NewUpstream(cfg)

	id, custom := ResolveChatAgentID(context.Background(), up, sess, accountID, mgr, cfg)
	if id != "agent-manual" || !custom {
		t.Errorf("ResolveChatAgentID override = (%q, %v), want (agent-manual, true)", id, custom)
	}
	if len(mock.received) != 0 {
		t.Errorf("global override must not touch the server: %v", mock.received)
	}
}

func toolBridgeTestRequest() *ChatRequest {
	return &ChatRequest{
		Tools: []Tool{{
			Type: "function",
			Function: ToolFunction{
				Name:        "read_file",
				Description: "Read a file",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
		}},
	}
}

// The minimal bridge (spec 001, custom agent active) must carry the tool
// schemas and the marker format, but none of the verbose anti-refusal
// rules, and must be much shorter than the verbose bridge.
func TestMinimalToolBridgePrompt(t *testing.T) {
	req := toolBridgeTestRequest()
	verbose := buildToolBridgePrompt(req, "auto", "", true)
	minimal := buildMinimalToolBridgePrompt(req)
	if verbose == "" || minimal == "" {
		t.Fatalf("both bridges must be non-empty with tools")
	}
	for _, fragment := range []string{
		"Rules:", "Built-in platform tools", "Do not wrap the marker",
		"After the caller returns", "Never invent, rename",
	} {
		if strings.Contains(minimal, fragment) {
			t.Errorf("minimal bridge must not contain %q", fragment)
		}
	}
	if !strings.Contains(minimal, "read_file") {
		t.Errorf("minimal bridge must carry the tool schema")
	}
	if !strings.Contains(minimal, "<client_tool_call>") {
		t.Errorf("minimal bridge must carry the marker format")
	}
	if len(minimal) >= len(verbose) {
		t.Errorf("minimal bridge (%d bytes) must be shorter than verbose (%d bytes)", len(minimal), len(verbose))
	}
	if got := buildMinimalToolBridgePrompt(&ChatRequest{}); got != "" {
		t.Errorf("minimal bridge without tools = %q, want empty", got)
	}
}

// The default (verbose) bridge must be unchanged when no custom agent is
// active.
func TestVerboseToolBridgePromptUnchanged(t *testing.T) {
	verbose := buildToolBridgePrompt(toolBridgeTestRequest(), "auto", "", true)
	if !strings.Contains(verbose, "<caller_tool_interface>") || !strings.Contains(verbose, "Rules:") {
		t.Errorf("verbose bridge lost its content: %q", verbose)
	}
}
