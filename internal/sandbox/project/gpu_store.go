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
	"os"
	"path/filepath"
	"sort"

	"github.com/treeol/wakil/internal/sandbox/hisn"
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
// Exported: the wiring layer needs the same form for display.
func CanonicalGPU(g *hisn.GPURequest) string {
	if g == nil {
		return ""
	}
	nodes := append([]string(nil), g.RenderNodes...)
	uniq := make([]string, 0, len(nodes))
	seen := map[string]bool{}
	for _, n := range nodes {
		if !seen[n] {
			seen[n] = true
			uniq = append(uniq, n)
		}
	}
	sort.Strings(uniq)
	out := g.Vendor
	if len(uniq) > 0 {
		out += "|" + join(uniq, ",")
	}
	return out
}

func join(xs []string, sep string) string {
	s := ""
	for i, x := range xs {
		if i > 0 {
			s += sep
		}
		s += x
	}
	return s
}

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

// ApproveGPU records the user's GPU approval for exactly this config. A config
// change therefore needs a fresh approval. Callers must have obtained it
// interactively (`wakil sandbox trust` on /dev/tty); /auto never calls this.
func ApproveGPU(stateDir, wsKey string, g *hisn.GPURequest) error {
	if g == nil || wsKey == "" || stateDir == "" {
		return errors.New("nothing to approve")
	}
	if err := hisn.ValidateGPU(g); err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(stateDir, GPUApprovalsFile)
	store := gpuStore{Schema: "wakil-gpu-approvals/v1"}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &store)
		if store.Schema != "wakil-gpu-approvals/v1" {
			store = gpuStore{Schema: "wakil-gpu-approvals/v1"}
		}
	}
	want := GPUConfigHash(g)
	for _, a := range store.Approvals {
		if a.Workspace == wsKey && a.Config == want {
			return nil
		}
	}
	store.Approvals = append(store.Approvals, gpuApproval{Workspace: wsKey, Config: want})
	b, err := json.Marshal(store)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// RevokeGPU removes the GPU approval for a workspace. After revocation the
// workspace behaves as if GPU was never approved (the next Start strips it).
func RevokeGPU(stateDir, wsKey string) error {
	if wsKey == "" || stateDir == "" {
		return errors.New("nothing to revoke")
	}
	p := filepath.Join(stateDir, GPUApprovalsFile)
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	var store gpuStore
	if err := json.Unmarshal(b, &store); err != nil {
		return err
	}
	kept := store.Approvals[:0]
	for _, a := range store.Approvals {
		if a.Workspace != wsKey {
			kept = append(kept, a)
		}
	}
	store.Approvals = kept
	b2, err := json.Marshal(store)
	if err != nil {
		return err
	}
	b2 = append(b2, '\n')
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b2, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
