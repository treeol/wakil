package stats

import "testing"

func TestSum(t *testing.T) {
	if got := Sum([]int{-2, 5, 3}); got != 6 {
		t.Errorf("Sum = %d, want 6", got)
	}
}

func TestMean(t *testing.T) {
	if got := Mean([]int{-2, 5}); got != 1.5 {
		t.Errorf("Mean = %g, want 1.5", got)
	}
}

func TestMeanEmpty(t *testing.T) {
	if got := Mean(nil); got != 0 {
		t.Errorf("Mean(nil) = %g, want 0", got)
	}
}
