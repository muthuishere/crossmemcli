package budget

import "testing"

func TestTotalIsClampedAndOnlyLoweredByTheEnv(t *testing.T) {
	t.Setenv(Env, "")
	five := Total(0)
	if five <= 0 || Total(Default()) != five || Total(-3) != five {
		t.Fatalf("default = %d", five)
	}
	if Total(500) != Total(MaxPercent) || Total(0.01) != Total(MinPercent) {
		t.Fatal("percent is not clamped")
	}
	t.Setenv(Env, "100M")
	if got := Total(Default()); got != 100<<20 {
		t.Fatalf("env did not lower the budget: %d", got)
	}
	t.Setenv(Env, "900000G")
	if Total(Default()) != five {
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

func TestDefaultPercentDependsOnRAM(t *testing.T) {
	t.Setenv(Env, "")
	for _, tc := range []struct {
		ram  uint64
		want float64
	}{
		{4 << 30, 10}, {8 << 30, 10}, {16 << 30, 10}, {16<<30 + 200<<20, 10},
		{18 << 30, 5}, {32 << 30, 5}, {48 << 30, 5},
	} {
		if got := defaultFor(tc.ram); got != tc.want {
			t.Errorf("%d GiB: default = %g, want %g", tc.ram>>30, got, tc.want)
		}
		if got, want := totalFor(tc.ram, 0), int64(float64(tc.ram)/100*tc.want); got != want {
			t.Errorf("%d GiB: unset total = %d, want %d", tc.ram>>30, got, want)
		}
		// An explicit setting always wins.
		if got, want := totalFor(tc.ram, 3), int64(float64(tc.ram)/100*3); got != want {
			t.Errorf("%d GiB: explicit total = %d, want %d", tc.ram>>30, got, want)
		}
	}
}
