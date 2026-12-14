package policy

import "testing"

func TestDefaultMatchesDesign(t *testing.T) {
	d := Default()
	if d.Autorate != "off" {
		t.Fatalf("autorate = %q, want off (W-01 D7)", d.Autorate)
	}
	if d.MinBps != 1_000_000 || d.MaxBps != 1_000_000_000 {
		t.Fatalf("rate bounds = %d..%d", d.MinBps, d.MaxBps)
	}
	if d.TargetMS != 5 || d.IntervalMS != 100 {
		t.Fatalf("CoDel params = %d/%d", d.TargetMS, d.IntervalMS)
	}
	if !d.RespectPeak {
		t.Fatal("respect_peak 默认必须为 true")
	}
	if d.Class != ClassBestEffort {
		t.Fatalf("class = %q", d.Class)
	}
}
