package agent

import (
	"fmt"
	"sort"
	"strings"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/counsel"
)

const mashuraGoogleEgressHost = "google"

// panelProviders returns the sorted, deduplicated set of external host keys
// ("openrouter" and/or "google") targeted by the panel's members.
// Non-google members ("openrouter:*", "anthropic:*", or bare IDs) route through
// OpenRouter and therefore require "openrouter".
func panelProviders(models []string) []string {
	seen := make(map[string]bool, 2)
	for _, m := range models {
		prov, _ := counsel.ParseModelPrefix(m)
		if prov == "google" {
			seen[mashuraGoogleEgressHost] = true
		} else {
			seen[mashuraEgressHost] = true
		}
	}
	if len(seen) == 0 {
		return []string{mashuraEgressHost}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// mashuraEgressConsentForHost checks or prompts session egress consent for one
// Mashūra provider host ("openrouter" or "google").
// Subagents cannot prompt; they inherit their parent's consentedBackends snapshot
// (so a subagent may send only to hosts the parent already consented to).
func (a *App) mashuraEgressConsentForHost(host string) bool {
	if a.hasBackendConsent(host) {
		return true
	}

	// Strict ZDR invariant: check ZDR requirements before any egress.
	// If ZDR is "on", unconfigured or non-ZDR hosts are blocked.
	// If /auto or /auto destructive is active, user-configured endpoints or Mashūra providers
	// are pre-authorized without blocking prompt.
	if a.Consent().AllowDestructive || a.Consent().AutoApprove {
		if a.isConfiguredMashuraHost(host) {
			a.grantBackendConsent(host)
			a.emitNotice(fmt.Sprintf("⚡ auto: send session context to external AI host %q", host))
			return true
		}
	}

	if a.IsSubagent || a.Confirm == nil {
		return false
	}
	detail := fmt.Sprintf(
		"A Mashūra panel call will send task, plan and evidence from this session "+
			"to the external AI host %q. Proceed?", host)
	if !a.Confirm("external_backend",
		"⚠ Send session context to external AI host "+host+"?",
		detail, false) {
		return false
	}
	a.grantBackendConsent(host)
	return true
}

// isConfiguredMashuraHost checks if the Mashūra provider host ("openrouter" or "google")
// corresponds to an explicitly configured endpoint in Cfg.Endpoints or configured provider.
func (a *App) isConfiguredMashuraHost(host string) bool {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	for name, ep := range a.Cfg.Endpoints {
		if strings.EqualFold(name, host) {
			return true
		}
		if host == mashuraEgressHost && strings.Contains(strings.ToLower(ep.BaseURL), "openrouter") {
			return true
		}
		if host == mashuraGoogleEgressHost && (ep.Kind == config.EndpointKindGoogle || strings.Contains(strings.ToLower(ep.BaseURL), "googleapis.com")) {
			return true
		}
	}
	// Check if Mashūra panel explicitly uses this host
	if a.Cfg.Mashura != nil {
		for _, panel := range a.Cfg.MashuraPanels {
			for _, prov := range panelProviders(panel.Models) {
				if prov == host {
					return true
				}
			}
		}
	}
	return false
}

// mashuraEgressConsentForPanel ensures session egress consent for EVERY external
// provider host targeted by the panel. Returns ("", true) when all hosts are
// consented, or (declinedHost, false) on the first declined host (fail closed).
func (a *App) mashuraEgressConsentForPanel(panel config.MashuraPanelConfig) (string, bool) {
	for _, host := range panelProviders(panel.Models) {
		if !a.mashuraEgressConsentForHost(host) {
			return host, false
		}
	}
	return "", true
}

// mashuraGoogleBaseURL returns the resolved Google base URL for Mashūra calls:
// oracleEndpointHook (tests) > resolved Google endpoint BaseURL > DefaultGoogleBaseURL.
func (a *App) mashuraGoogleBaseURL() string {
	if oracleEndpointHook != "" {
		return oracleEndpointHook
	}
	if cred, err := a.Cfg.ResolveGoogleCredential(); err == nil && cred.BaseURL != "" {
		return cred.BaseURL
	}
	return config.DefaultGoogleBaseURL
}

// mashuraEgressBlockedMessageFor returns the model-visible error message when
// egress consent for host is missing/declined.
func mashuraEgressBlockedMessageFor(host string) string {
	if host == mashuraGoogleEgressHost {
		return "no consent to send to external host google in this session — /mashura needs a Google consent first"
	}
	return "no consent to send to external host " + mashuraEgressHost +
		" in this session — /mashura needs an OpenRouter consent first"
}

func (a *App) resolvePanelKeys(panel config.MashuraPanelConfig) (map[string]string, error) {
	keys := make(map[string]string, 2)
	for _, host := range panelProviders(panel.Models) {
		if host == mashuraGoogleEgressHost {
			cred, err := a.Cfg.ResolveGoogleCredential()
			if err != nil {
				return nil, err
			}
			keys["google"] = cred.AuthHeader
			continue
		}
		cred, err := a.Cfg.ResolveOpenRouterCredential()
		if err != nil {
			return nil, err
		}
		keys["openrouter"] = cred.AuthHeader
	}
	return keys, nil
}

func hasCredsForMembers(cfg config.Config, members []string) bool {
	if len(members) == 0 {
		_, orErr := cfg.ResolveOpenRouterCredential()
		_, gErr := cfg.ResolveGoogleCredential()
		return orErr == nil || gErr == nil
	}
	for _, host := range panelProviders(members) {
		if host == mashuraGoogleEgressHost {
			if _, err := cfg.ResolveGoogleCredential(); err != nil {
				return false
			}
		} else if _, err := cfg.ResolveOpenRouterCredential(); err != nil {
			return false
		}
	}
	return true
}
