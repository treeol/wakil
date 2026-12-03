// GPU approval store: the out-of-repo explicit user approval that gates
// hisn.gpu. The project file can only REQUEST GPU; this store is the only
// thing that turns a request into an effective [gpu] table.
//
// Owns (package doc): the store file format, its canonical hash, the
// fail-closed read, the atomic write, and the revoke deletion. The wsKey is
// agent.WorkspaceKey of the workspace path (the same key family as the file
// approval); the config hash is sha256 of the canonical GPU form (hisn.
// canonicalGPU), so an unrelated file change never invalidates it.
package project

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/treeol/wakil/internal/sandbox/hisn"

	"golang.org/x/sys/unix"
)

// GPUApprovalsFile is the store file name under the hisn state dir.
const GPUApprovalsFile = "gpu-approvals.json"

// gpuApproval is one record: approval for exactly this canonical GPU config.
type gpuApproval struct {
	Workspace string `json:"workspace"` // WorkspaceKey
	Config    string `json:"config"`    // sha256 hex of the canonical GPU form
}

type gpuStore struct {
	Schema    string        `json:"schema"`
	Approvals []gpuApproval `json:"approvals"`
}

// CanonicalGPU returns the canonical form of a GPU config for the approval
// hash: vendor, then deduped sorted render nodes, with empty ≡ omitted.
// Exported: the wiring layer needs the same form for display. It delegates to
// hisn.canonicalGPU so there is exactly one canonical form.
func CanonicalGPU(g *hisn.GPURequest) string { return hisn.CanonicalGPU(g) }

// GPUConfigHash is the approval hash for a GPU config.
func GPUConfigHash(g *hisn.GPURequest) string {
	sum := sha256.Sum256([]byte(CanonicalGPU(g)))
	return hex.EncodeToString(sum[:])
}

// GPUApproved reports whether the user approved exactly this GPU config for
// the workspace. A corrupt or missing store fails CLOSED (false).
func GPUApproved(stateDir, wsKey string, g *hisn.GPURequest) bool {
	if g == nil || wsKey == "" || stateDir == "" {
		return false
	}
	b, err := os.ReadFile(filepath.Join(stateDir, GPUApprovalsFile))
	if err != nil {
		return false
	}
	var store gpuStore
	if json.Unmarshal(b, &store) != nil {
		return false
	}
	if store.Schema != "wakil-gpu-approvals/v1" {
		return false
	}
	want := GPUConfigHash(g)
	for _, a := range store.Approvals {
		if a.Workspace == wsKey && a.Config == want {
			return true
		}
	}
	return false
}

// lockGPUStore takes the per-store exclusive lock (flock on a lock file beside
// the store). ApproveGPU/RevokeGPU callers hold it for the whole read-modify-
// write, so a concurrent `wakil sandbox trust` in another process cannot
// interleave and resurrect a revoked record (Mashūra C3 blocking 2). Returns
// the unlock func.
func lockGPUStore(stateDir string) (func(), error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, GPUApprovalsFile+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}

// ApproveGPU records the user's GPU approval for exactly this config. A config
// change therefore needs a fresh approval. Callers must have obtained it
// interactively (`wakil sandbox trust` on /dev/tty); /auto never calls this.
//
// A workspace holds at most one approved GPU config: approving a new config
// REPLACES the previous one for that workspace (stale approvals cannot
// accumulate). An unparseable store is refused, never silently overwritten —
// other workspaces' approvals must not be destroyed.
func ApproveGPU(stateDir, wsKey string, g *hisn.GPURequest) error {
	if g == nil || wsKey == "" || stateDir == "" {
		return errors.New("nothing to approve")
	}
	if err := hisn.ValidateGPU(g); err != nil {
		return err
	}
	unlock, err := lockGPUStore(stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	p := filepath.Join(stateDir, GPUApprovalsFile)
	store := gpuStore{Schema: "wakil-gpu-approvals/v1"}
	if b, err := os.ReadFile(p); err == nil {
		var existing gpuStore
		if json.Unmarshal(b, &existing) != nil || existing.Schema != "wakil-gpu-approvals/v1" {
			return fmt.Errorf("gpu approvals store %s is corrupt or has an unknown schema; refusing to overwrite it (delete the file to start fresh)", p)
		}
		store = existing
	}
	want := GPUConfigHash(g)
	kept := make([]gpuApproval, 0, len(store.Approvals)+1)
	for _, a := range store.Approvals {
		if a.Workspace != wsKey {
			kept = append(kept, a)
		}
	}
	store.Approvals = append(kept, gpuApproval{Workspace: wsKey, Config: want})
	return writeGPUStore(p, store)
}

// RevokeGPU removes the GPU approval for a workspace. After revocation the
// workspace behaves as if GPU was never approved (the next Start strips it).
func RevokeGPU(stateDir, wsKey string) error {
	if wsKey == "" || stateDir == "" {
		return errors.New("nothing to revoke")
	}
	unlock, err := lockGPUStore(stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	p := filepath.Join(stateDir, GPUApprovalsFile)
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	var store gpuStore
	if err := json.Unmarshal(b, &store); err != nil {
		return err
	}
	if store.Schema != "wakil-gpu-approvals/v1" {
		return fmt.Errorf("gpu approvals store %s has an unknown schema; refusing to overwrite it", p)
	}
	kept := store.Approvals[:0]
	for _, a := range store.Approvals {
		if a.Workspace != wsKey {
			kept = append(kept, a)
		}
	}
	store.Approvals = kept
	return writeGPUStore(p, store)
}

// writeGPUStore writes the store atomically to a unique temp file.
func writeGPUStore(p string, store gpuStore) error {
	b, err := json.Marshal(store)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(p), ".gpu-approvals-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpName, p)
}
