package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/config"
)

func TestLoadedModelsReadsBothWaysServersMarkThem(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		// The shape quench6k answers with.
		"loaded flag": {
			body: `{"data":[{"id":"qwen","loaded":false},{"id":"nemo","loaded":true},{"id":"nemo-uncensored","loaded":true}]}`,
			want: []string{"nemo", "nemo-uncensored"},
		},
		// llama.cpp's router.
		"router status": {
			body: `{"data":[{"id":"qwen","status":{"value":"unloaded"}},{"id":"nemo","status":{"value":"loaded"}}]}`,
			want: []string{"nemo"},
		},
		"not reported": {
			body: `{"data":[{"id":"qwen"},{"id":"nemo"}]}`,
			want: nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client, err := New("test", config.Provider{BaseURL: server.URL + "/v1", Timeout: time.Second}, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.LoadedModels(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("loaded = %q, want %q", got, tc.want)
			}
		})
	}
}
