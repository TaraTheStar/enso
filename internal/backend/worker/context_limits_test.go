// SPDX-License-Identifier: AGPL-3.0-or-later

package worker

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/TaraTheStar/azoth/llm"
	"github.com/TaraTheStar/enso/v2/internal/backend"
	"github.com/TaraTheStar/enso/v2/internal/backend/host"
	"github.com/TaraTheStar/enso/v2/internal/provider"
)

// TestProviderSettingsReachWorker fills every provider field, so one that
// is added later and not carried across fails here.
func TestProviderSettingsReachWorker(t *testing.T) {
	hostOnly := map[string]bool{"Client": true, "Pool": true, "InputPrice": true, "OutputPrice": true}
	src := &provider.Provider{}
	fill(t, reflect.ValueOf(src).Elem(), hostOnly)

	raw, err := json.Marshal(host.ProviderCatalog(map[string]*provider.Provider{src.Name: src}))
	if err != nil {
		t.Fatal(err)
	}
	var spec backend.TaskSpec
	if err := json.Unmarshal(raw, &spec.Providers); err != nil {
		t.Fatal(err)
	}
	got, err := buildProviders(spec, &seam{})
	if err != nil {
		t.Fatal(err)
	}
	want, have := reflect.ValueOf(src).Elem(), reflect.ValueOf(got[src.Name]).Elem()
	for i := range want.NumField() {
		name := want.Type().Field(i).Name
		if !hostOnly[name] && !reflect.DeepEqual(want.Field(i).Interface(), have.Field(i).Interface()) {
			t.Errorf("%s = %v in the worker, want %v", name, have.Field(i), want.Field(i))
		}
	}
}

func fill(t *testing.T, v reflect.Value, skip map[string]bool) {
	t.Helper()
	for i := range v.NumField() {
		f, name := v.Field(i), v.Type().Field(i).Name
		if skip[name] {
			continue
		}
		switch f.Kind() {
		case reflect.String:
			f.SetString("x-" + name)
		case reflect.Int:
			f.SetInt(int64(i + 1))
		case reflect.Float64:
			f.SetFloat(float64(i) + 0.5)
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Struct:
			fill(t, f, nil)
		default:
			t.Fatalf("%s: teach this test about %s fields", name, f.Kind())
		}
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
