// Custom-agent auto-ensure (spec 001).
//
// The default QuickWork agent injects roughly 60K tokens of its own prompt
// and the "AWS Quick" identity, and caller text cannot remove it. The fix is
// a custom agent per account, bound as chat_agent_id: the upstream session
// then runs under the custom agent's prompt and tool policy instead.
//
// The list/create/publish protocol below is ported from
// kuk-888/aws-quick2api (MIT), which guarantees one minimal
// "Coding Assistant" agent per account over the native WebSocket protocol:
//   get_chat_agents            -> chat_agents_updated (payload.agents[])
//   create_agent_draft         -> agent_draft_created (payload.agent_id)
//   update_chat_agent_config   (agent_id, target "draft", name, description,
//                               instructions, skill_ids, capabilities)
//   publish_agent_draft        (agent_id)
//
// The ensure is lazy and fail-safe: it runs on an account's first call,
// persists the agent ID in account_agents, and any failure falls back to
// the default agent without breaking the chat.
package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"quickwork-openai/internal/accounts"
	"quickwork-openai/internal/config"
	"quickwork-openai/internal/store"
)

// DefaultCodingAgentName is the name of the custom agent the auto-ensure
// creates (and looks for) on each account.
const DefaultCodingAgentName = "Coding Assistant"

// LegacyCodingAgentNames are older names the auto-ensure also accepts when
// looking for an existing custom agent, so it never creates a duplicate.
var LegacyCodingAgentNames = []string{
	"Coding Assistant",
	"Quick2API Bridge",
	"Quick2API Coding Bridge",
}

// DefaultCodingAgentDescription is the description of the custom agent the
// auto-ensure creates.
const DefaultCodingAgentDescription = "General software engineering and coding assistant."

// ensureTimeout bounds one auto-ensure attempt (list or create+publish).
const ensureTimeout = 15 * time.Second

// NormalizeChatAgentShortID reduces an agent identifier to its canonical
// short ID. The upstream may return a full ARN
// (arn:aws:quicksight:...:agent/<id>) or the short ID itself.
func NormalizeChatAgentShortID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if i := strings.LastIndex(trimmed, "/"); i >= 0 && i+1 < len(trimmed) {
		return trimmed[i+1:]
	}
	return trimmed
}

// ChatAgentInfo is one chat agent listed by the upstream (default SYSTEM
// agents plus the account's custom agents).
type ChatAgentInfo struct {
	AgentID      string
	ShortID      string
	Name         string
	Description  string
	SystemPrompt string
	IsSystem     bool
}

// agentEvent is one decoded control-plane JSON envelope.
type agentEvent struct {
	Type    string
	Payload json.RawMessage
}

// encodeAgentFrame marshals one control message {"type": ..., "payload": ...}.
func encodeAgentFrame(frameType string, payload map[string]any) ([]byte, error) {
	return json.Marshal(map[string]any{"type": frameType, "payload": payload})
}

// parseAgentEvent decodes one control-plane JSON envelope.
func parseAgentEvent(data []byte) (agentEvent, error) {
	var env struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return agentEvent{}, fmt.Errorf("decode agent event: %w", err)
	}
	if strings.TrimSpace(env.Type) == "" {
		return agentEvent{}, fmt.Errorf("agent event has no type")
	}
	return agentEvent{Type: env.Type, Payload: env.Payload}, nil
}

// agentConn is a short-lived control-plane WebSocket used only for agent
// management (list/create/publish). It speaks the same event-stream/CBOR
// (gateway) or AIDP envelopes as Upstream.Chat, on a separate connection so
// a chat turn is never disturbed.
type agentConn struct {
	conn    *websocket.Conn
	gateway bool
	writeMu sync.Mutex
	pending []agentEvent
}

func dialAgentConn(ctx context.Context, u *Upstream, sess *Session) (*agentConn, error) {
	wsURL, headers, gateway, err := u.dialInfo(sess)
	if err != nil {
		return nil, err
	}
	dialer, err := u.cfg.Proxies.Dialer(ctx, sess.ProxyID)
	if err != nil {
		return nil, err
	}
	dialer.HandshakeTimeout = 20 * time.Second
	conn, resp, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		return nil, &UpstreamError{StatusCode: status, Err: fmt.Errorf("agent WebSocket dial failed: %w", err)}
	}
	c := &agentConn{conn: conn, gateway: gateway}
	// Unblock reads when the caller gives up.
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()
	// Handshake, same shapes as Upstream.Chat.
	if gateway {
		_ = c.send(map[string]any{"type": "session_connect", "session_id": sess.OutpostID})
	} else {
		_ = c.send(map[string]any{
			"type": "session_connect",
			"payload": map[string]any{
				"actor_id":               sess.ActorARN,
				"surfaceType":            sess.Surface,
				"outpostId":              sess.OutpostID,
				"appVersion":             u.cfg.AppVersion,
				"external_agent_sign_in": 1,
				"recents_promotion":      1,
			},
		})
	}
	_ = c.send(map[string]any{"type": "federate_status", "payload": map[string]any{}})
	return c, nil
}

func (c *agentConn) send(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var frame []byte
	if c.gateway {
		frame = gatewayEncode(string(body))
		if frame == nil {
			return fmt.Errorf("encode gateway frame")
		}
	} else {
		frame = aidpEncode(string(body))
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.conn.WriteMessage(websocket.BinaryMessage, frame)
}

func (c *agentConn) close() error {
	return c.conn.Close()
}

// nextEvent returns the next decoded control-plane event, draining frames
// already buffered from an earlier read first.
func (c *agentConn) nextEvent(ctx context.Context) (agentEvent, error) {
	if len(c.pending) > 0 {
		ev := c.pending[0]
		c.pending = c.pending[1:]
		return ev, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return agentEvent{}, err
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		msgType, data, err := c.conn.ReadMessage()
		if err != nil {
			return agentEvent{}, err
		}
		var frames []string
		if msgType == websocket.TextMessage {
			frames = []string{string(data)}
		} else if c.gateway {
			frames, err = gatewayDecode(data)
		} else {
			frames, err = aidpDecode(data)
		}
		if err != nil && len(frames) == 0 {
			return agentEvent{}, err
		}
		for _, f := range frames {
			ev, perr := parseAgentEvent([]byte(f))
			if perr != nil {
				continue
			}
			c.pending = append(c.pending, ev)
		}
		if len(c.pending) > 0 {
			ev := c.pending[0]
			c.pending = c.pending[1:]
			return ev, nil
		}
	}
}

// waitFor reads events until one of the wanted types arrives, an upstream
// error event arrives, or ctx ends. Other event types are ignored.
func (c *agentConn) waitFor(ctx context.Context, wanted ...string) (agentEvent, error) {
	want := make(map[string]bool, len(wanted))
	for _, t := range wanted {
		want[t] = true
	}
	for {
		ev, err := c.nextEvent(ctx)
		if err != nil {
			return agentEvent{}, err
		}
		if want[ev.Type] {
			return ev, nil
		}
		switch ev.Type {
		case "error", "session_error", "stream_error", "turn_failed":
			return agentEvent{}, fmt.Errorf("upstream %s while waiting for %v", ev.Type, wanted)
		}
	}
}

// parseChatAgents decodes a chat_agents_updated payload into ChatAgentInfo
// values. The upstream may use camelCase (agentId) or snake_case
// (agent_id) field names; both are accepted.
func parseChatAgents(payload json.RawMessage) ([]ChatAgentInfo, error) {
	var p struct {
		Agents []struct {
			AgentID      string `json:"agentId"`
			AgentIDSnake string `json:"agent_id"`
			Name         string `json:"name"`
			Description  string `json:"description"`
			SystemPrompt string `json:"systemPrompt"`
			SystemPromptSnake string `json:"system_prompt"`
			IsSystem     bool   `json:"isSystem"`
			IsSystemSnake bool  `json:"is_system"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, fmt.Errorf("decode chat_agents_updated: %w", err)
	}
	out := make([]ChatAgentInfo, 0, len(p.Agents))
	for _, a := range p.Agents {
		id := strings.TrimSpace(a.AgentID)
		if id == "" {
			id = strings.TrimSpace(a.AgentIDSnake)
		}
		if id == "" {
			continue
		}
		prompt := a.SystemPrompt
		if prompt == "" {
			prompt = a.SystemPromptSnake
		}
		out = append(out, ChatAgentInfo{
			AgentID:      id,
			ShortID:      NormalizeChatAgentShortID(id),
			Name:         strings.TrimSpace(a.Name),
			Description:  strings.TrimSpace(a.Description),
			SystemPrompt: prompt,
			IsSystem:     a.IsSystem || a.IsSystemSnake,
		})
	}
	return out, nil
}

// ListChatAgents returns every chat agent on the account (default SYSTEM
// agents plus custom agents) via the native get_chat_agents frame.
func ListChatAgents(ctx context.Context, u *Upstream, sess *Session) ([]ChatAgentInfo, error) {
	conn, err := dialAgentConn(ctx, u, sess)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	if err := conn.send(map[string]any{"type": agentFrameGetChatAgents, "payload": map[string]any{}}); err != nil {
		return nil, fmt.Errorf("send get_chat_agents: %w", err)
	}
	ev, err := conn.waitFor(ctx, agentEventChatAgentsUpdated)
	if err != nil {
		return nil, err
	}
	return parseChatAgents(ev.Payload)
}

// CreateAndPublishCodingAgent creates a minimal custom agent on the account
// and publishes it, via create_agent_draft -> update_chat_agent_config ->
// publish_agent_draft. It verifies the publish by listing the agents again.
func CreateAndPublishCodingAgent(ctx context.Context, u *Upstream, sess *Session, name, description, instructions string) (ChatAgentInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = DefaultCodingAgentName
	}
	description = strings.TrimSpace(description)
	if description == "" {
		description = DefaultCodingAgentDescription
	}
	instructions = strings.TrimSpace(instructions)
	if instructions == "" {
		instructions = config.DefaultCustomAgentPrompt
	}
	conn, err := dialAgentConn(ctx, u, sess)
	if err != nil {
		return ChatAgentInfo{}, err
	}
	defer conn.close()

	if err := conn.send(map[string]any{"type": agentFrameCreateAgentDraft, "payload": map[string]any{"new_agent": true}}); err != nil {
		return ChatAgentInfo{}, fmt.Errorf("send create_agent_draft: %w", err)
	}
	ev, err := conn.waitFor(ctx, agentEventAgentDraftCreated)
	if err != nil {
		return ChatAgentInfo{}, err
	}
	var created struct {
		AgentID string `json:"agent_id"`
	}
	if err := json.Unmarshal(ev.Payload, &created); err != nil {
		return ChatAgentInfo{}, fmt.Errorf("decode agent_draft_created: %w", err)
	}
	draftID := NormalizeChatAgentShortID(created.AgentID)
	if draftID == "" {
		return ChatAgentInfo{}, fmt.Errorf("upstream returned an empty draft agent_id")
	}

	if err := conn.send(map[string]any{
		"type": agentFrameUpdateChatAgentConfig,
		"payload": map[string]any{
			"agent_id":     draftID,
			"target":       "draft",
			"name":         name,
			"description":  description,
			"instructions": instructions,
			"skill_ids":    []any{},
			"capabilities": []any{},
		},
	}); err != nil {
		return ChatAgentInfo{}, fmt.Errorf("send update_chat_agent_config: %w", err)
	}

	if err := conn.send(map[string]any{"type": agentFramePublishAgentDraft, "payload": map[string]any{"agent_id": draftID}}); err != nil {
		return ChatAgentInfo{}, fmt.Errorf("send publish_agent_draft: %w", err)
	}

	// Verify the publish by listing the agents again; the new agent must
	// be present as a custom (non-system) agent. The publish itself may
	// not produce a confirming event, so the list is the proof.
	if err := conn.send(map[string]any{"type": agentFrameGetChatAgents, "payload": map[string]any{}}); err != nil {
		return ChatAgentInfo{}, fmt.Errorf("send get_chat_agents after publish: %w", err)
	}
	ev, err = conn.waitFor(ctx, agentEventChatAgentsUpdated)
	if err != nil {
		return ChatAgentInfo{}, err
	}
	agents, err := parseChatAgents(ev.Payload)
	if err != nil {
		return ChatAgentInfo{}, err
	}
	for _, a := range agents {
		if a.ShortID == draftID && !a.IsSystem {
			return a, nil
		}
	}
	return ChatAgentInfo{}, fmt.Errorf("published agent %s not found in chat_agents_updated", draftID)
}

// UpdateChatAgent rewrites the instructions (and name/description) of an
// existing custom agent and republishes it, without restarting the proxy.
// It updates the agent's draft and publishes it, the same shapes as the
// create flow. It does not touch the stored binding.
func UpdateChatAgent(ctx context.Context, u *Upstream, sess *Session, agentID, name, description, instructions string) error {
	agentID = NormalizeChatAgentShortID(agentID)
	if agentID == "" {
		return fmt.Errorf("agent id is empty")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = DefaultCodingAgentName
	}
	instructions = strings.TrimSpace(instructions)
	if instructions == "" {
		instructions = config.DefaultCustomAgentPrompt
	}
	conn, err := dialAgentConn(ctx, u, sess)
	if err != nil {
		return err
	}
	defer conn.close()
	if err := conn.send(map[string]any{
		"type": agentFrameUpdateChatAgentConfig,
		"payload": map[string]any{
			"agent_id":     agentID,
			"target":       "draft",
			"name":         name,
			"description":  strings.TrimSpace(description),
			"instructions": instructions,
			"skill_ids":    []any{},
			"capabilities": []any{},
		},
	}); err != nil {
		return fmt.Errorf("send update_chat_agent_config: %w", err)
	}
	if err := conn.send(map[string]any{"type": agentFramePublishAgentDraft, "payload": map[string]any{"agent_id": agentID}}); err != nil {
		return fmt.Errorf("send publish_agent_draft: %w", err)
	}
	return nil
}

// findCodingAgent returns the existing custom "Coding Assistant" agent
// (or a legacy name) from a list, or nil when there is none.
func findCodingAgent(agents []ChatAgentInfo) *ChatAgentInfo {
	for _, want := range LegacyCodingAgentNames {
		for i := range agents {
			if agents[i].IsSystem {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(agents[i].Name), want) && agents[i].ShortID != "" {
				return &agents[i]
			}
		}
	}
	return nil
}

// EnsureCodingAgent guarantees the account has a custom "Coding Assistant"
// agent and returns its short ID. It reuses the stored binding when one
// exists, reuses an existing custom agent found on the tenant, or creates
// and publishes one with the configured template. It returns "" with a nil
// error when the auto-ensure is disabled. Any failure returns an error;
// the caller must fall back to the default agent and keep the chat working.
func EnsureCodingAgent(ctx context.Context, u *Upstream, sess *Session, accountID int64, mgr *accounts.Manager, cfg *config.Config) (string, error) {
	if cfg == nil || !cfg.AutoEnsureCodingAgent {
		return "", nil
	}
	if mgr == nil {
		return "", fmt.Errorf("accounts manager is nil")
	}
	if binding, err := mgr.AgentBinding(ctx, accountID); err == nil && strings.TrimSpace(binding.AgentID) != "" {
		return NormalizeChatAgentShortID(binding.AgentID), nil
	} else if err != nil && !isNotFound(err) {
		return "", fmt.Errorf("read agent binding: %w", err)
	}

	ensureCtx, cancel := context.WithTimeout(ctx, ensureTimeout)
	defer cancel()

	agents, err := ListChatAgents(ensureCtx, u, sess)
	if err != nil {
		return "", fmt.Errorf("list chat agents: %w", err)
	}
	if found := findCodingAgent(agents); found != nil {
		if err := mgr.SetAgentBinding(ensureCtx, store.AgentBinding{
			AccountID: accountID,
			AgentID:   found.ShortID,
			AgentName: found.Name,
		}); err != nil {
			return "", fmt.Errorf("save agent binding: %w", err)
		}
		log.Printf("custom agent bound account=%d agent=%s name=%q (existing)", accountID, found.ShortID, found.Name)
		return found.ShortID, nil
	}

	created, err := CreateAndPublishCodingAgent(ensureCtx, u, sess,
		DefaultCodingAgentName, DefaultCodingAgentDescription, cfg.CustomAgentPrompt)
	if err != nil {
		return "", fmt.Errorf("create custom agent: %w", err)
	}
	if err := mgr.SetAgentBinding(ensureCtx, store.AgentBinding{
		AccountID: accountID,
		AgentID:   created.ShortID,
		AgentName: created.Name,
	}); err != nil {
		return "", fmt.Errorf("save agent binding: %w", err)
	}
	log.Printf("custom agent bound account=%d agent=%s name=%q (created)", accountID, created.ShortID, created.Name)
	return created.ShortID, nil
}

// isNotFound reports whether err is a "no rows" lookup miss.
func isNotFound(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// ResolveChatAgentID returns the chat_agent_id to use for one account's
// turn, and whether it is a custom agent. The global config override wins;
// otherwise the per-account auto-ensure runs. Any ensure failure logs and
// falls back to the default agent (empty ID, custom=false), so the chat
// is never broken by the auto-ensure.
func ResolveChatAgentID(ctx context.Context, u *Upstream, sess *Session, accountID int64, mgr *accounts.Manager, cfg *config.Config) (string, bool) {
	if cfg != nil {
		if id := NormalizeChatAgentShortID(cfg.ChatAgentID); id != "" {
			return id, true
		}
	}
	if cfg == nil || !cfg.AutoEnsureCodingAgent {
		return "", false
	}
	agentID, err := EnsureCodingAgent(ctx, u, sess, accountID, mgr, cfg)
	if err != nil {
		log.Printf("custom agent ensure failed account=%d: %v (using default agent)", accountID, err)
		return "", false
	}
	if agentID == "" {
		return "", false
	}
	return agentID, true
}
