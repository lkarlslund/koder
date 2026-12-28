package modelruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	chatpkg "github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/modeloverlay"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/retrywait"
	"github.com/lkarlslund/koder/internal/textutil"
	"github.com/lkarlslund/koder/internal/tokenestimate"
)

func (r *Runtime) BeginModelTurn(ctx context.Context, sessionID, chatID id.ID, step int, out chan<- domain.Event) error {
	if err := r.awaitOutstandingCaveman(ctx, chatID, out); err != nil {
		return err
	}
	r.awaitMCPDiscovery(ctx, out)
	r.RecordLifecycle(sessionID, "model_turn_started", "", map[string]string{"step": strconv.Itoa(step)})
	return nil
}

// mcpDiscoveryWait bounds how long a model request waits at startup for the
// MCP servers to connect; a server that is down then just goes without.
const mcpDiscoveryWait = 30 * time.Second

// awaitMCPDiscovery holds a model request back until Koder's first
// connection to its MCP servers has finished. A chat resumed at startup
// would otherwise send a tool list without the MCP tools, then a different
// one once they connect, and the provider would process the whole
// conversation again.
func (r *Runtime) awaitMCPDiscovery(ctx context.Context, out chan<- domain.Event) {
	if r.mcp == nil || r.mcp.Discovered() {
		return
	}
	if out != nil {
		out <- domain.Event{Kind: domain.EventKindStatus, Text: "Waiting for MCP servers to connect"}
	}
	if !r.mcp.WaitDiscovery(ctx, mcpDiscoveryWait) && ctx.Err() == nil {
		slog.Warn("model request going ahead before MCP servers finished connecting", "waited", mcpDiscoveryWait)
	}
}

func (r *Runtime) CompleteModelRequest(ctx context.Context, session domain.Session, chat domain.Chat, client *provider.Client, out chan<- domain.Event, req provider.ChatRequest, assistantItem domain.TimelineItem) (chatpkg.ModelResponse, error) {
	model, err := r.settings.Model(chat)
	if err != nil {
		return chatpkg.ModelResponse{}, err
	}
	if strings.TrimSpace(model.SourceModelID) == "" {
		return chatpkg.ModelResponse{}, fmt.Errorf("chat %s resolved to an empty provider model", chat.ID)
	}
	// Requests can outlive the UI action that selected their chat model. Resolve
	// the provider-facing ID again at the transport boundary so a configured
	// display alias can never leak into an OpenAI-compatible request.
	req.Model = model.SourceModelID
	resp, streamed, cavemanJob, err := r.chatWithRetry(ctx, session, chat, client, out, req, assistantItem)
	if err != nil {
		if suggestion, ok := loadedModelSuggestion(ctx, client, model.SourceProviderID, req.Model, err); ok {
			err = &chatpkg.ModelSuggestionError{Err: err, Suggestion: suggestion}
		}
		r.RecordLifecycle(session.ID, "model_request_failed", "", map[string]string{
			"chat_id":          string(chat.ID),
			"provider_id":      model.SourceProviderID,
			"configured_model": model.ModelID,
			"provider_model":   model.SourceModelID,
			"error":            err.Error(),
		})
		slog.Error("model request failed",
			"session_id", session.ID,
			"chat_id", chat.ID,
			"provider_id", model.SourceProviderID,
			"configured_model", model.ModelID,
			"provider_model", model.SourceModelID,
			"error", err,
		)
		return chatpkg.ModelResponse{}, err
	}
	reasoning, err := r.reasoningContentForResponse(ctx, chat, client, resp.Reasoning, cavemanJob, out)
	if err != nil {
		return chatpkg.ModelResponse{}, err
	}
	return chatpkg.ModelResponse{
		Text:           resp.Text,
		RawReasoning:   resp.Reasoning,
		Reasoning:      reasoning,
		Usage:          resp.Usage,
		Performance:    resp.Performance,
		ToolCalls:      resp.ToolCalls,
		ToolCallErrors: resp.ToolCallErrors,
		Streamed:       streamed,
	}, nil
}

func DefaultRetryPause(ctx context.Context, delay time.Duration, onTick func(time.Duration)) error {
	return waitForRetry(ctx, delay, onTick)
}

func (r *Runtime) chatWithRetry(ctx context.Context, session domain.Session, chat domain.Chat, client *provider.Client, out chan<- domain.Event, req provider.ChatRequest, streamItem domain.TimelineItem) (provider.ChatResponse, bool, cavemanJob, error) {
	sessionID := session.ID
	providerID := chat.ProviderID
	if model, modelErr := r.settings.Model(chat); modelErr == nil {
		providerID = id.ID(model.SourceProviderID)
	}
	promptProgressPending := r.promptProgressProbePending(providerID) && provider.RequestsPromptProgress(req)
	promptProgressRetried := false
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if err := r.awaitOutstandingCaveman(ctx, chat.ID, out); err != nil {
				return provider.ChatResponse{}, false, cavemanJob{}, err
			}
		}
		var (
			resp           provider.ChatResponse
			err            error
			streamed       bool
			receivedStream bool
			caveman        cavemanJob
			cavemanErr     error
		)
		if req.Stream {
			var reasoning strings.Builder
			reasoningSeen := false
			cavemanStarted := false
			startCaveman := func() {
				if cavemanStarted || !reasoningSeen {
					return
				}
				if !r.shouldCavemanThinking(reasoning.String()) {
					return
				}
				cavemanStarted = true
				caveman, cavemanErr = r.startCavemanThinking(ctx, chat, client, reasoning.String(), out)
			}
			resp, err = client.StreamChatResponse(ctx, req, func(evt domain.Event) {
				receivedStream = true
				switch evt.Kind {
				case domain.EventKindReasoning:
					if evt.Text != "" {
						reasoningSeen = true
						reasoning.WriteString(evt.Text)
					}
				case domain.EventKindMessageDelta, domain.EventKindToolCallDelta:
					startCaveman()
				}
				if (evt.Kind == domain.EventKindMessageDelta || evt.Kind == domain.EventKindReasoning) && evt.Item.ID == "" {
					evt.Item = streamItem
				}
				if out != nil {
					out <- evt
				}
			})
			if cavemanErr == nil {
				startCaveman()
			}
			streamed = true
		} else {
			resp, err = client.CompleteChat(ctx, req)
		}
		if cavemanErr != nil {
			return provider.ChatResponse{}, streamed, cavemanJob{}, cavemanErr
		}
		if err == nil {
			if promptProgressPending {
				r.setPromptProgressSupport(providerID, true)
			}
			return resp, streamed, caveman, nil
		}
		if promptProgressPending && !promptProgressRetried && provider.ShouldRetryWithoutPromptProgress(err) {
			promptProgressRetried = true
			r.setPromptProgressSupport(providerID, false)
			promptProgressPending = false
			req = provider.WithoutPromptProgress(req)
			if out != nil {
				out <- domain.Event{Kind: domain.EventKindStatus, Text: "Prompt progress unsupported; retrying without it..."}
			}
			continue
		}
		reason, retryable := retryReason(err)
		if !retryable || attempt >= maxModelRetries {
			return provider.ChatResponse{}, streamed, cavemanJob{}, err
		}
		retryNumber := attempt + 1
		delay := modelRetryDelay(attempt, err)
		waiting := formatRetryStatus(reason, retryNumber)
		suggestion, _ := loadedModelSuggestion(ctx, client, string(providerID), req.Model, err)
		r.RecordLifecycle(sessionID, "model_retry", waiting, map[string]string{
			"retry":       strconv.Itoa(retryNumber),
			"retry_after": delay.String(),
			"error":       err.Error(),
		})
		if out != nil {
			evt := domain.Event{Kind: domain.EventKindStatus, Text: waiting, Meta: map[string]string{
				domain.EventMetaRetry:        domain.EventRetryWaiting,
				domain.EventMetaRetryAt:      time.Now().Add(delay).UTC().Format(time.RFC3339Nano),
				domain.EventMetaRetryAttempt: strconv.Itoa(retryNumber),
				domain.EventMetaRetryMax:     strconv.Itoa(maxModelRetries),
				domain.EventMetaRetryReason:  reason,
				domain.EventMetaRetryError:   err.Error(),
				// The retry starts the response over, so the output this
				// attempt streamed is dropped. Tools only run once a response
				// is complete, so none ran for it.
				domain.EventMetaRetryRestart: strconv.FormatBool(receivedStream),
			}}
			suggestion.AddToMeta(evt.Meta)
			out <- evt
		}
		if waitErr := r.retryPause(ctx, delay, nil); waitErr != nil {
			if errors.Is(waitErr, retrywait.ErrGaveUp) {
				return provider.ChatResponse{}, streamed, cavemanJob{}, err
			}
			return provider.ChatResponse{}, streamed, cavemanJob{}, waitErr
		}
		if out != nil {
			out <- domain.Event{Kind: domain.EventKindStatus, Text: fmt.Sprintf("Retrying (attempt %d of %d)", retryNumber, maxModelRetries), Meta: map[string]string{
				domain.EventMetaRetry: domain.EventRetryResumed,
			}}
		}
	}
}

func (r *Runtime) reasoningContentForResponse(ctx context.Context, chat domain.Chat, chatClient *provider.Client, reasoning string, job cavemanJob, events chan<- domain.Event) (domain.ReasoningContent, error) {
	result := domain.ReasoningContent{Text: reasoning, Tokens: tokenestimate.Text(reasoning)}
	thinking, err := r.settings.Thinking(chat, r.cfg.Thinking.CavemanPrompt, r.preserveThinkingEnabled(chat))
	if err != nil {
		return domain.ReasoningContent{}, err
	}
	if strings.TrimSpace(reasoning) == "" || !thinking.CavemanEnabled {
		return result, nil
	}
	if !job.Valid() {
		var err error
		job, err = r.startCavemanThinking(ctx, chat, chatClient, reasoning, events)
		if err != nil {
			return domain.ReasoningContent{}, err
		}
	}
	if !job.Valid() {
		return result, nil
	}
	caveman, err := job.Await(ctx)
	r.clearOutstandingCaveman(chat.ID, job)
	if err != nil {
		return domain.ReasoningContent{}, fmt.Errorf("convert reasoning to caveman: %w", err)
	}
	result.Caveman = strings.TrimSpace(caveman)
	result.CavemanTokens = tokenestimate.Text(result.Caveman)
	return result, nil
}

func (r *Runtime) startCavemanThinking(ctx context.Context, chat domain.Chat, chatClient *provider.Client, reasoning string, events chan<- domain.Event) (cavemanJob, error) {
	if !r.shouldCavemanThinking(reasoning) {
		return cavemanJob{}, nil
	}
	thinking, err := r.settings.Thinking(chat, r.cfg.Thinking.CavemanPrompt, r.preserveThinkingEnabled(chat))
	if err != nil {
		return cavemanJob{}, err
	}
	providerID := thinking.Model.ProviderID
	modelID := thinking.Model.ModelID
	client := chatClient
	chatModel, err := r.settings.Model(chat)
	if err != nil {
		return cavemanJob{}, err
	}
	chatProviderID, chatModelID := chatModel.Model.ProviderID, chatModel.Model.ModelID
	if providerID != chatProviderID || modelID != chatModelID || client == nil {
		client, err = provider.New(providerID, thinking.Provider, r.debug, r.health)
		if err != nil {
			return cavemanJob{}, err
		}
	}
	req := provider.ChatRequest{
		SessionID: chat.SessionID,
		ChatID:    chat.ID,
		Model:     modelID,
		Messages:  cavemanThinkingMessages(thinking.Prompt, reasoning),
		Stream:    true,
		ExtraBody: cavemanThinkingExtraBody(thinking.Provider, thinking.Model, r.modelOverlays),
	}
	if r.caveman == nil {
		r.caveman = newCavemanService(thinking.Parallelism)
	}
	job := r.caveman.Submit(ctx, func(jobCtx context.Context) (string, error) {
		resp, err := r.completeCavemanThinking(jobCtx, providerID, client, req, events)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(resp.Text), nil
	})
	r.setOutstandingCaveman(chat.ID, job)
	return job, nil
}

func (r *Runtime) setOutstandingCaveman(chatID id.ID, job cavemanJob) {
	if r == nil || chatID == "" || !job.Valid() {
		return
	}
	r.cavemanMu.Lock()
	if r.cavemanJobs == nil {
		r.cavemanJobs = map[id.ID]cavemanJob{}
	}
	r.cavemanJobs[chatID] = job
	r.cavemanMu.Unlock()
}

func (r *Runtime) clearOutstandingCaveman(chatID id.ID, job cavemanJob) {
	if r == nil || chatID == "" || !job.Valid() {
		return
	}
	r.cavemanMu.Lock()
	if existing, ok := r.cavemanJobs[chatID]; ok && existing.state == job.state {
		delete(r.cavemanJobs, chatID)
	}
	r.cavemanMu.Unlock()
}

func (r *Runtime) awaitOutstandingCaveman(ctx context.Context, chatID id.ID, out chan<- domain.Event) error {
	if r == nil || chatID == "" {
		return nil
	}
	r.cavemanMu.Lock()
	job := r.cavemanJobs[chatID]
	r.cavemanMu.Unlock()
	if !job.Valid() {
		return nil
	}
	if out != nil {
		out <- domain.Event{
			Kind: domain.EventKindStatus,
			Text: "Waiting for caveman thinking...",
			Meta: map[string]string{"caveman": "started"},
		}
	}
	_, err := job.Await(ctx)
	r.clearOutstandingCaveman(chatID, job)
	if err != nil {
		return fmt.Errorf("wait for outstanding caveman: %w", err)
	}
	return nil
}

func (r *Runtime) shouldCavemanThinking(reasoning string) bool {
	thinking := r.settings.Snapshot().Thinking
	if strings.TrimSpace(reasoning) == "" || !thinking.CavemanEnabled {
		return false
	}
	minTokens := thinking.CavemanMinTokens
	if minTokens <= 0 {
		minTokens = config.DefaultCavemanMinTokens
	}
	return tokenestimate.Text(reasoning) >= minTokens
}

func (r *Runtime) completeCavemanThinking(ctx context.Context, providerID id.ID, client *provider.Client, req provider.ChatRequest, out chan<- domain.Event) (provider.ChatResponse, error) {
	stream := func(req provider.ChatRequest) (provider.ChatResponse, error) {
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		streamedBytes := 0
		limited := false
		onEvent := func(evt domain.Event) {
			switch evt.Kind {
			case domain.EventKindMessageDelta, domain.EventKindReasoning:
				streamedBytes += len(evt.Text)
				if streamedBytes > cavemanThinkingMaxBytes && !limited {
					limited = true
					if out != nil {
						out <- domain.Event{
							Kind: domain.EventKindStatus,
							Text: fmt.Sprintf("Caveman thinking exceeded %s; stopping rewrite", textutil.FormatBytes(cavemanThinkingMaxBytes)),
							Meta: map[string]string{"caveman": "streaming"},
						}
					}
					cancel()
					return
				}
				if out != nil && streamedBytes > 0 {
					out <- domain.Event{
						Kind: domain.EventKindStatus,
						Text: fmt.Sprintf("Streaming caveman thinking (%s)", textutil.FormatBytes(streamedBytes)),
						Meta: map[string]string{"caveman": "streaming"},
					}
				}
			case domain.EventKindStatus:
				if out == nil || evt.Meta[domain.EventMetaPromptProgress] != "true" {
					return
				}
				if evt.Meta == nil {
					evt.Meta = map[string]string{}
				}
				evt.Meta["caveman"] = "progress"
				out <- evt
			}
		}
		resp, err := client.StreamChatResponse(streamCtx, req, onEvent)
		if limited && errors.Is(err, context.Canceled) {
			resp.Reasoning = ""
			return resp, nil
		}
		return resp, err
	}
	if out != nil {
		out <- domain.Event{
			Kind: domain.EventKindStatus,
			Text: "Converting thinking to caveman...",
			Meta: map[string]string{"caveman": "started"},
		}
	}
	return r.SendWithPromptProgressProbe(providerID, req, stream)
}

// SendWithPromptProgressProbe sends req. While the provider's prompt-progress
// support is still unknown, it records whether the provider accepted the
// request, and retries once without prompt progress if the provider rejected
// it for that reason.
func (r *Runtime) SendWithPromptProgressProbe(providerID id.ID, req provider.ChatRequest, send func(provider.ChatRequest) (provider.ChatResponse, error)) (provider.ChatResponse, error) {
	if !r.promptProgressProbePending(providerID) || !provider.RequestsPromptProgress(req) {
		return send(req)
	}
	resp, err := send(req)
	switch {
	case err == nil:
		r.setPromptProgressSupport(providerID, true)
	case provider.ShouldRetryWithoutPromptProgress(err):
		r.setPromptProgressSupport(providerID, false)
		return send(provider.WithoutPromptProgress(req))
	}
	return resp, err
}

func cavemanThinkingExtraBody(cfg config.Provider, model config.ModelConfig, catalog modeloverlay.Catalog) map[string]any {
	body := provider.RequestExtraBody(cfg, model, catalog)
	if body == nil {
		body = map[string]any{}
	}
	body["max_tokens"] = cavemanThinkingMaxTokens
	if provider.OverlayTransport(cfg) == config.TransportDashScope {
		body["enable_thinking"] = false
		body["preserve_thinking"] = false
		return body
	}
	kwargs, ok := body["chat_template_kwargs"].(map[string]any)
	if !ok {
		kwargs = map[string]any{}
		body["chat_template_kwargs"] = kwargs
	}
	kwargs["enable_thinking"] = false
	kwargs["preserve_thinking"] = false
	return body
}

func cavemanThinkingMessages(prompt, reasoning string) []provider.Message {
	system := cavemanSystemPrompt(prompt)
	user := strings.TrimSpace(reasoning)
	if user != "" {
		user = "MODEL_THINKING:\n" + user
	}
	return []provider.Message{
		{Role: provider.RoleSystem, Content: system},
		{Role: provider.RoleUser, Content: user},
	}
}

func cavemanSystemPrompt(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return config.DefaultCavemanThinkingPrompt
	}
	if strings.Contains(prompt, "{{thinking}}") {
		prompt = strings.ReplaceAll(prompt, "{{thinking}}", "The MODEL_THINKING payload is provided in the user message.")
	}
	return strings.TrimSpace(prompt)
}

func (r *Runtime) promptProgressProbePending(providerID id.ID) bool {
	cfg, ok := r.providerConfig(providerID)
	return ok && provider.PromptProgressProbePending(cfg)
}

func (r *Runtime) providerConfig(providerID id.ID) (config.Provider, bool) {
	id := strings.TrimSpace(string(providerID))
	r.promptProgressMu.RLock()
	defer r.promptProgressMu.RUnlock()
	providerCfg, ok := r.cfg.Provider(id)
	if !ok {
		return config.Provider{}, false
	}
	observed, exists := r.promptProgress[id]
	if exists && config.PromptProgressObservationTarget(observed) == config.PromptProgressObservationTarget(providerCfg) {
		providerCfg = observed
	}
	return providerCfg, true
}

func (r *Runtime) setPromptProgressSupport(providerID id.ID, supported bool) {
	id := strings.TrimSpace(string(providerID))
	if id == "" {
		return
	}
	r.promptProgressMu.Lock()
	defer r.promptProgressMu.Unlock()
	if r.cfg.Providers == nil {
		return
	}
	cfg := r.cfg
	providerCfg, ok := cfg.Providers[id]
	if !ok {
		return
	}
	if observed, exists := r.promptProgress[id]; exists && config.PromptProgressObservationTarget(observed) == config.PromptProgressObservationTarget(providerCfg) {
		providerCfg = observed
	}
	if config.PromptProgressObservationValid(providerCfg) && providerCfg.PromptProgressSupported == supported && !config.PromptProgressRecheckDue(providerCfg, time.Now()) {
		return
	}
	providerCfg = config.WithPromptProgressObservation(providerCfg, supported, time.Now())
	providers := make(map[string]config.Provider, len(cfg.Providers))
	for key, value := range cfg.Providers {
		providers[key] = value
	}
	providers[id] = providerCfg
	cfg.Providers = providers
	r.promptProgress[id] = providerCfg
	if strings.TrimSpace(cfg.Path()) == "" {
		return
	}
	if err := cfg.Save(); err != nil {
		r.RecordLifecycle("", "prompt_progress_probe_save_failed", err.Error(), map[string]string{
			"provider":  id,
			"supported": strconv.FormatBool(supported),
		})
	}
}

// waitForRetry waits out a retry delay, which the chat's retry gate can cut
// short or turn into giving up.
func waitForRetry(ctx context.Context, delay time.Duration, onTick func(time.Duration)) error {
	return retrywait.FromContext(ctx).Wait(ctx, delay, onTick)
}

// formatRetryStatus is the chat status while it waits to retry. It leaves
// out the countdown, which clients show from the retry time.
func formatRetryStatus(reason string, retryNumber int) string {
	return fmt.Sprintf("%s, waiting to retry (attempt %d of %d)", reason, retryNumber, maxModelRetries)
}

// modelRetryDelay is the wait before retry attempt+1: what the server asked
// for in Retry-After, or else exponential backoff with jitter, so many chats
// failing together don't come back in step.
func modelRetryDelay(attempt int, err error) time.Duration {
	var apiErr *provider.APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return min(apiErr.RetryAfter, maxRetryAfter)
	}
	delay := baseRetryDelay << min(attempt, 10)
	delay = min(delay, maxRetryDelay)
	jitter := 0.8 + 0.4*rand.Float64()
	return time.Duration(float64(delay) * jitter)
}

// loadedModelLookupTimeout bounds asking a provider which models it has
// loaded after a request failed, so a stuck server cannot hold up the error.
const loadedModelLookupTimeout = 3 * time.Second

// loadedModelSuggestion asks the provider which models it has loaded after a
// request for requested failed because the model was unavailable. A
// model-swapping server can refuse a request for an unloaded model, for
// instance while another request keeps the loaded one busy, and switching to
// a loaded model is then the way forward. It offers nothing when the provider
// does not say what is loaded or has requested loaded.
func loadedModelSuggestion(ctx context.Context, client *provider.Client, providerID, requested string, err error) (chatpkg.ModelSuggestion, bool) {
	var apiErr *provider.APIError
	if client == nil || !errors.As(err, &apiErr) || ctx.Err() != nil {
		return chatpkg.ModelSuggestion{}, false
	}
	// Not found, conflict and unavailable are how such servers turn a
	// model away; a rate limit or an oversized prompt is not about which
	// model is loaded.
	switch apiErr.StatusCode {
	case http.StatusNotFound, http.StatusConflict, http.StatusServiceUnavailable:
	default:
		return chatpkg.ModelSuggestion{}, false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, loadedModelLookupTimeout)
	defer cancel()
	loaded, lookupErr := client.LoadedModels(lookupCtx)
	if lookupErr != nil || len(loaded) == 0 || slices.Contains(loaded, requested) {
		return chatpkg.ModelSuggestion{}, false
	}
	return chatpkg.ModelSuggestion{ProviderID: providerID, Models: loaded}, true
}

// retryReason says why a failed model request is worth retrying, in words
// for the person waiting, or reports that it is not: the server refused the
// request itself, the response was malformed, or the turn was canceled.
func retryReason(err error) (string, bool) {
	if err == nil || errors.Is(err, context.Canceled) {
		return "", false
	}
	var apiErr *provider.APIError
	if errors.As(err, &apiErr) {
		switch code := apiErr.StatusCode; {
		case code == 429:
			return "Rate limited", true
		case code == 529 || strings.Contains(strings.ToLower(apiErr.Body), "overloaded"):
			return "Server overloaded", true
		case code == 408 || code == 504:
			return "Server timed out", true
		case code == 409 || code == 425 || code >= 500:
			return fmt.Sprintf("Server error %d", code), true
		default:
			return "", false
		}
	}
	// A server can fail a request after answering 200, for instance by
	// running out of GPU memory while other requests hold it; that can
	// clear, so it is retried like a 5xx.
	var streamErr *provider.StreamError
	if errors.As(err, &streamErr) {
		return "Server error", true
	}
	var interrupted *provider.StreamInterruptedError
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.As(err, &interrupted), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "Connection dropped", true
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "Can't reach the server", true
	case errors.As(err, &dnsErr):
		return "Can't look up the server", true
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "Request timed out", true
	case errors.As(err, &netErr):
		return "Network error", true
	default:
		return "", false
	}
}
