package stats

// Mean returns the arithmetic mean of the elements of xs.
// It returns zero for empty input.
func Mean(xs []int) float64 {
	if len(xs) == 0 {
		return 0
	}
	return float64(Sum(xs)) / float64(len(xs))
}
