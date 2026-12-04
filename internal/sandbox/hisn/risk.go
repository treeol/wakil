package hisn

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/treeol/wakil/internal/sandbox"
)

// riskRank orders hisn's closed label set.
var riskRank = map[string]int{"none": 0, "data": 1, "signing": 2, "host-exec": 3, "root-equivalent": 4, "kernel-surface": 5}

// explainDoc is `hisn profile explain` output (schema hisn-profile-explain/v1).
type explainDoc struct {
	Risk         string               `json:"risk"`
	Capabilities []sandbox.Capability `json:"capabilities"`
	Notes        []string             `json:"notes"`
}

func parseExplain(out string) (explainDoc, error) {
	var d explainDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &d); err != nil {
		return d, fmt.Errorf("hisn profile explain: unexpected output: %w", err)
	}
	if _, ok := riskRank[d.Risk]; !ok {
		return d, fmt.Errorf("hisn profile explain: unknown risk label %q", d.Risk)
	}
	return d, nil
}

// gpuExplainCapability is the `hisn profile explain` capability name for the
// GPU feature (verified against hisn 0.7.1: `profile explain` of a [gpu]
// profile emits {"capability": "gpu:rocm", "label": "kernel-surface"}).
// This is the explain namespace; the `capabilities --json` feature name
// ("gpu-rocm", CapabilityGPU) is a different namespace (capability
// preflight) — the two are never interchangeable.
const gpuExplainCapability = "gpu:rocm"

// checkAck enforces the user's acknowledgement: any label above `none` must be
// acknowledged by the project file with exactly that label. hisn itself only
// demands an ack for signing, host-exec and root-equivalent; Wakil asks for
// `data` and `kernel-surface` too. Wakil never supplies the ack.
//
// GPU exception (v0.8.21 F1): the `gpu:rocm` capability is exempt from the
// ack mechanism entirely — its only authorizer is the effective GPU approval
// (Surface.GPU != nil, set only when project.GPUApproved passes; the backend
// never sets it from GPURequested). When GPU is effectively approved, its
// kernel-surface is covered by that approval and ackFor has already
// recomputed the acknowledged label over the remaining capabilities. But the
// rule is bidirectional (C2-B5): a `gpu:rocm` capability appearing WITHOUT an
// effective approved GPU is a hard refusal that NO risk_ack can satisfy — a
// repo file can never reach the GPU through the risk_ack route.
//
// need is the label to acknowledge (ackFor, already GPU-filtered); top is the
// profile's full label, used in messages.
func checkAck(d explainDoc, need, ack, top string, gpuApproved bool) error {
	if !gpuApproved {
		// Inverse rule: gpu:rocm is not ackable. Refuse before any ack
		// comparison so even an ack of "kernel-surface" cannot open it.
		// Match on the capability NAME: a `gpu:rocm` carrying any label
		// is refused (its risk is GPU-approval-only).
		for _, c := range d.Capabilities {
			if c.Capability == gpuExplainCapability {
				return &RiskAckError{Label: top, Detail: fmt.Sprintf("the profile carries the GPU capability %q, which only an effective GPU approval authorizes — it cannot be acknowledged with hisn.risk_ack; run `wakil sandbox trust` to review and approve GPU access for this workspace", gpuExplainCapability)}
			}
		}
	}
	if need == "none" || need == ack {
		return nil
	}
	if ack == "" {
		// Name the label that actually needs the ack: after the GPU waiver
		// it may be below the top (e.g. host-exec under an approved GPU).
		return &RiskAckError{Label: top, Detail: fmt.Sprintf("the profile's risk is %q (acknowledgement due: %q); run `wakil sandbox trust` to review and acknowledge it", top, need)}
	}
	return &RiskAckError{Label: top, Detail: fmt.Sprintf("the acknowledged risk is %q but the profile's risk is %q (acknowledgement due: %q); run `wakil sandbox trust` to review and acknowledge it", ack, top, need)}
}

// checkAckWithGPU is checkAck with the need computed from the doc (no
// home-persist to self-ack): the shape tests exercise when calling
// checkAck directly against a capability list.
func checkAckWithGPU(d explainDoc, ack, top string, gpuApproved bool) error {
	return checkAck(d, ackFor(d, "", "", gpuApproved), ack, top, gpuApproved)
}

// selfAckedHome reports whether the only thing lifting the profile above
// `none` is Wakil's own default home-persist mount: every capability at the
// top label is home-persist, and that mount points at Wakil's hisn-home root
// (<wakil state>/hisn-home/<key>), which Wakil creates itself. A home-persist
// pointing anywhere else (user-configured home_root or a project override)
// is NOT self-acked; neither is any other capability.
func selfAckedHome(d explainDoc, persist, homeRoot string) bool {
	if persist == "" || homeRoot == "" || filepath.Clean(persist) != filepath.Clean(homeRoot) {
		return false
	}
	top := highestOf(d.Capabilities)
	if top == "none" {
		return false
	}
	atTop := false
	for _, c := range d.Capabilities {
		if c.Label != top {
			continue
		}
		atTop = true
		if c.Capability != "home-persist" {
			return false
		}
	}
	return atTop
}

// ackFor returns the label the project must acknowledge. The label Wakil asks
// for is the profile's risk, except that Wakil's own default home mount is
// self-acknowledged (the banner still shows it, marked "(wakil default)").
// When gpuApproved is set, the `gpu:rocm` capability is waived first (its
// kernel-surface is covered by the GPU approval) and the top label is
// recomputed over the remaining capabilities: leftover kernel-surface or
// host-exec still demands its own ack.
func ackFor(d explainDoc, persist, homeRoot string, gpuApproved bool) string {
	if gpuApproved {
		d = explainDoc{Risk: d.Risk, Capabilities: excludingGPU(d.Capabilities)}
	}
	if selfAckedHome(d, persist, homeRoot) {
		return "none"
	}
	if gpuApproved {
		return highestOf(d.Capabilities)
	}
	return d.Risk
}

// excludingGPU returns the capabilities with the GPU's own covered.
// The match is on the capability NAME alone: a `gpu:rocm` capability
// carrying any label is excluded (its risk is covered by the GPU
// approval), so a mislabelled or future-different label cannot bypass
// the refusal or the waiver.
func excludingGPU(caps []sandbox.Capability) []sandbox.Capability {
	out := make([]sandbox.Capability, 0, len(caps))
	for _, c := range caps {
		if c.Capability == gpuExplainCapability {
			continue
		}
		out = append(out, c)
	}
	return out
}

// evaluateRisk is the plan-time check: it asks hisn for the profile's label
// (`hisn profile explain`) and compares it with the project's acknowledgement.
// For a generated profile it explains the profile exactly as it would start;
// for a named profile it explains NAME. On 0.2.x (no 0.3 surface) the label is
// none and nothing is asked.
func (b *Backend) evaluateRisk(ctx context.Context, target, persist string) (explainDoc, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := b.output(ctx, false, "profile", "explain", target)
	if err != nil {
		return explainDoc{}, validateError(err, out)
	}
	d, err := parseExplain(out)
	if err != nil {
		return d, err
	}
	return d, checkAck(d, ackFor(d, persist, b.opts.HomeRoot, b.gpuCovered()), b.opts.Surface.RiskAck, d.Risk, b.gpuCovered())
}

// gpuCovered reports whether the effective surface carries an approved GPU:
// only the EFFECTIVE Surface.GPU (never GPURequested) counts. Wiring sets
// Surface.GPU only when project.GPUApproved passes.
func (b *Backend) gpuCovered() bool { return b.opts.Surface.GPU != nil }

// inspectDoc is the part of `hisn inspect --json` Wakil reads.
type inspectDoc struct {
	OK       bool                 `json:"ok"`
	Risk     []sandbox.Capability `json:"risk"`
	Services []struct {
		Name   string `json:"name"`
		Socket string `json:"socket"`
		State  string `json:"state"`
	} `json:"services"`
}

func (b *Backend) inspect(ctx context.Context, id string) (inspectDoc, error) {
	var d inspectDoc
	out, err := b.output(ctx, false, "inspect", "--session", id, "--json")
	if err != nil {
		return d, fmt.Errorf("hisn inspect %s: %w: %s", id, err, strings.TrimSpace(out))
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &d); err != nil || !d.OK {
		return d, fmt.Errorf("hisn inspect %s: unexpected output", id)
	}
	return d, nil
}

func highestOf(caps []sandbox.Capability) string {
	h := "none"
	for _, c := range caps {
		if riskRank[c.Label] > riskRank[h] {
			h = c.Label
		}
	}
	return h
}

// verifyRisk is the post-start check: the running session's own risk snapshot
// (`inspect --json`) must not exceed what was acknowledged. A session that
// runs at a label the user did not acknowledge is stopped by the caller.
func (b *Backend) verifyRisk(ctx context.Context, id string, persist string) (inspectDoc, error) {
	d, err := b.inspect(ctx, id)
	if err != nil {
		return d, err
	}
	if h := highestOf(d.Risk); h != "none" {
		ex := explainDoc{Risk: h, Capabilities: d.Risk}
		if err := checkAck(ex, ackFor(ex, persist, b.opts.HomeRoot, b.gpuCovered()), b.opts.Surface.RiskAck, h, b.gpuCovered()); err != nil {
			return d, err
		}
	}
	return d, nil
}

// plan is the plan-time risk check, run once by Open before any session
// exists: it renders the profile exactly as sessions will start it (a named
// profile is explained by name), asks hisn for its label and compares it with
// the project's acknowledgement. A refusal is a hard error naming hisn.risk_ack.
func (b *Backend) plan(ctx context.Context) error {
	s := b.opts.Surface
	b.planned = explainDoc{Risk: "none", Capabilities: []sandbox.Capability{}}
	// A generated profile with no requested surface still carries Wakil's own
	// [home] persist on hisn >= 0.3.3; explain it only then. Without [home]
	// (hisn 0.3.1) there is nothing to explain and the old no-question path holds.
	if s.Empty() {
		if hp, err := b.homePersist(s); err != nil || hp == "" {
			return nil
		}
	}
	target := s.Profile
	planPersist := "" // the home-persist path of a generated profile (none for named)
	if target == "" {
		if err := os.MkdirAll(b.opts.StateDir, 0o700); err != nil {
			return fmt.Errorf("hisn state dir: %w", err)
		}
		pp := policyParams{Cwd: b.opts.HostCwd, Home: b.opts.HomeRoot, Hostname: "wakil-plan",
			Network: b.opts.Surface.Network, GrantableRW: b.opts.GrantableRW, EnvPass: b.signingEnvPass(), ShmSize: b.opts.ShmSizeMB, TmpSize: b.opts.TmpSizeMB}
		if err := checkProfileTrust(b.profilePath("plan"), pp.Cwd, pp.Home, s.MountsRW); err != nil {
			return err
		}
		homeP, err := b.homePersist(s)
		if err != nil {
			return err
		}
		planPersist = homeP
		prof, err := buildProfile(pp, s, homeP)
		if err != nil {
			return err
		}
		target = filepath.Join(b.opts.StateDir, "plan.profile.toml")
		if err := os.WriteFile(target, prof, 0o600); err != nil {
			return fmt.Errorf("writing hisn profile: %w", err)
		}
		defer func() { _ = os.Remove(target) }()
	}
	d, err := b.evaluateRisk(ctx, target, planPersist)
	b.planned = d
	b.planPersist = planPersist
	return err
}

// SandboxStatus implements sandbox.StatusReporter.
func (b *Backend) SandboxStatus(ctx context.Context) sandbox.Status {
	b.mu.RLock()
	s := b.opts.Surface
	cur := b.cur
	queuedNet := s.Network
	if queuedNet == "" {
		queuedNet = "host"
	}
	liveNet := queuedNet
	if cur != nil && !cur.dead() {
		if cur.network == "open" {
			liveNet = "open"
		} else {
			liveNet = "host"
		}
	}
	b.mu.RUnlock()
	st := sandbox.Status{Backend: "hisn", Risk: b.planned.Risk, Capabilities: b.planned.Capabilities, Notes: b.planned.Notes}
	if st.Risk == "" {
		st.Risk = "none"
	}
	st.Network = liveNet
	if liveNet != queuedNet {
		st.NextNetwork = queuedNet
	}
	switch {
	case s.Profile != "":
		st.Mode, st.Profile = "named profile", s.Profile
	default:
		st.Mode = "generated profile"
	}
	for _, f := range s.Forward {
		st.Forwards = append(st.Forwards, fmt.Sprintf("%s: %s → %s", f.Name, f.Socket, f.Expose))
	}
	for _, h := range s.HostServices {
		st.HostServices = append(st.HostServices, fmt.Sprintf("%s: %s → %s (runs on the host)", h.Name, h.Socket, h.Expose))
	}
	for k := range s.EnvSet {
		st.EnvSet = append(st.EnvSet, k)
	}
	sort.Strings(st.EnvSet)
	// Mark Wakil's own default home mount in the capability list, so the banner
	// says it is the wakil default rather than a user-configured surface.
	if b.planned.Risk != "none" && s.Profile == "" && b.planPersist != "" {
		for i := range st.Capabilities {
			if st.Capabilities[i].Capability == "home-persist" && selfAckedHome(b.planned, b.planPersist, b.opts.HomeRoot) {
				st.Capabilities[i].Label += " (wakil default)"
			}
		}
	}
	st.Grants = b.pm.Grants()
	st.KVR = b.kvrNote
	live := map[string]sandbox.ServiceState{}
	if cur != nil {
		if s.Profile == "" {
			st.ProfilePath = b.profilePath(cur.id)
		}
		ictx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if d, err := b.inspect(ictx, cur.id); err == nil {
			for _, v := range d.Services {
				live[v.Name] = sandbox.ServiceState{Name: v.Name, Socket: v.Socket, State: v.State}
			}
		}
		cancel()
	}
	for _, v := range s.Services {
		ss, ok := live[v.Name]
		if !ok {
			ss = sandbox.ServiceState{Name: v.Name, Socket: v.Socket, State: "not started"}
		}
		st.Services = append(st.Services, ss)
	}
	return st
}

var _ sandbox.StatusReporter = (*Backend)(nil)
