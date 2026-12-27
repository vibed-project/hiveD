package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/vibed-project/hiveD/internal/config"
	"github.com/vibed-project/hiveD/internal/identity"
)

// newVerifier picks how serve authenticates requests. It fails when nothing is
// configured, so a Keeper is never open by accident, and when both modes are,
// so a configured key never looks like protection that is not there.
func newVerifier(cfg config.Config, logger *slog.Logger) (identity.Verifier, error) {
	if cfg.InsecureDevAuth {
		if cfg.SigningKeyFile != "" || cfg.TrustedKeysFile != "" || cfg.OIDCIssuer != "" {
			return nil, errors.New("HIVED_INSECURE_DEV_AUTH cannot be combined with signing or trusted keys or OIDC")
		}
		logger.Warn("INSECURE DEV AUTH IS ON: every request is accepted without a token; never expose this Keeper")
		return identity.InsecureDevVerifier{}, nil
	}
	if cfg.SigningKeyFile == "" {
		return nil, errors.New("no authentication configured: set HIVED_SIGNING_KEY_FILE " +
			"(create one with `hived-keeper key generate --out <file>`), " +
			"or for local development only set HIVED_INSECURE_DEV_AUTH=true")
	}
	key, err := identity.LoadSigningKey(cfg.SigningKeyFile)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(cfg.SigningKeyFile); err == nil && info.Mode().Perm()&0o007 != 0 {
		logger.Warn("signing key file is accessible to all users", "path", cfg.SigningKeyFile, "mode", info.Mode().Perm())
	}
	keys := []identity.PublicKey{key.Public()}
	if cfg.TrustedKeysFile != "" {
		more, err := identity.LoadPublicKeys(cfg.TrustedKeysFile)
		if err != nil {
			return nil, err
		}
		keys = append(keys, more...)
	}
	tv, err := identity.NewTokenVerifier(cfg.HiveName, keys...)
	if err != nil || cfg.OIDCIssuer == "" {
		return tv, err
	}
	ov, err := identity.NewOIDCVerifier(identity.OIDCConfig{
		Issuer: cfg.OIDCIssuer, Audience: cfg.OIDCAudience, ColoniesClaim: cfg.OIDCColoniesClaim,
	})
	if err != nil {
		return nil, err
	}
	logger.Info("operator sign-in with OIDC is on", "issuer", cfg.OIDCIssuer, "audience", cfg.OIDCAudience, "colonies_claim", cfg.OIDCColoniesClaim)
	return identity.Verifiers{Keeper: tv, OIDC: ov}, nil
}

const keyUsage = "usage: hived-keeper key generate --out <file>"

func runKey(args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "generate" {
		return errors.New(keyUsage)
	}
	fs := flag.NewFlagSet("key generate", flag.ContinueOnError)
	path := fs.String("out", "", "file to write the new secret key to; must not exist")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *path == "" || fs.NArg() != 0 {
		return errors.New(keyUsage)
	}
	key := identity.GenerateSigningKey()
	if err := key.WriteFile(*path); err != nil {
		return err
	}
	// Only public values are printed.
	_, err := fmt.Fprintf(out, "kid: %s\npublic key: %s\n", key.Public().ID, key.Public().Hex)
	return err
}

//nolint:gosec // a usage message, not a credential
const tokenUsage = "usage: hived-keeper token issue --subject <name> (--colony <name> | --all-colonies) [--ttl 8h, at most 168h]"

// runToken issues operator tokens only. Cell tokens come from the Scheduler.
// It reads the signing key directly, so whoever can run it holds the Keeper's
// full authority.
func runToken(args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "issue" {
		return errors.New(tokenUsage)
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("token issue", flag.ContinueOnError)
	var g identity.OperatorGrant
	fs.StringVar(&g.Subject, "subject", "", "who the token is for")
	fs.StringVar(&g.Colony, "colony", "", "the one Colony the token may manage")
	fs.BoolVar(&g.AllColonies, "all-colonies", false, "allow the token to manage every Colony in the hive")
	fs.DurationVar(&g.TTL, "ttl", identity.DefaultOperatorTTL, "token lifetime, at most 168h (7 days)")
	keyFile := fs.String("key", cfg.SigningKeyFile, "signing key file (default $HIVED_SIGNING_KEY_FILE)")
	hive := fs.String("hive", cfg.HiveName, "hive name; must match the Keeper (default $HIVED_HIVE_NAME)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *keyFile == "" || fs.NArg() != 0 {
		return errors.New(tokenUsage)
	}
	key, err := identity.LoadSigningKey(*keyFile)
	if err != nil {
		return err
	}
	token, err := identity.NewIssuer(*hive, key).Operator(g)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, token)
	return err
}
