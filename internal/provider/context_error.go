package provider

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// IsContextWindowExceeded reports compatible-provider errors that mean the
// request prompt does not fit. Providers use different codes and wording.
func IsContextWindowExceeded(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
	default:
		return false
	}
	body := strings.ToLower(apiErr.Body)
	for _, marker := range []string{
		"context_length_exceeded",
		"context window",
		"maximum context length",
		"too many tokens",
		"prompt is too long",
		"input is too long",
		"exceed_context_size",
	} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

// contextOverflowPatterns match the token counts servers put in a context
// overflow error; promptFirst says which number comes first.
var contextOverflowPatterns = []struct {
	re          *regexp.Regexp
	promptFirst bool
}{
	// quench6k
	{regexp.MustCompile(`prompt of (\d+) tokens exceeds the context of (\d+) tokens`), true},
	// llama.cpp
	{regexp.MustCompile(`request \((\d+) tokens\) exceeds the available context size \((\d+) tokens\)`), true},
	// OpenAI and vLLM
	{regexp.MustCompile(`maximum context length is (\d+) tokens\. However, your (?:messages|request) resulted in (\d+) tokens`), false},
}

// ContextOverflowTokens returns the prompt size and context window a context
// overflow error reports, when the server says them.
func ContextOverflowTokens(err error) (promptTokens, contextTokens int, ok bool) {
	var apiErr *APIError
	if !IsContextWindowExceeded(err) || !errors.As(err, &apiErr) {
		return 0, 0, false
	}
	for _, pattern := range contextOverflowPatterns {
		match := pattern.re.FindStringSubmatch(apiErr.Body)
		if match == nil {
			continue
		}
		first, err1 := strconv.Atoi(match[1])
		second, err2 := strconv.Atoi(match[2])
		if err1 != nil || err2 != nil || first <= 0 || second <= 0 {
			continue
		}
		if pattern.promptFirst {
			return first, second, true
		}
		return second, first, true
	}
	return 0, 0, false
}
