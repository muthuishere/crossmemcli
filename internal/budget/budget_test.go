package budget

import "testing"

func TestTotalIsClampedAndOnlyLoweredByTheEnv(t *testing.T) {
	t.Setenv(Env, "")
	five := Total(0)
	if five <= 0 || Total(DefaultPercent) != five || Total(-3) != five {
		t.Fatalf("default = %d", five)
	}
	if Total(500) != Total(MaxPercent) || Total(0.01) != Total(MinPercent) {
		t.Fatal("percent is not clamped")
	}
	t.Setenv(Env, "100M")
	if got := Total(5); got != 100<<20 {
		t.Fatalf("env did not lower the budget: %d", got)
	}
	t.Setenv(Env, "900000G")
	if Total(5) != five {
		t.Fatal("env raised the budget")
	}
}

func TestPlanStaysInsideItsHeap(t *testing.T) {
	for _, total := range []int64{40 << 20, 400 << 20, 2500 << 20, 20 << 30} {
		p := planFor(total, 18)
		if p.Heap != total/2 || p.Workers < 1 || p.Workers > 8 || p.InFlight > p.Heap || p.MaxLine > 32<<20 {
			t.Errorf("total %d: %+v", total, p)
		}
	}
}
