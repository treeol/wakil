package exec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// PrivateWorkspacePlan is an opaque plan for creating a private workspace
// from a validated source directory and a set of masks.
type PrivateWorkspacePlan struct {
	source string
	info   os.FileInfo
	masks  []string
	open   func(context.Context, string, string) (Executor, error)
}

// NewPrivateWorkspacePlan validates root as an absolute, clean source
// directory and validates and defensively clones masks.
func NewPrivateWorkspacePlan(root string, masks []string, open func(context.Context, string, string) (Executor, error)) (*PrivateWorkspacePlan, error) {
	if open == nil {
		return nil, fmt.Errorf("private workspace plan: nil workspace opener")
	}
	if root == "" {
		return nil, fmt.Errorf("private workspace plan: source root is empty")
	}
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("private workspace plan: source root %q is not absolute", root)
	}
	if filepath.Clean(root) != root {
		return nil, fmt.Errorf("private workspace plan: source root %q is not clean", root)
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("private workspace plan: stat source root %q: %w", root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("private workspace plan: source root %q is not a directory", root)
	}
	for _, mask := range masks {
		if mask == "" || !filepath.IsLocal(mask) || mask == "." || filepath.Clean(mask) != mask || strings.Contains(mask, `\`) {
			return nil, fmt.Errorf("private workspace plan: invalid mask path")
		}
	}
	return &PrivateWorkspacePlan{
		source: root,
		info:   info,
		masks:  slices.Clone(masks),
		open:   open,
	}, nil
}

// ValidateSource reports whether root still refers to the plan's source
// directory. It rejects a nil or zero plan.
func (p *PrivateWorkspacePlan) ValidateSource(root *os.Root) error {
	if p == nil || p.source == "" || p.info == nil {
		return fmt.Errorf("private workspace plan: nil or zero plan")
	}
	if root == nil {
		return fmt.Errorf("private workspace plan: nil source root")
	}
	info, err := root.Stat(".")
	if err != nil {
		return fmt.Errorf("private workspace plan: stat source root %q: %w", root.Name(), err)
	}
	if p.source != root.Name() || !os.SameFile(p.info, info) {
		return fmt.Errorf("private workspace plan: source root %q is not the plan source", root.Name())
	}
	return nil
}

// Masks returns a defensive copy of the plan's masks.
func (p *PrivateWorkspacePlan) Masks() []string {
	if p == nil {
		return nil
	}
	return slices.Clone(p.masks)
}

// NewPrivateWorkspace creates a private workspace by invoking the plan's
// opener. It validates that the opener is non-nil before invoking it.
func (p *PrivateWorkspacePlan) NewPrivateWorkspace(ctx context.Context, dir string, id string) (Executor, error) {
	if p == nil {
		return nil, fmt.Errorf("private workspace plan: nil plan")
	}
	if p.open == nil {
		return nil, fmt.Errorf("private workspace plan: nil workspace opener")
	}
	return p.open(ctx, dir, id)
}
