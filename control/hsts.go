package control

import (
	"fmt"
	"time"
)

// HSTS tells browsers to use only HTTPS for a host (RFC 6797). Browsers keep the rule after
// the field is removed. To revoke it, set `max_age` to `0s`.
type HSTS struct {
	// Required. Time that browsers keep the rule after each response, from `0s`, which
	// revokes it, to `17520h` (two years).
	MaxAge *Duration `json:"max_age"`
	// Extends the rule to all names below the host, including those that a4s does not serve.
	// Default: `false`.
	IncludeSubdomains bool `json:"include_subdomains,omitempty"`
}

// maxHSTS is twice what browsers ask of the hosts they know without a visit. More is
// more likely a mistake, and one that visitors would keep.
const maxHSTS = 2 * 365 * 24 * time.Hour

// Header is the value of Strict-Transport-Security.
func (h HSTS) Header() string {
	value := fmt.Sprintf("max-age=%d", int64(h.MaxAge.Duration()/time.Second))
	if h.IncludeSubdomains {
		value += "; includeSubDomains"
	}
	return value
}

func (h HSTS) validate(port int) error {
	if h.MaxAge == nil {
		return fmt.Errorf("route hsts needs a max_age")
	}
	if age := h.MaxAge.Duration(); age < 0 || age > maxHSTS || age%time.Second != 0 {
		return fmt.Errorf("route hsts max_age must be whole seconds, from 0s to %s", maxHSTS)
	}
	if port == plainPort {
		return fmt.Errorf("route hsts needs HTTPS, and port %d has none", plainPort)
	}
	return nil
}

// plainPort is the one port that gateways serve without TLS.
const plainPort = 80
