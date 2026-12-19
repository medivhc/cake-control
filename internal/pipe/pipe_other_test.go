//go:build !windows

package pipe

import (
	"context"
	"errors"
	"testing"
)

func TestNonWindowsPipeRejectsUnsupportedOperations(t *testing.T) {
	if _, err := Listen(`\\.\pipe\cake-control`); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Listen err = %v", err)
	}
	if _, err := Dial(context.Background(), `\\.\pipe\cake-control`); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Dial err = %v", err)
	}
	if IsPipe(nil) {
		t.Fatal("IsPipe(nil) must be false")
	}
}
