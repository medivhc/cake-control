package rules

import (
	"testing"

	apiv1 "github.com/medivhc/cake-control/api/v1"
)

func TestProgramFallsBackToDefault(t *testing.T) {
	def := apiv1.Action{Class: "best_effort"}
	p := NewProgram(1, "home", 1, nil, def)
	got, ok := p.Match(MatchContext{Link: "wan0"})
	if !ok || got.Class != "best_effort" {
		t.Fatalf("Match = %+v, %v", got, ok)
	}
}
