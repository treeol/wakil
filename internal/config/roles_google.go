package config

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// LatLngConfig is a WGS84 latitude/longitude coordinate pair for Maps grounding.
type LatLngConfig struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// GoogleToolRoleConfig configures a lightweight Google native tool role
// (roles.search, roles.maps, roles.url_context). Model empty = off.
type GoogleToolRoleConfig struct {
	Model           string         `json:"model,omitempty"`
	Endpoint        string         `json:"endpoint,omitempty"`
	MaxTokens       *int           `json:"max_tokens,omitempty"`
	TimeoutSeconds  int            `json:"timeout_seconds,omitempty"`
	Reasoning       *ReasoningSpec `json:"reasoning,omitempty"`
	DefaultLocation *LatLngConfig  `json:"default_location,omitempty"`
}

func (r *GoogleToolRoleConfig) IsActive() bool { return r != nil && strings.TrimSpace(r.Model) != "" }

func (r *GoogleToolRoleConfig) EffectiveTimeout() time.Duration {
	if r == nil || r.TimeoutSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(r.TimeoutSeconds) * time.Second
}

func validateGoogleToolRoles(cfg *Config) error {
	roles := []struct {
		name string
		role *GoogleToolRoleConfig
	}{
		{"search", cfg.Roles.Search},
		{"maps", cfg.Roles.Maps},
		{"url_context", cfg.Roles.URLContext},
	}
	for _, entry := range roles {
		r := entry.role
		if r == nil {
			continue
		}
		r.Model = strings.TrimSpace(r.Model)
		r.Endpoint = strings.TrimSpace(r.Endpoint)
		if r.Endpoint == "" && strings.Contains(r.Model, ":") {
			if ep, m := SplitEndpointModel(*cfg, r.Model); ep != "" {
				r.Endpoint = ep
				r.Model = strings.TrimSpace(m)
			}
		}
		if r.TimeoutSeconds < 0 {
			return fmt.Errorf("roles.%s.timeout_seconds must be >= 0", entry.name)
		}
		if r.MaxTokens != nil && *r.MaxTokens <= 0 {
			return fmt.Errorf("roles.%s.max_tokens must be > 0", entry.name)
		}
		if r.Reasoning != nil {
			if err := validateReasoningSpec("roles."+entry.name+".reasoning", *r.Reasoning); err != nil {
				return err
			}
		}
		if loc := r.DefaultLocation; loc != nil {
			if math.IsNaN(loc.Lat) || math.IsInf(loc.Lat, 0) || loc.Lat < -90 || loc.Lat > 90 {
				return fmt.Errorf("roles.%s.default_location.lat must be in [-90, 90]", entry.name)
			}
			if math.IsNaN(loc.Lng) || math.IsInf(loc.Lng, 0) || loc.Lng < -180 || loc.Lng > 180 {
				return fmt.Errorf("roles.%s.default_location.lng must be in [-180, 180]", entry.name)
			}
		}
		if r.Endpoint != "" && r.Endpoint != "inherit" {
			ep, ok := cfg.Endpoints[r.Endpoint]
			if !ok {
				return fmt.Errorf("roles.%s.endpoint %q not found in endpoints block", entry.name, r.Endpoint)
			}
			if ep.Kind != EndpointKindGoogle {
				return fmt.Errorf("roles.%s.endpoint %q has kind %q; Google native tool roles require a kind \"google\" endpoint", entry.name, r.Endpoint, ep.Kind)
			}
		}
	}
	return nil
}
