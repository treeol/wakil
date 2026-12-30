package agent

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

// resolveRoleEndpointView resolves a role's named endpoint into a view.
// Empty means inherit the live main target. A named endpoint must validate
// via NormalizeEndpoint and resolve to a non-inherited view; otherwise it
// fails closed. When the named endpoint is not the same live main target,
// its auth is replaced with the endpoint's own credential so the main
// route's credential never leaks to a different target.
func (a *App) resolveRoleEndpointView(name string) (subagentEndpointView, bool) {
	if name == "" {
		view, _ := a.resolveSubagentEndpointView("")
		return view, true
	}
	ep, err := a.Cfg.NormalizeEndpoint(name)
	if err != nil {
		return subagentEndpointView{}, false
	}
	view, inherited := a.resolveSubagentEndpointView(name)
	if inherited {
		return subagentEndpointView{}, false
	}
	if !a.isMainRoleEndpoint(name, ep) {
		view.authHeader = config.EndpointCredentialHeader(ep)
		view.authSource = nil
	}
	return view, true
}

// mainRoleAuth atomically checks whether the named endpoint is the live
// main target and, if so, returns its OAuth AuthSource under the same
// stateMu read lock, so the identity check and the credential snapshot
// cannot diverge under a concurrent endpoint switch.
func (a *App) mainRoleAuth(name string, ep config.EndpointConfig) (bool, proxy.AuthSource) {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.Client == nil {
		return false, nil
	}
	if name == a.Cfg.EndpointName &&
		strings.TrimRight(ep.BaseURL, "/") == strings.TrimRight(a.Client.BaseURL, "/") &&
		ep.Kind == a.Client.Kind {
		return true, a.Client.AuthSource
	}
	return false, nil
}

// isMainRoleEndpoint reports whether the named endpoint is the live main
// target: the name matches the live endpoint name, the normalized base URL
// matches the live client's, and the kinds agree. A nil client is not main.
func (a *App) isMainRoleEndpoint(name string, ep config.EndpointConfig) bool {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.Client == nil {
		return false
	}
	return name == a.Cfg.EndpointName &&
		strings.TrimRight(ep.BaseURL, "/") == strings.TrimRight(a.Client.BaseURL, "/") &&
		ep.Kind == a.Client.Kind
}

// roleEndpointConsent reports whether sending the role's context to the
// resolved endpoint is consented. Unnamed and live-main endpoints need no
// consent. Otherwise consent is cached per role, endpoint name, URL, and
// backend; a cache miss fails closed unless prompting is allowed and the
// user accepts the external-backend prompt.
func (a *App) roleEndpointConsent(role, name, backend string, view subagentEndpointView, prompt bool) bool {
	if name == "" || a.isMainRoleEndpoint(name, config.EndpointConfig{BaseURL: view.baseURL, Kind: view.kind}) {
		return true
	}
	key := fmt.Sprintf("%q|%q|%q|%q", role, name, view.baseURL, backend)
	a.consentMu.Lock()
	granted, decided := a.consentedBackends[key]
	a.consentMu.Unlock()
	if decided {
		return granted
	}
	if !prompt || a.IsSubagent || a.Confirm == nil {
		return false
	}
	target, err := url.Parse(view.baseURL)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return false
	}
	destination := target.Scheme + "://" + target.Host
	title := fmt.Sprintf("Send %s context to endpoint %s (%s)?", role, name, destination)
	detail := fmt.Sprintf("The %s role will send context to endpoint %q at %s.", role, name, destination)
	if backend != "" {
		title = fmt.Sprintf("Send %s context to endpoint %s (%s, backend %s)?", role, name, destination, backend)
		detail = fmt.Sprintf("The %s role will send context to endpoint %q at %s (backend %q).", role, name, destination, backend)
	}
	if a.isConfiguredEndpointTarget(name, view.baseURL) {
		if a.Consent().AllowDestructive || a.Consent().AutoApprove {
			a.grantBackendConsent(key)
			a.emitNotice(fmt.Sprintf("⚡ auto: %s", detail))
			return true
		}
	}
	if !a.Confirm("external_backend", title, detail, false) {
		a.consentMu.Lock()
		if a.consentedBackends == nil {
			a.consentedBackends = make(map[string]bool)
		}
		a.consentedBackends[key] = false
		a.consentMu.Unlock()
		a.emitNotice(fmt.Sprintf("%s endpoint %q declined for this session; start a new session to re-enable it.", role, name))
		return false
	}
	a.grantBackendConsent(key)
	return true
}

// prepareSubagentReaderConsent runs before dispatch, while the parent can
// ask for consent. A decline leaves the child free to use raw results.
func (a *App) prepareSubagentReaderConsent() {
	if a.Cfg.EffectiveReaderSubagents() && a.EffectiveReaderModel() != "" &&
		(a.EffectiveReaderEndpoint() != "" || a.EffectiveReaderBackend() != "") {
		_ = a.roleConsentOK("reader")
	}
}

// isConfiguredEndpointTarget checks if the target endpoint name or baseURL matches
// any endpoint explicitly defined in the user's Cfg.Endpoints.
func (a *App) isConfiguredEndpointTarget(name, targetURL string) bool {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if name != "" {
		if _, ok := a.Cfg.Endpoints[name]; ok {
			return true
		}
	}
	if targetURL == "" {
		return false
	}
	u, err := url.Parse(targetURL)
	if err != nil || u.Host == "" {
		return false
	}
	targetHost := strings.ToLower(u.Host)
	for _, ep := range a.Cfg.Endpoints {
		if epURL, err := url.Parse(ep.BaseURL); err == nil && epURL.Host != "" {
			if strings.ToLower(epURL.Host) == targetHost {
				return true
			}
		}
	}
	return false
}

// isConfiguredEgressDetail checks if an external_backend confirmation detail mentions
// any configured endpoint name or host, or Mashūra provider.
func (a *App) isConfiguredEgressDetail(detail string) bool {
	if detail == "" {
		return false
	}
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	for name, ep := range a.Cfg.Endpoints {
		if strings.Contains(detail, fmt.Sprintf("%q", name)) {
			return true
		}
		if u, err := url.Parse(ep.BaseURL); err == nil && u.Host != "" {
			if strings.Contains(strings.ToLower(detail), strings.ToLower(u.Host)) {
				return true
			}
		}
	}
	if strings.Contains(detail, `"openrouter"`) || strings.Contains(detail, `"google"`) {
		if a.Cfg.Mashura != nil {
			return true
		}
	}
	return false
}
