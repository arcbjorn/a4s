package control

import (
	"fmt"
	"time"
)

// HSTS tells browsers to use a host over HTTPS only, for as long as MaxAge after each
// answer (RFC 6797). A browser that was told so cannot be told otherwise by leaving the
// field out: that takes an answer with a MaxAge of zero.
type HSTS struct {
	// MaxAge is for how long a browser asks for this host over HTTPS only. Zero takes back
	// what was said before.
	MaxAge *Duration `json:"max_age"`
	// IncludeSubdomains extends it to every name below the host, whoever serves it.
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
