package reason_test

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"sanad.internal/internal/reason"
)

// The contract names every state and every reason. Whoever reads one of them has to learn in
// words what it means, and who has to act.
func TestEveryStateAndReasonHasItsWords(t *testing.T) {
	text, err := os.ReadFile("../../contracts/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Components struct {
			Schemas struct {
				OperationState, ReasonCode struct{ Enum []string }
			}
		}
	}
	if err := yaml.Unmarshal(text, &contract); err != nil {
		t.Fatal(err)
	}
	states, reasons := contract.Components.Schemas.OperationState.Enum, contract.Components.Schemas.ReasonCode.Enum
	if len(states) < 19 || !slices.Contains(reasons, "awaiting_review") {
		t.Fatalf("read %d states and %d reasons", len(states), len(reasons))
	}
	for _, state := range states {
		if message, next := reason.Explain("update", state, ""); message == "" || next == "" {
			t.Errorf("the state %s says %q and %q", state, message, next)
		}
	}
	for _, code := range reasons {
		if message, next := reason.Explain("", "", code); message == "" || next == "" {
			t.Errorf("the reason %s says %q and %q", code, message, next)
		}
	}
	if message, _ := reason.Explain("", "", "no_such_reason"); message != "" {
		t.Errorf("an unknown reason says %q", message)
	}

	// Developers look the words up in docs/apps.md, and find there what the platform says.
	page, err := os.ReadFile("../../docs/apps.md")
	if err != nil {
		t.Fatal(err)
	}
	row := func(state, code string) {
		message, next := reason.Explain("update", state, code)
		if line := fmt.Sprintf("| `%s%s` | %s | %s |", state, code, message, next); !strings.Contains(string(page), line+"\n") {
			t.Errorf("docs/apps.md has to have this row:\n%s", line)
		}
	}
	for _, state := range states {
		row(state, "")
	}
	for _, code := range reasons {
		row("", code)
	}
}
