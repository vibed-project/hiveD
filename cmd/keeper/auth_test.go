package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/identity"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestNewVerifier_Modes(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "k")
	if err := identity.GenerateSigningKey().WriteFile(keyFile); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		cfg      config.Config
		wantErr  bool
		wantDev  bool
		wantOIDC bool
	}{
		{name: "nothing configured", cfg: config.Config{HiveName: "h"}, wantErr: true},
		{name: "explicit dev auth", cfg: config.Config{HiveName: "h", InsecureDevAuth: true}, wantDev: true},
		{name: "signing key", cfg: config.Config{HiveName: "h", SigningKeyFile: keyFile}},
		{name: "dev auth with key", cfg: config.Config{HiveName: "h", InsecureDevAuth: true, SigningKeyFile: keyFile}, wantErr: true},
		{name: "missing key file", cfg: config.Config{HiveName: "h", SigningKeyFile: keyFile + ".none"}, wantErr: true},
		{name: "missing trusted file", cfg: config.Config{HiveName: "h", SigningKeyFile: keyFile, TrustedKeysFile: keyFile + ".none"}, wantErr: true},
		{name: "OIDC", cfg: config.Config{HiveName: "h", SigningKeyFile: keyFile, OIDCIssuer: "https://id.example.com", OIDCAudience: "hived-cli"}, wantOIDC: true},
		{name: "OIDC without a signing key", cfg: config.Config{HiveName: "h", OIDCIssuer: "https://id.example.com", OIDCAudience: "hived-cli"}, wantErr: true},
		{name: "OIDC with dev auth", cfg: config.Config{HiveName: "h", InsecureDevAuth: true, OIDCIssuer: "https://id.example.com", OIDCAudience: "hived-cli"}, wantErr: true},
		{name: "OIDC over plain http", cfg: config.Config{HiveName: "h", SigningKeyFile: keyFile, OIDCIssuer: "http://id.example.com", OIDCAudience: "hived-cli"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := newVerifier(tc.cfg, quiet)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if _, isDev := v.(identity.InsecureDevVerifier); isDev != tc.wantDev {
				t.Fatalf("verifier = %T, wantDev %v", v, tc.wantDev)
			}
			// Without OIDC the Keeper verifies only its own tokens, as before.
			if _, isOIDC := v.(identity.Verifiers); isOIDC != tc.wantOIDC {
				t.Fatalf("verifier = %T, wantOIDC %v", v, tc.wantOIDC)
			}
		})
	}
}

func TestDevAuthIsOffByDefault(t *testing.T) {
	t.Setenv("HIVED_INSECURE_DEV_AUTH", "")
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.InsecureDevAuth {
		t.Fatal("insecure dev auth is on by default")
	}
}

func TestKeyGenerateThenIssue(t *testing.T) {
	for _, k := range []string{"HIVED_SIGNING_KEY_FILE", "HIVED_HIVE_NAME", "HIVED_INSECURE_DEV_AUTH", "HIVED_TRUSTED_KEYS_FILE"} {
		t.Setenv(k, "")
	}
	keyFile := filepath.Join(t.TempDir(), "k")
	var keyOut bytes.Buffer
	if err := runKey([]string{"generate", "--out", keyFile}, &keyOut); err != nil {
		t.Fatalf("key generate: %v", err)
	}
	secret, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(keyOut.String(), strings.TrimSpace(string(secret))) {
		t.Fatal("key generate printed the secret key")
	}

	t.Setenv("HIVED_SIGNING_KEY_FILE", keyFile)
	var tokenOut bytes.Buffer
	if err := runToken([]string{"issue", "--subject", "alice", "--colony", "acme"}, &tokenOut); err != nil {
		t.Fatalf("token issue: %v", err)
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	v, err := newVerifier(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	p, err := v.Verify(context.Background(), strings.TrimSpace(tokenOut.String()))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	want := identity.Principal{Kind: identity.KindOperator, Subject: "alice", Colony: "acme"}
	if p.ExpiresAt.IsZero() {
		t.Fatal("principal has no expiry")
	}
	p.ExpiresAt = time.Time{}
	if p != want {
		t.Fatalf("Principal = %+v, want %+v", p, want)
	}

	// Whole-hive access is never the default.
	if err := runToken([]string{"issue", "--subject", "alice"}, io.Discard); err == nil {
		t.Fatal("issued a token with neither --colony nor --all-colonies")
	}
}
