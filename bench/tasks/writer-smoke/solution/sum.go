package stats

// Sum returns the sum of the elements of xs.
func Sum(xs []int) int {
	sum := 0
	for _, x := range xs {
		sum += x
	}
	return sum
}
