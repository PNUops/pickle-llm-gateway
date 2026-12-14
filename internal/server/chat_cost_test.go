package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pnuops/pickle-llm-gateway/internal/config"
	"github.com/pnuops/pickle-llm-gateway/internal/snapshot"
)

func TestVendorChatPricingRequiresBothSupportedRates(t *testing.T) {
	for _, tt := range []struct {
		name string
		json string
		want bool
	}{
		{"prices and zero fees", `{"prompt":"1e-6","completion":0.000002,"request":"0","image":"0"}`, true},
		{"explicit free rates", `{"prompt":"0","completion":"0"}`, true},
		{"missing completion", `{"prompt":"1e-6"}`, false},
		{"positive extra fee", `{"prompt":"1e-6","completion":"2e-6","request":"0.01"}`, false},
		{"unrecognised fee shape", `{"prompt":"1e-6","completion":"2e-6","request":{}}`, false},
		{"negative price", `{"prompt":"-1e-6","completion":"2e-6"}`, false},
		{"oversized exponent", `{"prompt":"1e-5000","completion":"2e-6"}`, false},
		{"absent", `null`, false},
		{"non-object", `"bad pricing"`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseVendorChatPricing(json.RawMessage(tt.json)); (got != nil) != tt.want {
				t.Fatalf("eligible pricing = %t, want %t", got != nil, tt.want)
			}
		})
	}
}

func TestChatCostObservationOmitsUnknownScenarios(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*Server, *vendorCatalog, *vendorModel, *snapshot.Model, map[string]json.RawMessage, *int)
	}{
		{"expired catalog", func(s *Server, c *vendorCatalog, _ *vendorModel, _ *snapshot.Model, _ map[string]json.RawMessage, _ *int) {
			c.fetchedAt = c.fetchedAt.Add(-s.catalog.interval)
		}},
		{"catalog refresh failed", func(s *Server, _ *vendorCatalog, _ *vendorModel, _ *snapshot.Model, _ map[string]json.RawMessage, _ *int) {
			s.catalog.failures.Store(1)
		}},
		{"different upstream", func(_ *Server, c *vendorCatalog, _ *vendorModel, _ *snapshot.Model, _ map[string]json.RawMessage, _ *int) {
			c.ref = "another"
		}},
		{"no price", func(_ *Server, _ *vendorCatalog, m *vendorModel, _ *snapshot.Model, _ map[string]json.RawMessage, _ *int) {
			m.chatPricing = nil
		}},
		{"alias", func(_ *Server, _ *vendorCatalog, _ *vendorModel, m *snapshot.Model, _ map[string]json.RawMessage, _ *int) {
			m.PublicName = "model-alias"
		}},
		{"fallback", func(_ *Server, _ *vendorCatalog, _ *vendorModel, m *snapshot.Model, _ map[string]json.RawMessage, _ *int) {
			m.FallbackRef = "another"
		}},
		{"no explicit cap", func(_ *Server, _ *vendorCatalog, _ *vendorModel, _ *snapshot.Model, _ map[string]json.RawMessage, cap *int) {
			*cap = 0
		}},
		{"cap above vendor limit", func(_ *Server, _ *vendorCatalog, v *vendorModel, _ *snapshot.Model, _ map[string]json.RawMessage, cap *int) {
			*cap = v.MaxOutput + 1
		}},
		{"multimodal", func(_ *Server, _ *vendorCatalog, _ *vendorModel, _ *snapshot.Model, p map[string]json.RawMessage, _ *int) {
			p["messages"] = json.RawMessage(`[{"role":"user","content":[{"type":"image_url"}]}]`)
		}},
		{"tools", func(_ *Server, _ *vendorCatalog, _ *vendorModel, _ *snapshot.Model, p map[string]json.RawMessage, _ *int) {
			p["tools"] = json.RawMessage(`[]`)
		}},
		{"provider selector", func(_ *Server, _ *vendorCatalog, _ *vendorModel, _ *snapshot.Model, p map[string]json.RawMessage, _ *int) {
			p["provider"] = json.RawMessage(`{}`)
		}},
		{"stream", func(_ *Server, _ *vendorCatalog, _ *vendorModel, _ *snapshot.Model, p map[string]json.RawMessage, _ *int) {
			p["stream"] = json.RawMessage(`true`)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
			model := snapshot.Model{PublicName: "vendor/model", UpstreamModel: "vendor/model", UpstreamRef: "openrouter", BudgetAxis: snapshot.AxisCredit}
			entry := vendorModel{ContextLength: 1000, MaxOutput: 200, Outputs: []string{"text"}, chatPricing: parseVendorChatPricing(json.RawMessage(`{"prompt":"1e-6","completion":"2e-6"}`))}
			catalog := vendorCatalog{ref: "openrouter", fetchedAt: now, byID: map[string]*vendorModel{model.UpstreamModel: &entry}}
			s := Server{catalog: newCatalogState(), now: func() time.Time { return now }}
			s.catalog.current.Store(&catalog)
			params := map[string]json.RawMessage{
				"model":    json.RawMessage(`"vendor/model"`),
				"messages": json.RawMessage(`[{"role":"user","content":"sample"}]`),
			}
			cap := 42
			if got := s.observeChatCost(&model, params, cap); got.usd != "0.001084" {
				t.Fatalf("eligible control = %+v", got)
			}
			tt.change(&s, &catalog, &entry, &model, params, &cap)
			if got := s.observeChatCost(&model, params, cap); got != (chatCostScenario{}) {
				t.Fatalf("ineligible request got a scenario: %+v", got)
			}
		})
	}
}

func TestChatCostObservationStaysInRequestLog(t *testing.T) {
	const model = "vendor/catalogued"
	const request = `{"model":"` + model + `","messages":[{"role":"user","content":"fixture-private-input"}],"max_tokens":15,"max_completion_tokens":42}`
	vendor := &catalogVendor{body: `{"data":[
		{"id":"` + model + `","context_length":1000,"top_provider":{"max_completion_tokens":200},
		 "architecture":{"output_modalities":["text"]},"pricing":{"prompt":"1e-6","completion":"2e-6"}},
		{"id":"vendor/no-price","pricing":"malformed"}
	]}`}
	paid := &upstreamMock{}
	paid.set(func(m *mockOpts) {
		m.rawResp = `{"id":"test","model":"` + model + `","choices":[{"index":0,"message":{"role":"assistant","content":"fixture-private-response"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":5,"total_tokens":12,"cost":0.00000425}}`
	})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			vendor.handler(w, r)
			return
		}
		paid.handler(w, r)
	}))
	t.Cleanup(up.Close)
	h := newHarness(t, func(d *snapshot.Document) {
		d.PassthroughRef = "openrouter"
		d.Keys[0].UpstreamCredentials = map[string]string{"openrouter": "fixture-private-bearer"}
	}, func(c *config.Config) {
		c.Upstreams["openrouter"] = config.Upstream{Ref: "openrouter", BaseURL: up.URL, CapField: "max_completion_tokens"}
	})
	var logs bytes.Buffer
	h.srv.log = slog.New(slog.NewJSONHandler(&logs, nil))
	if h.srv.refreshVendorCatalog(context.Background(), "openrouter") != catalogRead {
		t.Fatal("one malformed price invalidated the catalog")
	}
	if catalog := h.srv.catalog.forRef("openrouter"); len(catalog.models) != 2 || catalog.byID["vendor/no-price"].chatPricing != nil {
		t.Fatal("malformed pricing changed the catalog model set")
	}
	perform := func(body string, headers http.Header) *httptest.ResponseRecorder {
		t.Helper()
		logs.Reset()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+testToken)
		for k, v := range headers {
			r.Header[k] = v
		}
		w := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(w, r)
		return w
	}
	w := perform(request, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fixture-private-response") {
		t.Fatalf("observed request did not succeed: %d %s", w.Code, w.Body.String())
	}
	var logged map[string]any
	if err := json.Unmarshal(logs.Bytes(), &logged); err != nil {
		t.Fatalf("one structured request log expected: %v", err)
	}
	if logged["catalogCostScenarioUsd"] != "0.00103" || logged["reportedCostUsd"] != "0.00000425" ||
		logged["scenarioInputContextTokens"] != float64(1000) || logged["scenarioOutputCap"] != float64(15) {
		t.Fatalf("unexpected observation: %s", logs.String())
	}
	for _, secret := range []string{"fixture-private-input", "fixture-private-response", "fixture-private-bearer"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("request, response or credential leaked into the log")
		}
	}
	if got := paid.callCount(); got != 1 {
		t.Fatalf("observed request made %d provider calls, want 1", got)
	}
	if params, _ := paid.last(); string(params["max_completion_tokens"]) != "15" {
		t.Fatal("forwarded output cap changed")
	}
	if strings.Contains(w.Body.String(), "catalogCostScenarioUsd") || strings.Contains(spoolText(t, h), "catalogCostScenarioUsd") {
		t.Fatal("scenario left the private request log")
	}
	if got := h.spoolEvents(t); len(got) != 1 || got[0].CostUsd != "0.00000425" {
		t.Fatalf("provider settlement changed: %+v", got)
	}

	w = perform(request, http.Header{"X-Session-Id": {"routing-fixture"}})
	if w.Code != http.StatusOK || strings.Contains(logs.String(), "catalogCostScenarioUsd") {
		t.Fatal("routing header changed the request or was treated as a plain Chat request")
	}
	paid.set(func(m *mockOpts) { m.status = http.StatusPaymentRequired })
	w = perform(request, nil)
	if w.Code != http.StatusTooManyRequests || errCode(t, w.Body.Bytes()) != "credit_exhausted" ||
		!strings.Contains(logs.String(), "catalogCostScenarioUsd") || strings.Contains(logs.String(), "reportedCostUsd") {
		t.Fatal("budget refusal or its accounting changed")
	}
	vendor.mu.Lock()
	defer vendor.mu.Unlock()
	if vendor.calls != 1 || paid.callCount() != 3 {
		t.Fatalf("unexpected provider calls: %d catalog, %d Chat", vendor.calls, paid.callCount())
	}
}
