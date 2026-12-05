package wiring

// resultjson_tools_test.go: the runs row must record the tool list the
// binary ACTUALLY used (resolved), not the raw config value (null when
// unset — which means the default allowlist, not "no tools").

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
)

func TestResultJSON_ReaderToolsResolved(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools []string // nil = unset (default allowlist)
		want  []string
	}{
		{"unset-defaults", nil, []string{"run_shell", "read_file", "search_files"}},
		{"explicit", []string{"read_file", "git_log"}, []string{"read_file", "git_log"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := fakeApp("http://127.0.0.1:1/v1/chat/completions")
			app.Cfg.Roles.Reader.Model = "test-reader-model"
			app.Cfg.Roles.Reader.Tools = tc.tools

			p := filepath.Join(t.TempDir(), "r.json")
			if err := writeResultJSON(p, app, ExitOK, "pass", time.Now(), "", ""); err != nil {
				t.Fatalf("writeResultJSON: %v", err)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			var res ResultJSON
			if err := json.Unmarshal(data, &res); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !reflect.DeepEqual(res.ReaderToolsResolved, tc.want) {
				t.Errorf("reader_tools_resolved = %v, want %v", res.ReaderToolsResolved, tc.want)
			}
		})
	}
}

func TestResultJSON_ReaderToolsResolved_NilApp(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.json")
	if err := writeResultJSON(p, nil, ExitError, "", time.Now(), "", ""); err != nil {
		t.Fatalf("writeResultJSON: %v", err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var res ResultJSON
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.ReaderToolsResolved != nil {
		t.Errorf("nil app must omit reader_tools_resolved, got %v", res.ReaderToolsResolved)
	}
}

func TestEffectiveReaderTools(t *testing.T) {
	var r config.RoleConfig
	if got := r.EffectiveReaderTools(); !reflect.DeepEqual(got, []string{"run_shell", "read_file", "search_files"}) {
		t.Errorf("unset: EffectiveReaderTools = %v, want default list", got)
	}
	r.Tools = []string{"run_shell", "bogus_tool", "git_log"}
	if got := r.EffectiveReaderTools(); !reflect.DeepEqual(got, []string{"run_shell", "git_log"}) {
		t.Errorf("explicit: EffectiveReaderTools = %v, want [run_shell git_log] (unsupported dropped)", got)
	}
}
