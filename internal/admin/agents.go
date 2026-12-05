package admin

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"quickwork-openai/internal/proxy"
	"quickwork-openai/internal/store"
)

// Custom-agent management (spec 001). These endpoints let the operator see
// which custom agents exist on an account's tenant, bind one, restore the
// default agent, run the auto-ensure, and edit + hot-publish an agent's
// prompt without restarting the proxy. All upstream calls go through the
// same native WebSocket agent frames as the auto-ensure.

type agentView struct {
	AgentID      string `json:"agent_id"`
	ShortID      string `json:"short_id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	IsSystem     bool   `json:"is_system"`
	Bound        bool   `json:"bound"`
}

// agentSession builds the upstream session and client for one account's
// agent calls. It returns nil when the account cannot open a session.
func (s *Server) agentSession(ctx context.Context, accountID int64) (*store.Account, *proxy.Session, *proxy.Upstream, error) {
	acct, err := s.store.Get(ctx, accountID)
	if err != nil {
		return nil, nil, nil, err
	}
	sess := proxy.SessionFromAccount(acct, s.cfg)
	return acct, sess, proxy.NewUpstream(s.cfg), nil
}

func (s *Server) handleAgentsList(w http.ResponseWriter, r *http.Request) {
	accountID, ok := s.accountID(w, r)
	if !ok {
		return
	}
	_, sess, up, err := s.agentSession(r.Context(), accountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "database_error", "Could not read account")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	agents, err := proxy.ListChatAgents(ctx, up, sess)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", "Could not list custom agents: "+err.Error())
		return
	}
	boundID := ""
	boundName := ""
	if b, err := s.store.AgentBinding(ctx, accountID); err == nil {
		boundID = b.AgentID
		boundName = b.AgentName
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "database_error", "Could not read agent binding")
		return
	}
	views := make([]agentView, 0, len(agents))
	for _, a := range agents {
		views = append(views, agentView{
			AgentID: a.AgentID, ShortID: a.ShortID, Name: a.Name,
			Description: a.Description, IsSystem: a.IsSystem,
			Bound: a.ShortID != "" && a.ShortID == boundID,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agents": views, "bound_agent_id": boundID, "bound_agent_name": boundName,
		"auto_ensure": s.cfg.AutoEnsureCodingAgent, "global_chat_agent_id": s.cfg.ChatAgentID,
	})
}

func (s *Server) handleAgentsEnsure(w http.ResponseWriter, r *http.Request) {
	accountID, ok := s.accountID(w, r)
	if !ok {
		return
	}
	_, sess, up, err := s.agentSession(r.Context(), accountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "database_error", "Could not read account")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	agentID, err := proxy.EnsureCodingAgent(ctx, up, sess, accountID, s.accounts, s.cfg)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", "Could not ensure custom agent: "+err.Error())
		return
	}
	if agentID == "" {
		writeJSON(w, http.StatusOK, map[string]any{"agent_id": "", "agent_name": "", "bound": false, "note": "auto-ensure is disabled"})
		return
	}
	binding, _ := s.store.AgentBinding(ctx, accountID)
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_id": agentID, "agent_name": binding.AgentName, "bound": true,
	})
}

func (s *Server) handleAgentsBind(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AgentID string `json:"agent_id"`
	}
	if !decodeJSON(w, r, &input, 4096) {
		return
	}
	agentID := proxy.NormalizeChatAgentShortID(input.AgentID)
	if agentID == "" {
		writeError(w, http.StatusBadRequest, "invalid_agent_id", "agent_id must be specified")
		return
	}
	accountID, ok := s.accountID(w, r)
	if !ok {
		return
	}
	_, sess, up, err := s.agentSession(r.Context(), accountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "database_error", "Could not read account")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	// Only bind agents that exist on the tenant.
	agents, err := proxy.ListChatAgents(ctx, up, sess)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", "Could not list custom agents: "+err.Error())
		return
	}
	var found *proxy.ChatAgentInfo
	for i := range agents {
		if agents[i].ShortID == agentID {
			found = &agents[i]
			break
		}
	}
	if found == nil {
		writeError(w, http.StatusNotFound, "agent_not_found", "No agent with that ID exists on this account")
		return
	}
	if err := s.store.SetAgentBinding(ctx, store.AgentBinding{
		AccountID: accountID, AgentID: found.ShortID, AgentName: found.Name,
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "database_error", "Could not save agent binding")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_id": found.ShortID, "agent_name": found.Name, "bound": true,
	})
}

func (s *Server) handleAgentsUnbind(w http.ResponseWriter, r *http.Request) {
	accountID, ok := s.accountID(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteAgentBinding(r.Context(), accountID); err != nil {
		writeError(w, http.StatusInternalServerError, "database_error", "Could not clear agent binding")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent_id": "", "agent_name": "", "bound": false})
}

func (s *Server) handleAgentUpdate(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name         *string `json:"name"`
		Description  *string `json:"description"`
		Instructions *string `json:"instructions"`
	}
	if !decodeJSON(w, r, &input, 16<<10) {
		return
	}
	agentID := proxy.NormalizeChatAgentShortID(r.PathValue("agent_id"))
	if agentID == "" {
		writeError(w, http.StatusBadRequest, "invalid_agent_id", "agent_id must be specified")
		return
	}
	if input.Name == nil && input.Description == nil && input.Instructions == nil {
		writeError(w, http.StatusBadRequest, "invalid_agent_update", "name, description or instructions must be specified")
		return
	}
	accountID, ok := s.accountID(w, r)
	if !ok {
		return
	}
	_, sess, up, err := s.agentSession(r.Context(), accountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "database_error", "Could not read account")
		return
	}
	// Fill unspecified fields from the live agent so the update does not
	// blank them.
	name, description, instructions := "", "", ""
	if input.Name != nil {
		name = strings.TrimSpace(*input.Name)
	}
	if input.Description != nil {
		description = strings.TrimSpace(*input.Description)
	}
	if input.Instructions != nil {
		instructions = strings.TrimSpace(*input.Instructions)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	agents, err := proxy.ListChatAgents(ctx, up, sess)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", "Could not list custom agents: "+err.Error())
		return
	}
	var current *proxy.ChatAgentInfo
	for i := range agents {
		if agents[i].ShortID == agentID {
			current = &agents[i]
			break
		}
	}
	if current == nil {
		writeError(w, http.StatusNotFound, "agent_not_found", "No agent with that ID exists on this account")
		return
	}
	if input.Name == nil {
		name = current.Name
	}
	if input.Description == nil {
		description = current.Description
	}
	if input.Instructions == nil {
		instructions = current.SystemPrompt
	}
	if err := proxy.UpdateChatAgent(ctx, up, sess, agentID, name, description, instructions); err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", "Could not update custom agent: "+err.Error())
		return
	}
	// Keep the stored binding's name in sync when this agent is bound.
	if b, err := s.store.AgentBinding(ctx, accountID); err == nil && b.AgentID == agentID && name != "" {
		_ = s.store.SetAgentBinding(ctx, store.AgentBinding{
			AccountID: accountID, AgentID: agentID, AgentName: name,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent_id": agentID, "agent_name": name, "updated": true})
}
