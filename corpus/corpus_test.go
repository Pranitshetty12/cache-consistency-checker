package corpus

import (
	"testing"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

// Held-out apps are only parsed here, never run.
func TestEveryAppHasAScenario(t *testing.T) {
	held := 0
	for _, s := range All() {
		scn, err := scenario.Load("scenarios/" + s.Name + ".yaml")
		if err != nil {
			t.Errorf("%s: %v", s.Name, err)
			continue
		}
		if scn.Name != s.Name || s.Title == "" || s.Build == nil {
			t.Errorf("%s: bad spec or scenario name %q", s.Name, scn.Name)
		}
		if s.HeldOut {
			held++
		}
	}
	if len(All()) != 12 || held != 4 {
		t.Fatalf("%d apps, %d held out", len(All()), held)
	}
}
