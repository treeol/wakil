package exec

import (
	"context"
	"strings"
	"testing"
)

func TestDirectExecutorRunShellStripsWakilAndIlmEnv(t *testing.T) {
	t.Setenv("WAKIL_API_KEY", "secret-wakil-val")
	t.Setenv("ILM_SECRET", "secret-ilm-val")
	t.Setenv("HOME", t.TempDir())

	ex, err := NewDirectExecutor(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out, err := ex.RunShell(context.Background(), "env")
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"WAKIL_API_KEY", "secret-wakil-val", "ILM_SECRET", "secret-ilm-val"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("RunShell env output contains %q:\n%s", unwanted, out)
		}
	}
	for _, want := range []string{"PATH=", "HOME="} {
		if !strings.Contains(out, want) {
			t.Errorf("RunShell env output missing %q:\n%s", want, out)
		}
	}
}
