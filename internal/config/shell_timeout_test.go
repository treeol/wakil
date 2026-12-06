package config

import "testing"

func TestEffectiveShellTimeoutSec(t *testing.T) {
	cases := []struct {
		name string
		in   int
		want int
	}{
		{"unset means default", 0, 600},
		{"explicit small", 10, 10},
		{"explicit larger", 30, 30},
		{"minus one means none", -1, 0},
		{"below minus one treated as none", -5, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Config{ShellTimeoutSec: tc.in}.EffectiveShellTimeoutSec()
			if got != tc.want {
				t.Errorf("EffectiveShellTimeoutSec(ShellTimeoutSec=%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}
