package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/vibed-project/hiveD/internal/authz"
	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/spiffe"
)

// newAuthorizer returns the PDP-backed Authorizer when HIVED_PDP_URL is set,
// and nil otherwise: then the Broker and the Gateway decide with Policies
// alone (authz.Local) and make no authorization call over the network.
func newAuthorizer(cfg config.Config, svid *spiffe.Identity, logger *slog.Logger) (authz.Authorizer, error) {
	if cfg.PDPURL == "" {
		return nil, nil
	}
	pc := authz.PDPConfig{URL: cfg.PDPURL, Name: cfg.PDPName, Timeout: cfg.PDPTimeout, CacheTTL: cfg.PDPCacheTTL}
	if cfg.PDPTokenFile != "" {
		b, err := os.ReadFile(cfg.PDPTokenFile) //nolint:gosec // the operator's own configuration
		if err != nil {
			return nil, fmt.Errorf("HIVED_PDP_TOKEN_FILE: %w", err)
		}
		if pc.Token = strings.TrimSpace(string(b)); pc.Token == "" {
			return nil, errors.New("HIVED_PDP_TOKEN_FILE is empty")
		}
	}
	if svid != nil {
		// A PDP listed as a SPIFFE peer is asked over mTLS.
		pc.Transport = svid.RoundTripper(http.DefaultTransport)
	}
	n, err := authz.NewNarrowed(pc, logger)
	if err != nil {
		return nil, fmt.Errorf("HIVED_PDP_URL: %w", err)
	}
	logger.Info("a central PDP narrows tool and model decisions", "pdp", n.By(), "url", cfg.PDPURL,
		"timeout", pc.Timeout, "cache_ttl", pc.CacheTTL)
	return n, nil
}
