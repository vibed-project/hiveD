package main

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/vibed-project/hiveD/internal/api"
	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/spiffe"
)

// startSPIFFE takes the Keeper's SVID from the Workload API when SPIFFE is
// configured, and returns nil when it is not: the default changes nothing.
func startSPIFFE(ctx context.Context, cfg config.Config, logger *slog.Logger) (*spiffe.Identity, error) {
	if cfg.SPIFFETrustDomain == "" {
		return nil, nil
	}
	sc := spiffe.Config{TrustDomain: cfg.SPIFFETrustDomain, Socket: cfg.SPIFFESocket, ID: cfg.SPIFFEID}
	if cfg.SPIFFEPeersFile != "" {
		peers, err := spiffe.LoadPeers(cfg.SPIFFEPeersFile)
		if err != nil {
			return nil, err
		}
		sc.Peers = peers
	}
	id, err := spiffe.Start(ctx, sc, cfg.HiveName)
	if err != nil {
		return nil, err
	}
	logger.Info("SPIFFE workload identity is on", "id", id.ID().String(), "peers", len(sc.Peers))
	if len(sc.Peers) == 0 {
		logger.Warn("SPIFFE is on but HIVED_SPIFFE_PEERS_FILE lists no peers: nothing is called over mTLS")
	}
	return id, nil
}

// useSPIFFE makes the Keeper's outbound clients (the Tool Broker, the Model
// Gateway's providers and the vibeD Executor) call the listed peers over
// mTLS with the Keeper's SVID. Cells are given nothing.
func (p *schedulingPlan) useSPIFFE(id *spiffe.Identity) {
	p.spiffe = id
	if p.memory != nil && p.memory.layout.ServerID != "" && p.memory.layout.CA == nil {
		// Cells check mindD's SVID against the Keeper's current bundle for
		// mindD's trust domain, which rotates with the Workload API.
		serverID := p.memory.layout.ServerID
		p.memory.layout.CA = func() (string, error) { return id.BundlePEM(serverID) }
	}
	if p.models != nil {
		for _, prov := range p.models.config.Providers {
			if w, ok := prov.(interface {
				WrapTransport(func(http.RoundTripper) http.RoundTripper)
			}); ok {
				w.WrapTransport(id.RoundTripper)
			}
		}
	}
	if p.executor == executorVibed {
		next := http.DefaultTransport
		if p.vibed.HTTPClient != nil && p.vibed.HTTPClient.Transport != nil {
			next = p.vibed.HTTPClient.Transport
		}
		p.vibed.HTTPClient = &http.Client{Transport: id.RoundTripper(next)}
	}
}

// spiffeBundle serves the Keeper's token keys as a SPIFFE bundle.
func spiffeBundle(v identity.Verifier, started time.Time) api.Option {
	pub, _ := v.(interface{ PublicKeys() []identity.PublicKey })
	return api.WithWellKnown(spiffe.BundlePath, func(w http.ResponseWriter, _ *http.Request) {
		if pub == nil {
			http.NotFound(w, nil)
			return
		}
		doc, err := spiffe.Bundle(pub.PublicKeys(), uint64(started.Unix())) //nolint:gosec // a Unix time after 1970
		if err != nil {
			http.Error(w, "no bundle", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(doc)
	})
}
