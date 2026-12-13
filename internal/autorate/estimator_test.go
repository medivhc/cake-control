package autorate

import "testing"

func TestEWMAMatchesCakeFormula(t *testing.T) {
	// avg=1024, sample=512, shift=2 => 1024-256+128 = 896
	if got := EWMA(1024, 512, 2); got != 896 {
		t.Fatalf("EWMA = %d, want 896", got)
	}
}

func TestPeakCeilingUses15Over16(t *testing.T) {
	if got := PeakCeiling(1_000_000_000, 800_000_000); got != 750_000_000 {
		t.Fatalf("PeakCeiling = %d", got)
	}
	if got := PeakCeiling(100, 1_000); got != 100 {
		t.Fatalf("PeakCeiling max clamp = %d", got)
	}
}
