package chat

import (
	"errors"
	"slices"
	"strings"

	"github.com/lkarlslund/koder/internal/domain"
)

// ModelSuggestion names the models a provider has loaded, offered when a
// request for a model it has not loaded fails: a model-swapping server may
// refuse to swap while another request runs.
type ModelSuggestion struct {
	ProviderID string   `json:"provider_id"`
	Models     []string `json:"models"`
}

// ModelSuggestionError is a failed model request together with the models
// its provider had loaded instead.
type ModelSuggestionError struct {
	Err        error
	Suggestion ModelSuggestion
}

func (e *ModelSuggestionError) Error() string { return e.Err.Error() }

func (e *ModelSuggestionError) Unwrap() error { return e.Err }

// AddToMeta records the suggestion in event metadata.
func (s ModelSuggestion) AddToMeta(meta map[string]string) {
	if len(s.Models) == 0 {
		return
	}
	meta[domain.EventMetaLoadedProvider] = s.ProviderID
	meta[domain.EventMetaLoadedModels] = strings.Join(s.Models, "\n")
}

func modelSuggestionFromMeta(meta map[string]string) *ModelSuggestion {
	models := strings.Fields(meta[domain.EventMetaLoadedModels])
	if len(models) == 0 {
		return nil
	}
	return &ModelSuggestion{ProviderID: meta[domain.EventMetaLoadedProvider], Models: models}
}

func modelSuggestionFromError(err error) *ModelSuggestion {
	var suggested *ModelSuggestionError
	if !errors.As(err, &suggested) || len(suggested.Suggestion.Models) == 0 {
		return nil
	}
	return suggested.Suggestion.clone()
}

func (s *ModelSuggestion) clone() *ModelSuggestion {
	if s == nil {
		return nil
	}
	return &ModelSuggestion{ProviderID: s.ProviderID, Models: slices.Clone(s.Models)}
}
