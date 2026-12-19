package policy

import (
	"testing"

	apiv1 "github.com/medivhc/cake-control/api/v1"
)

func TestRespectPeakDefaultsTrueAndPolicyCanDisable(t *testing.T) {
	caps := apiv1.Capabilities{Name: "tuncake", Tins: 4, TinOrder: []uint8{1, 0, 2, 3}}

	doc := validDoc()
	compiled, diags := Compile(doc, caps)
	for _, d := range diags {
		if d.Severity == "error" {
			t.Fatalf("compile diagnostics: %+v", diags)
		}
	}
	if !compiled.Autorate["wan0"].RespectPeak {
		t.Fatal("respect_peak default must be true")
	}

	disabled := false
	doc.Autorate = &AutorateDoc{RespectPeak: &disabled}
	compiled, diags = Compile(doc, caps)
	for _, d := range diags {
		if d.Severity == "error" {
			t.Fatalf("compile diagnostics: %+v", diags)
		}
	}
	if compiled.Autorate["wan0"].RespectPeak {
		t.Fatal("autorate.respect_peak=false did not disable peak ceiling")
	}

	enabled := true
	doc.Autorate = &AutorateDoc{RespectPeak: &enabled}
	compiled, _ = Compile(doc, caps)
	if !compiled.Autorate["wan0"].RespectPeak {
		t.Fatal("autorate.respect_peak=true did not enable peak ceiling")
	}
}
