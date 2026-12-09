package kernel

import "testing"

func TestUnstructuredResponseIsFailure(t *testing.T) {
	if _, err := extractDecisions("Market is uncertain, wait for confirmation."); err == nil {
		t.Fatal("unstructured AI reply counted as success")
	}
	if decisions, err := extractDecisions(`[{"symbol":"ALL","action":"wait","reasoning":"uncertain"}]`); err != nil || len(decisions) != 1 {
		t.Fatalf("valid wait rejected: %v", err)
	}
}

func TestTildeInDecisionReasonIsValid(t *testing.T) {
	for _, raw := range []string{
		`[{"symbol":"BANUSDT","action":"wait","reason":"4h/1h RSI7 ~86-88"}]`,
		`[{"symbol":"B2USDT","action":"open_long","leverage":5,"position_size_usd":700,"stop_loss":0.4010,"take_profit":0.4200,"reason":"RSI7 ~80"}]`,
		`[{"symbol":"BANUSDT","action":"wait","reason":"quoted \"~80\" and slash \\"}]`,
	} {
		if _, err := extractDecisions(raw); err != nil {
			t.Errorf("valid JSON rejected: %s: %v", raw, err)
		}
	}
}

func TestTildeOutsideDecisionStringIsRejected(t *testing.T) {
	for _, raw := range []string{
		`[{"symbol":"BANUSDT","action":"open_long","stop_loss":~0.05}]`,
		`[{"symbol":"BANUSDT","reason":"ends with slash \\","price":1~2}]`,
	} {
		if err := validateJSONFormat(raw); err == nil {
			t.Errorf("invalid range accepted: %s", raw)
		}
	}
}
