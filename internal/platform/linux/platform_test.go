//go:build linux && !android

package linux

import (
	"context"
	"testing"
)

func TestLinuxAdapterMetadata(t *testing.T) {
	if Name() != "linux" {
		t.Fatalf("Name = %q", Name())
	}
	features := Features()
	if len(features) != 4 {
		t.Fatalf("Features = %v", features)
	}
	svc := NewService()
	if svc == nil {
		t.Fatal("NewService returned nil")
	}
	err := svc.Run(context.Background(), func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("service Run = %v", err)
	}
}
