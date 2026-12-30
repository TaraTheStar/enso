// SPDX-License-Identifier: AGPL-3.0-or-later

package worker

import (
	"errors"
	"testing"

	"github.com/TaraTheStar/azoth/llm"
	"github.com/TaraTheStar/enso/v2/internal/backend"
)

func TestBuildProviders_CarriesTokenLimits(t *testing.T) {
	got, err := buildProviders(backend.TaskSpec{Providers: []backend.ProviderInfo{{
		Name: "test", Model: "m", ContextWindow: 131072, MaxTokens: 16384, CompactionBudget: 90000,
	}}}, &seam{})
	if err != nil {
		t.Fatal(err)
	}
	p := got["test"]
	if p.ContextWindow != 131072 || p.MaxTokens != 16384 || p.CompactionBudget != 90000 {
		t.Errorf("limits lost: window=%d max=%d budget=%d", p.ContextWindow, p.MaxTokens, p.CompactionBudget)
	}
}

func TestRouteInference_RebuildsContextOverflow(t *testing.T) {
	ch := make(chan llm.Event, 1)
	s := &seam{inflight: map[string]*inflightStream{"c": {ch: ch, done: make(chan struct{})}}}
	body, _ := backend.NewBody(backend.ErrorBody{
		Message:    "HTTP 400: rejected",
		HTTPStatus: 400,
		HTTPBody:   "request (133805 tokens) exceeds the available context size (131072 tokens)",
	})
	s.routeInference(backend.Envelope{Kind: backend.MsgInferenceError, Corr: "c", Body: body})

	ev := <-ch
	var apiErr *llm.APIError
	if !errors.As(ev.Error, &apiErr) || !apiErr.IsContextOverflow() {
		t.Fatalf("error = %#v, want a context-overflow APIError", ev.Error)
	}
	if n, ok := apiErr.ContextLimit(); !ok || n != 131072 {
		t.Errorf("limit = %d, %v", n, ok)
	}
}
