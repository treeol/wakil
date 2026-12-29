package wiring

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/exec"
)

func probeRestoreCfg(t *testing.T, ws, preURL, postURL string) config.Config {
	t.Helper()
	cfg := testManagerConfig(t, preURL)
	cfg.WorkDir = ws
	cfg.HostWorkDir = ws
	cfg.ExecMode = "direct"
	pre := config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: preURL, Model: "pre-model"}
	post := config.EndpointConfig{Kind: config.EndpointKindOpenAI, BaseURL: postURL, Model: "post-model"}
	cfg.Endpoints = map[string]config.EndpointConfig{"pre": pre, "post": post}
	cfg.DefaultEndpoint = "pre"
	cfg.EndpointName = "pre"
	cfg.Endpoint = pre
	cfg.BaseURL = preURL
	cfg.Model = "pre-model"
	cfg.EndpointExplicit = false
	cfg.ModelExplicit = false
	return cfg
}

func modelListHandler(model string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":[{"id":%q}]}`, model)
	}
}

func TestN2_DeferredProbesUsePostRestoreEndpointAndIgnoreStaleGen(t *testing.T) {
	t.Setenv("WAKIL_REPO_STATE_DIR", t.TempDir())

	// Part 1: deferred probes must use the post-restore endpoint.
	{
		preSrv := httptest.NewServer(modelListHandler("pre-model"))
		defer preSrv.Close()
		postSrv := httptest.NewServer(modelListHandler("post-model"))
		defer postSrv.Close()

		ws := t.TempDir()
		cfg := probeRestoreCfg(t, ws, preSrv.URL, postSrv.URL)
		exe, err := exec.NewDirectExecutor(ws)
		if err != nil {
			t.Fatalf("NewDirectExecutor: %v", err)
		}
		app, res, err := BuildApp(cfg, exe, BuildAppOpts{NoMemory: true})
		if err != nil {
			t.Fatalf("BuildApp: %v", err)
		}
		defer func() {
			app.StopAllBackgroundProcs()
			CloseResources(app, res)
		}()
		if res.DeferredStartup == nil {
			t.Fatal("DeferredStartup is nil")
		}

		agent.RestoreRepoStateApply(app, &agent.RepoState{SchemaVersion: 1, EndpointName: "post", Model: "post-model"})
		res.DeferredStartup(context.Background())

		models := app.ModelListLocked()
		foundPost, foundPre := false, false
		for _, m := range models {
			if m == "post-model" {
				foundPost = true
			}
			if m == "pre-model" {
				foundPre = true
			}
		}
		if !foundPost {
			t.Errorf("ModelList = %v, want it to contain post-model", models)
		}
		if foundPre {
			t.Errorf("ModelList = %v, must not contain pre-model", models)
		}
	}

	// Part 2: a probe in flight across an endpoint switch is discarded.
	{
		preSrv := httptest.NewServer(modelListHandler("pre-model"))
		defer preSrv.Close()

		received := make(chan struct{})
		unblock := make(chan struct{})
		var once atomic.Bool
		var unblockOnce atomic.Bool
		release := func() {
			if unblockOnce.CompareAndSwap(false, true) {
				close(unblock)
			}
		}
		defer release()
		postSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if once.CompareAndSwap(false, true) {
				close(received)
			}
			select {
			case <-unblock:
			case <-time.After(10 * time.Second):
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"post-model"}]}`)
		}))
		defer postSrv.Close()

		ws := t.TempDir()
		cfg := probeRestoreCfg(t, ws, preSrv.URL, postSrv.URL)
		exe, err := exec.NewDirectExecutor(ws)
		if err != nil {
			t.Fatalf("NewDirectExecutor: %v", err)
		}
		app, res, err := BuildApp(cfg, exe, BuildAppOpts{NoMemory: true})
		if err != nil {
			t.Fatalf("BuildApp: %v", err)
		}
		defer func() {
			app.StopAllBackgroundProcs()
			CloseResources(app, res)
		}()

		agent.RestoreRepoStateApply(app, &agent.RepoState{SchemaVersion: 1, EndpointName: "post", Model: "post-model"})

		done := make(chan struct{})
		go func() {
			defer close(done)
			res.DeferredStartup(context.Background())
		}()

		select {
		case <-received:
		case <-time.After(10 * time.Second):
			t.Fatal("post server never received a probe request")
		}

		// Switch back to pre while the post probe is blocked; this bumps
		// EndpointGen so the in-flight result must be discarded.
		agent.RestoreRepoStateApply(app, &agent.RepoState{SchemaVersion: 1, EndpointName: "pre", Model: "pre-model"})
		release()

		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("DeferredStartup did not finish")
		}

		for _, m := range app.ModelListLocked() {
			if m == "post-model" {
				t.Errorf("ModelList = %v, stale post-model must not overwrite after endpoint switch", app.ModelListLocked())
			}
		}
	}
}
