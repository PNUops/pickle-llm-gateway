package server

import (
	"bytes"
	"encoding/json"
	"math/big"
	"strings"

	"github.com/pnuops/pickle-llm-gateway/internal/snapshot"
	"github.com/pnuops/pickle-llm-gateway/internal/spool"
)

// OpenRouter catalog amounts are decimal USD per token. Keep them immutable
// so requests can share the current catalog without rounding or synchronization.
type vendorChatPricing struct {
	prompt     *big.Rat
	completion *big.Rat
}

func parseVendorChatPricing(raw json.RawMessage) *vendorChatPricing {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	var prices vendorChatPricing
	for field, rawPrice := range fields {
		literal := string(rawPrice)
		if strings.HasPrefix(literal, `"`) && json.Unmarshal(rawPrice, &literal) != nil {
			return nil
		}
		if spool.CostLiteral(json.Number(literal)) == "" || !json.Valid([]byte(literal)) {
			return nil
		}
		value, ok := new(big.Rat).SetString(literal)
		if !ok || value.Sign() < 0 {
			return nil
		}
		switch field {
		case "prompt":
			prices.prompt = value
		case "completion":
			prices.completion = value
		default:
			if value.Sign() != 0 {
				return nil
			}
		}
	}
	if prices.prompt == nil || prices.completion == nil {
		return nil
	}
	return &prices
}

type chatCostScenario struct {
	usd                string
	inputContextTokens int
	outputCap          int
}

// Observe a full catalog context priced at the prompt rate plus the explicit
// output cap at the completion rate. Neither the provider's tokenizer nor its
// choice of endpoint is known here, so this is a scenario, not a spend bound.
func (s *Server) observeChatCost(model *snapshot.Model, params map[string]json.RawMessage, outputCap int) chatCostScenario {
	if !model.CreditAxis() || !strings.EqualFold(model.UpstreamRef, "openrouter") || model.FallbackRef != "" ||
		model.PublicName != model.UpstreamModel || strings.ContainsAny(model.UpstreamModel, ":~") || outputCap <= 0 {
		return chatCostScenario{}
	}
	catalog := s.catalog.forRef(model.UpstreamRef)
	if catalog == nil || s.catalog.failures.Load() != 0 {
		return chatCostScenario{}
	}
	age := s.now().Sub(catalog.fetchedAt)
	if age < 0 || age >= s.catalog.interval {
		return chatCostScenario{}
	}
	entry := catalog.byID[model.UpstreamModel]
	if entry == nil || entry.chatPricing == nil || entry.ContextLength <= 0 || outputCap > entry.MaxOutput ||
		outputCap > entry.ContextLength || len(entry.Outputs) != 1 || entry.Outputs[0] != "text" || !simpleTextChat(params) {
		return chatCostScenario{}
	}
	inputCost := new(big.Rat).Mul(entry.chatPricing.prompt, new(big.Rat).SetInt64(int64(entry.ContextLength)))
	outputCost := new(big.Rat).Mul(entry.chatPricing.completion, new(big.Rat).SetInt64(int64(outputCap)))
	// Bounded literals accepted by CostLiteral have at most 62 decimal places,
	// even with an exponent. Integer token counts cannot add fractional digits.
	decimal := new(big.Rat).Add(inputCost, outputCost).FloatString(62)
	return chatCostScenario{strings.TrimRight(strings.TrimRight(decimal, "0"), "."), entry.ContextLength, outputCap}
}

// Open the observer only to the small, text-only request shape. Other Chat
// features continue through the normal pipeline without a price scenario.
func simpleTextChat(params map[string]json.RawMessage) bool {
	for field, raw := range params {
		switch field {
		case "model", "messages":
		case "stream":
			if !bytes.Equal(bytes.TrimSpace(raw), []byte("false")) {
				return false
			}
		default:
			return false
		}
	}
	var messages []struct {
		Role    string  `json:"role"`
		Content *string `json:"content"`
	}
	decoder := json.NewDecoder(bytes.NewReader(params["messages"]))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&messages) != nil || len(messages) == 0 {
		return false
	}
	for _, message := range messages {
		if message.Content == nil || (message.Role != "system" && message.Role != "user" && message.Role != "assistant") {
			return false
		}
	}
	return true
}
