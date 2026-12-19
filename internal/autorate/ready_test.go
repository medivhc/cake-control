package autorate

import "testing"

func TestConsecutiveApplyFailuresForReadiness(t *testing.T) {
	c := New(nil, map[string]Policy{"wan0": {Mode: ModeCoDel}})
	if got := c.ConsecutiveApplyFailures(); len(got) != 0 {
		t.Fatalf("initial failures = %+v", got)
	}
	if c.RecordApplyFailure("wan0") {
		t.Fatal("one failure must not disable")
	}
	got := c.ConsecutiveApplyFailures()
	if got["wan0"] != 1 || len(got) != 1 {
		t.Fatalf("failures = %+v", got)
	}
	c.RecordApplySuccess("wan0")
	if got := c.ConsecutiveApplyFailures(); len(got) != 0 {
		t.Fatalf("after success = %+v", got)
	}
	for i := 0; i < MaxApplyFailures; i++ {
		c.RecordApplyFailure("wan0")
	}
	got = c.ConsecutiveApplyFailures()
	if got["wan0"] != MaxApplyFailures {
		t.Fatalf("disabled failures = %+v", got)
	}
	// 返回副本，调用方无法篡改控制器内部状态。
	got["wan0"] = 0
	if again := c.ConsecutiveApplyFailures(); again["wan0"] != MaxApplyFailures {
		t.Fatalf("map was not copied: %+v", again)
	}
	st, ok := c.State("wan0")
	if !ok || !st.Disabled {
		t.Fatalf("state = %+v ok=%v", st, ok)
	}
}
