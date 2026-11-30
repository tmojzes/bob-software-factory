package bob

import "testing"

func TestSetFactsForTestRestores(t *testing.T) {
	before := CurrentFacts()
	t.Run("inner", func(t *testing.T) {
		SetFactsForTest(t, Facts{})
		if CurrentFacts() != (Facts{}) {
			t.Fatal("facts not replaced")
		}
	})
	if CurrentFacts() != before {
		t.Fatalf("facts not restored: %+v", CurrentFacts())
	}
}

func TestUnavailablePatternsHaveNoEmptyEntry(t *testing.T) {
	for _, p := range unavailablePatterns {
		if p == "" {
			t.Fatal("empty pattern would match everything")
		}
	}
}
