package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lkarlslund/koder/internal/browser"
	"github.com/lkarlslund/koder/internal/browserapi"
	"github.com/lkarlslund/koder/internal/config"
)

func TestResolveBrowserDeciderUsesPinnedDecisionModel(t *testing.T) {
	var mu sync.Mutex
	var questions []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"name":"laya"}]}`))
		case "/v1/systemone":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			questions = append(questions, body)
			mu.Unlock()
			yes := 0.1
			if state, _ := body["state"].(map[string]any); strings.Contains(state["link"].(string), "manual") {
				yes = 0.9
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{"q": map[string]any{"probabilities": map[string]float64{"yes": yes, "no": 1 - yes}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers["chat"] = config.Provider{BaseURL: server.URL + "/v1", Features: &config.ProviderFeatures{Chat: true}}
	cfg.Providers["decisions"] = config.Provider{BaseURL: server.URL + "/v1", Features: &config.ProviderFeatures{Decisions: true}}
	cfg.Browser.TaskDecisionProviderID, cfg.Browser.TaskDecisionModelID = "decisions", "laya"
	engine := New(cfg, nil, nil, nil)

	decider, name, err := engine.resolveBrowserDecider(context.Background(), browserapi.Chat{})
	if err != nil {
		t.Fatal(err)
	}
	if name != "decisions/laya" {
		t.Fatalf("name = %q", name)
	}
	scores, err := decider.ScoreLinks(context.Background(), "download the manual", "https://example.com", []string{"Contact — /contact", "User manual — /manual.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	if scores[0] != 0.1 || scores[1] != 0.9 {
		t.Fatalf("scores = %v", scores)
	}
	// One short yes/no question per link keeps each inside the model's input.
	if len(questions) != 2 || questions[0]["model"] != "laya" {
		t.Fatalf("questions = %v", questions)
	}
}

func TestResolveBrowserDeciderUsesPinnedChatModel(t *testing.T) {
	var prompts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		prompt := body.Messages[0].Content
		prompts = append(prompts, prompt)
		reply := "```json\n{\"0\": 0.2, \"1\": 0.8}\n```"
		if strings.Contains(prompt, "relevance") {
			reply = `{"relevance": 0.75}`
		}
		if body.MaxTokens <= 0 {
			t.Errorf("decision prompt has no max_tokens")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": reply}}}})
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers["local"] = config.Provider{BaseURL: server.URL + "/v1", Features: &config.ProviderFeatures{Chat: true}}
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "local", ModelID: "qwen", ContextWindow: 32768})
	cfg.Browser.TaskDecisionProviderID, cfg.Browser.TaskDecisionModelID = "local", "qwen"
	engine := New(cfg, nil, nil, nil)

	decider, name, err := engine.resolveBrowserDecider(context.Background(), browserapi.Chat{})
	if err != nil {
		t.Fatal(err)
	}
	if name != "local/qwen (chat model)" {
		t.Fatalf("name = %q", name)
	}
	scores, err := decider.ScoreLinks(context.Background(), "find the CPR leak facts", "https://dr.dk", []string{"Trafik — /trafik", "CPR-læk — /cpr"})
	if err != nil {
		t.Fatal(err)
	}
	if scores[0] != 0.2 || scores[1] != 0.8 || len(prompts) != 1 {
		t.Fatalf("scores = %v after %d prompts, want both links in one prompt", scores, len(prompts))
	}
	relevance, err := decider.PageRelevance(context.Background(), "find the CPR leak facts", "https://dr.dk/cpr", "8,8 millioner CPR-numre")
	if err != nil || relevance != 0.75 {
		t.Fatalf("relevance = %v, %v", relevance, err)
	}
}

func TestResolveBrowserDeciderReportsAnUnresolvableChatModel(t *testing.T) {
	engine := New(testConfig(t), nil, nil, nil)
	if _, _, err := engine.resolveBrowserDecider(context.Background(), browserapi.Chat{ProviderID: "ghost", ModelID: "nobody"}); err == nil {
		t.Fatal("expected an error when the chat model cannot be resolved")
	}
}

func TestResolveBrowserDeciderDefaultsToTheChatModel(t *testing.T) {
	var prompts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		prompts = append(prompts, body.Messages[0].Content)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "```json\n{\"0\": 0.1, \"1\": 0.9}\n```"}}}})
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers["local"] = config.Provider{BaseURL: server.URL + "/v1", Features: &config.ProviderFeatures{Chat: true}}
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "local", ModelID: "qwen", ContextWindow: 32768})
	engine := New(cfg, nil, nil, nil)

	// No pinned decision model: the chat's own model decides.
	decider, name, err := engine.resolveBrowserDecider(context.Background(), browserapi.Chat{ProviderID: "local", ModelID: "qwen"})
	if err != nil {
		t.Fatal(err)
	}
	if name != "the chat model" {
		t.Fatalf("name = %q", name)
	}
	scores, err := decider.ScoreLinks(context.Background(), "download the manual", "https://example.com", []string{"Contact — /contact", "User manual — /manual.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	if len(scores) != 2 || scores[0] != 0.1 || scores[1] != 0.9 || len(prompts) != 1 {
		t.Fatalf("scores = %v after %d prompts", scores, len(prompts))
	}
}

func TestParseScoresRejectsRepliesWithoutNumbers(t *testing.T) {
	if _, err := parseScores("I think the first link is best."); err == nil {
		t.Fatal("expected an error for a reply without JSON")
	}
	if _, err := parseScores(`{"0": "high"}`); err == nil {
		t.Fatal("expected an error for non-numeric scores")
	}
}

func TestDecisionPageRelevanceShortensTextUntilTheModelReadsIt(t *testing.T) {
	var lengths []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"models":[{"name":"laya"}]}`))
		case "/v1/systemone":
			var body struct {
				State map[string]string `json:"state"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			lengths = append(lengths, len(body.State["text"]))
			if len(body.State["text"]) > 1600 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":{"message":"Question 'q' exceeds state context limit (486 tokens)","status":422}}`))
				return
			}
			_, _ = w.Write([]byte(`{"answers":{"q":{"probabilities":{"yes":0.7,"no":0.3}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers["decisions"] = config.Provider{BaseURL: server.URL + "/v1", Features: &config.ProviderFeatures{Decisions: true}}
	cfg.Browser.TaskDecisionProviderID, cfg.Browser.TaskDecisionModelID = "decisions", "laya"
	decider, _, err := New(cfg, nil, nil, nil).resolveBrowserDecider(context.Background(), browserapi.Chat{})
	if err != nil {
		t.Fatal(err)
	}
	score, err := decider.PageRelevance(context.Background(), "rail plan", "https://example.com", strings.Repeat("word ", 2000))
	if err != nil || score != 0.7 {
		t.Fatalf("score = %v, %v", score, err)
	}
	if len(lengths) != 3 || lengths[0] != 6000 || lengths[2] != 1500 {
		t.Fatalf("excerpt lengths = %v, want 6000 halved until it fits", lengths)
	}
}

func TestBrowserExtractorUsesTheChatModelAndReadsNone(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		prompt := body["messages"].([]any)[0].(map[string]any)["content"].(string)
		reply := "- Lisbon: €6,124/m² (Q1 2026)\n\n**FOLLOW:** 1, 0, 7"
		if strings.Contains(prompt, "cookie policy") {
			reply = "- NONE"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": reply}}}})
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers["local"] = config.Provider{BaseURL: server.URL + "/v1", Transport: "ninfer", Features: &config.ProviderFeatures{Chat: true}}
	// A thinking variant: its effort must not reach a request with thinking
	// off, which servers reject as conflicting.
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "local", ModelID: "qwen3.8", ContextWindow: 32768,
		Options: map[string]any{"thinking_mode": "enabled", "reasoning_effort": "medium", "preserve_thinking": "enabled"}})
	extractor, name, err := New(cfg, nil, nil, nil).resolveBrowserExtractor(context.Background(), browserapi.Chat{ProviderID: "local", ModelID: "qwen3.8"})
	if err != nil {
		t.Fatal(err)
	}
	if name != "local/qwen3.8" {
		t.Fatalf("name = %q", name)
	}
	got, err := extractor.Extract(context.Background(), browser.ExtractRequest{Goal: "house prices", PageURL: "https://example.com/prices",
		Text: "Lisbon asking prices reached €6,124/m² in Q1 2026.", Found: "- Porto: €3,900/m²",
		Links: []string{"Porto — https://example.com/porto", "Faro — https://example.com/faro"}, Follow: 2})
	if err != nil || got.Facts != "- Lisbon: €6,124/m² (Q1 2026)" || !slices.Equal(got.Follow, []int{1, 0}) {
		t.Fatalf("extraction = %#v, %v", got, err)
	}
	prompt := bodies[0]["messages"].([]any)[0].(map[string]any)["content"].(string)
	for _, want := range []string{"- Porto: €3,900/m²", "1: Faro — https://example.com/faro", "FOLLOW:"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if got, err := extractor.Extract(context.Background(), browser.ExtractRequest{Goal: "house prices", PageURL: "https://example.com/cookies", Text: "Our cookie policy."}); err != nil || got.Facts != "" || got.Follow != nil {
		t.Fatalf("extraction of an empty page = %#v, %v", got, err)
	}
	if bodies[0]["max_tokens"] == nil {
		t.Fatal("extraction has no max_tokens")
	}
	if _, ok := bodies[0]["reasoning_effort"]; ok {
		t.Fatalf("extraction with thinking off sent a reasoning effort: %v", bodies[0])
	}
	if kwargs, _ := bodies[0]["chat_template_kwargs"].(map[string]any); kwargs["enable_thinking"] != false {
		t.Fatalf("extraction did not turn thinking off: %v", bodies[0])
	}
}

// A server probed to take chat template arguments, serving a model no overlay
// maps thinking for, must still be asked not to think, or a thinking model
// spends the extraction's token budget thinking and returns no text.
func TestBrowserExtractorTurnsThinkingOffOnACustomServer(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		message := map[string]any{"content": "", "reasoning_content": "Thinking about the page..."}
		if kwargs, _ := body["chat_template_kwargs"].(map[string]any); kwargs["enable_thinking"] == false {
			message = map[string]any{"content": "- Lisbon: €6,124/m²"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": message}}})
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.Providers["custom"] = config.Provider{BaseURL: server.URL + "/v1", Transport: "openai", Features: &config.ProviderFeatures{Chat: true, TemplateKwargs: true}}
	cfg.SetModelConfig(config.ModelConfig{ProviderID: "custom", ModelID: "thinker", ContextWindow: 32768})
	extractor, _, err := New(cfg, nil, nil, nil).resolveBrowserExtractor(context.Background(), browserapi.Chat{ProviderID: "custom", ModelID: "thinker"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := extractor.Extract(context.Background(), browser.ExtractRequest{Goal: "house prices", PageURL: "https://example.com/prices", Text: "Lisbon asking prices reached €6,124/m²."})
	if err != nil || got.Facts != "- Lisbon: €6,124/m²" {
		t.Fatalf("extraction = %#v, %v (request %v)", got, err, body)
	}
}

func TestParseExtraction(t *testing.T) {
	for reply, want := range map[string]browser.Extraction{
		"- a fact\nFOLLOW: 2":                {Facts: "- a fact", Follow: []int{2}},
		"NONE\n\nFOLLOW: 3, 1":               {Follow: []int{3, 1}},
		"- NONE\nFOLLOW: NONE":               {},
		"- a fact":                           {Facts: "- a fact"},
		"- a fact\n- **Follow:** 0, 1, 2, 3": {Facts: "- a fact", Follow: []int{0, 1, 2}},
		"- a fact\n*   **Earthquakes:** NONE (Not mentioned).\n- Brackets for 2026 are not provided in the text.\n- There is no income threshold mentioned.\nFOLLOW: NONE": {
			Facts: "- a fact\n- There is no income threshold mentioned."},
		"- Earthquakes: not mentioned\nFOLLOW: 1": {Follow: []int{1}},
		"**Prices**\n- Lisbon: not mentioned":     {},
		"- Rust 1.56.0 stabilized it\n- Link 15 points to a blog post that likely has the date\n*   **Link 5** is titled \"Go 1.22\"\n- Additions to the prelude (Link 6)\n" +
			"- Non-residents pay only on Greek income, but the text does not list rates for them.": {
			Facts: "- Rust 1.56.0 stabilized it\n- Additions to the prelude\n- Non-residents pay only on Greek income."},
	} {
		if got := parseExtraction(reply, 3); got.Facts != want.Facts || !slices.Equal(got.Follow, want.Follow) {
			t.Errorf("parseExtraction(%q) = %#v, want %#v", reply, got, want)
		}
	}
}
