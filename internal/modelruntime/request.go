package modelruntime

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	chatpkg "github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/tools"
)

func (r *Runtime) ClientForChat(chat domain.Chat) (*provider.Client, error) {
	model, err := r.settings.Model(chat)
	if err != nil {
		return nil, err
	}
	return provider.New(model.SourceProviderID, model.Provider, r.debug, r.health)
}

func (r *Runtime) ProviderStreamingEnabled(chat domain.Chat) bool {
	return r.providerConfigForChat(chat).Stream
}

func (r *Runtime) ChatRequest(session domain.Session, chat domain.Chat, messages []provider.Message, stream bool) provider.ChatRequest {
	var modelID string
	var providerCfg config.Provider
	var modelCfg config.ModelConfig
	if model, err := r.settings.Model(chat); err == nil {
		modelID = model.SourceModelID
		providerCfg = model.Provider
		modelCfg = model.Model
	} else {
		providerID, fallbackModelID, _ := resolvedChatModel(r.cfg, chat)
		_, modelID = r.cfg.ResolveModel(providerID, fallbackModelID)
		providerCfg = r.providerConfigForChat(chat)
		modelCfg = r.modelConfigForChat(chat)
	}
	extraBody := provider.RequestExtraBody(providerCfg, modelCfg, r.modelOverlays)
	extraBody = provider.WithLlamaPromptCache(extraBody, providerCfg)
	req := provider.ChatRequest{
		SessionID:          session.ID,
		ChatID:             chat.ID,
		Model:              modelID,
		Messages:           messages,
		Stream:             stream,
		ExtraBody:          extraBody,
		ToolArgumentLimits: tools.ArgumentByteLimits(),
	}
	if len(messages) > 0 && (chat.ID != "" || chat.WorkflowRole != "") {
		if r.tools != nil {
			req.Tools = r.tools.Definitions(session, chat)
		}
		if len(req.Tools) > 0 {
			req.ToolChoice = "auto"
		}
	}
	return req
}

func (r *Runtime) ParseProviderToolCallsForTranscript(raw []provider.ToolCall, sessionID id.ID) chatpkg.ToolCallParseResult {
	var out chatpkg.ToolCallParseResult
	var parseErr error
	for _, item := range raw {
		call, err := r.parseProviderToolCall(item)
		if err != nil {
			if parseErr == nil {
				parseErr = err
			}
			r.RecordLifecycle(sessionID, "provider_tool_call_parse_error", err.Error(), map[string]string{
				"tool_call_id": strings.TrimSpace(item.ID),
				"tool_type":    strings.TrimSpace(item.Type),
			})
			if failed, ok := r.failedProviderToolCall(item, err); ok {
				out.ToolCalls = append(out.ToolCalls, failed)
			}
			continue
		}
		meta := map[string]string{"tool": call.Tool.String(), "tool_call_id": call.ToolCallID, "tool_identity": call.Identity()}
		if action := strings.TrimSpace(call.Args["action"]); action != "" {
			meta["action"] = action
		}
		r.RecordLifecycle(sessionID, "tool_call_parsed", call.ContextString(), meta)
		out.Requests = append(out.Requests, call)
		out.ToolCalls = append(out.ToolCalls, toolCallRecord(call))
	}
	out.Err = parseErr
	return out
}

func (r *Runtime) FailedStreamedProviderToolCall(callErr provider.ToolCallError) domain.ToolCall {
	call := callErr.ToolCall
	kind := domain.ToolKind(strings.TrimSpace(call.Function.Name))
	now := time.Now().UTC()
	toolCallID := strings.TrimSpace(call.ID)
	if toolCallID == "" {
		toolCallID = "stream_argument_limit_" + strconv.FormatInt(now.UnixNano(), 10)
	}
	return domain.ToolCall{
		ToolCallID:  domain.ToolCallID(toolCallID),
		Tool:        kind,
		Status:      domain.ToolStatusErrored,
		Error:       &domain.ToolError{Message: callErr.Message},
		CompletedAt: now,
	}
}

func (r *Runtime) RecordLifecycle(sessionID id.ID, kind, text string, meta map[string]string) {
	if r == nil || r.debug == nil {
		return
	}
	r.debug.RecordLifecycle(sessionID, kind, text, meta)
}

func (r *Runtime) providerConfigForChat(chat domain.Chat) config.Provider {
	if model, err := r.settings.Model(chat); err == nil {
		if observed, ok := r.providerConfig(id.ID(model.SourceProviderID)); ok &&
			config.PromptProgressObservationTarget(observed) == config.PromptProgressObservationTarget(model.Provider) {
			return observed
		}
		return model.Provider
	}
	providerID, modelID, _ := resolvedChatModel(r.cfg, chat)
	providerID, _ = r.cfg.ResolveModel(providerID, modelID)
	cfg, _ := r.providerConfig(id.ID(providerID))
	return cfg
}

func (r *Runtime) modelConfigForChat(chat domain.Chat) config.ModelConfig {
	if model, err := r.settings.Model(chat); err == nil {
		return model.Model
	}
	providerID, modelID, _ := resolvedChatModel(r.cfg, chat)
	return modelConfigForRequest(r.cfg, providerID, modelID)
}

func chatModel(chat domain.Chat) (string, string, error) {
	providerID := strings.TrimSpace(chat.ProviderID)
	modelID := strings.TrimSpace(chat.ModelID)
	if providerID == "" {
		return "", "", fmt.Errorf("chat %s has no provider", chat.ID)
	}
	if modelID == "" {
		return "", "", fmt.Errorf("chat %s has no model", chat.ID)
	}
	return providerID, modelID, nil
}

func resolvedChatModel(cfg config.Config, chat domain.Chat) (string, string, error) {
	if chat.UsesDefaultModel() {
		chat.ProviderID = strings.TrimSpace(cfg.Defaults.ProviderID)
		chat.ModelID = strings.TrimSpace(cfg.Defaults.ModelID)
	}
	return chatModel(chat)
}

func modelConfigForRequest(cfg config.Config, providerID, modelID string) config.ModelConfig {
	model := cfg.ModelRequestOptions(providerID, modelID)
	if strings.TrimSpace(model.ProviderID) == "" {
		model.ProviderID = strings.TrimSpace(providerID)
	}
	if strings.TrimSpace(model.ModelID) == "" {
		model.ModelID = strings.TrimSpace(modelID)
	}
	return model
}

func (r *Runtime) parseProviderToolCall(item provider.ToolCall) (tools.Request, error) {
	name := strings.TrimSpace(item.Function.Name)
	ok := false
	serverID, toolName := "", ""
	if r.mcp != nil {
		localDefs := tools.Definitions(tools.Runtime{})
		if r.tools != nil {
			localDefs = tools.Definitions(r.tools.Runtime(domain.Session{}, domain.Chat{}))
		}
		if name == tools.ToolCallName {
			return r.parseDeferredToolCall(item, localDefs)
		}
		serverID, toolName, ok = r.mcp.ResolveToolName(name, localDefs)
	}
	if !ok {
		return tools.ParseProviderCall(item)
	}
	rawArgs := strings.TrimSpace(item.Function.Arguments)
	if rawArgs == "" {
		rawArgs = "{}"
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &parsed); err != nil {
		return tools.Request{}, fmt.Errorf("decode mcp tool arguments for %s: %w", name, err)
	}
	return mcpRequest(strings.TrimSpace(item.ID), name, map[string]string{
		"server":        serverID,
		"tool":          toolName,
		"arguments_raw": rawArgs,
	})
}

// parseDeferredToolCall turns a tool_call bridge call into the MCP call it
// names, so permissions, approvals, results and history treat it as that call.
func (r *Runtime) parseDeferredToolCall(item provider.ToolCall, localDefs []provider.ToolDefinition) (tools.Request, error) {
	callID := strings.TrimSpace(item.ID)
	var bridge struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	raw := strings.TrimSpace(item.Function.Arguments)
	if raw == "" {
		raw = "{}"
	}
	decodeErr := json.Unmarshal([]byte(raw), &bridge)
	target := strings.TrimSpace(bridge.Name)
	arguments := bridgeArguments(bridge.Arguments)
	args := map[string]string{"tool": target, "arguments_raw": arguments, "via": tools.ToolCallVia}
	failed := func(err error) (tools.Request, error) {
		return tools.Request{}, tools.ProviderCallError{Request: tools.Request{Tool: domain.ToolKindMCP, ToolCallID: callID, Args: args}, Err: err}
	}
	if decodeErr != nil {
		return failed(fmt.Errorf("%s arguments must be a JSON object with name and arguments: %w", tools.ToolCallName, decodeErr))
	}
	if target == "" {
		return failed(fmt.Errorf("%s needs the name of a deferred tool", tools.ToolCallName))
	}
	if !json.Valid([]byte(arguments)) || !strings.HasPrefix(arguments, "{") {
		return failed(fmt.Errorf("arguments for %s must be a JSON object", target))
	}
	serverID, toolName, ok := r.mcp.ResolveToolName(target, localDefs)
	if !ok {
		if _, builtin := tools.Lookup(tools.ID(target)); builtin {
			return failed(fmt.Errorf("%s is not a deferred tool; call it directly", target))
		}
		return failed(fmt.Errorf("no deferred tool is named %s; find it with %s", target, tools.ToolSearch))
	}
	args["server"], args["tool"] = serverID, toolName
	return mcpRequest(callID, target, args)
}

// bridgeArguments returns tool_call's arguments as a JSON object text. Some
// models send the object as a JSON string, so a string is unwrapped.
func bridgeArguments(raw json.RawMessage) string {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return "{}"
	}
	var inner string
	if json.Unmarshal(raw, &inner) == nil {
		inner = strings.TrimSpace(inner)
		if inner == "" {
			return "{}"
		}
		return inner
	}
	return text
}

func mcpRequest(callID, name string, args map[string]string) (tools.Request, error) {
	req := tools.Request{Tool: domain.ToolKindMCP, ToolCallID: callID, Args: args}
	if req.ToolCallID == "" {
		return tools.Request{}, fmt.Errorf("provider MCP tool call for %s missing id", name)
	}
	normalized, err := tools.Normalize(req)
	if err != nil {
		return tools.Request{}, tools.ProviderCallError{Request: req, Err: err}
	}
	return normalized, nil
}

func (r *Runtime) failedProviderToolCall(item provider.ToolCall, parseErr error) (domain.ToolCall, bool) {
	var callErr tools.ProviderCallError
	if !errors.As(parseErr, &callErr) {
		return domain.ToolCall{}, false
	}
	req := callErr.Request
	if req.Tool == "" || strings.TrimSpace(req.ToolCallID) == "" {
		return domain.ToolCall{}, false
	}
	now := time.Now().UTC()
	return domain.ToolCall{
		ToolCallID:  domain.ToolCallID(req.ToolCallID),
		Tool:        req.Tool,
		Args:        req.Args,
		Status:      domain.ToolStatusErrored,
		Error:       &domain.ToolError{Message: "Invalid tool call: " + parseErr.Error()},
		CompletedAt: now,
	}, true
}

func toolCallRecord(call tools.Request) domain.ToolCall {
	return domain.ToolCall{
		ToolCallID: domain.ToolCallID(call.ToolCallID),
		Tool:       call.Tool,
		Args:       call.Args,
		Status:     domain.ToolStatusPending,
	}
}
