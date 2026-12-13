package platform

import "testing"

func TestDetectAndPaths(t *testing.T) {
	c := Detect()
	if c.OS == "" || c.Arch == "" {
		t.Fatalf("detect = %+v", c)
	}
	if p := DefaultPaths(); p.DBPath == "" {
		t.Fatalf("paths = %+v", p)
	}
}
