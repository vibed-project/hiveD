package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
)

// loginPath is where a Keeper with OIDC on says how to sign in (api.LoginPath).
const loginPath = "/.well-known/hived-login.json"

// loginInfo is what the Keeper publishes at loginPath.
type loginInfo struct {
	Issuer   string   `json:"issuer"`
	ClientID string   `json:"client_id"`
	Audience string   `json:"audience"`
	Scopes   []string `json:"scopes"`
}

// login is one signed-in Keeper in the credentials file.
type login struct {
	loginInfo
	// Token is what is sent: the ID token when the Keeper's audience is the
	// client, else the access token.
	Token        string    `json:"token"`
	Expiry       time.Time `json:"expiry"`
	RefreshToken string    `json:"refresh_token,omitempty"`
}

func (l login) useIDToken() bool { return l.Audience == "" || l.Audience == l.ClientID }

// credentialsPath is where sign-ins are kept, one per Keeper URL. Tests set it.
var credentialsPath = func() (string, error) {
	if p := os.Getenv("HIVED_CREDENTIALS_FILE"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("login: no config directory: %w", err)
	}
	return filepath.Join(dir, "hived", "credentials.json"), nil
}

var credentialsMu sync.Mutex

func readLogins() (map[string]login, error) {
	path, err := credentialsPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path) //nolint:gosec // the user's own credentials file, by design
	if errors.Is(err, os.ErrNotExist) {
		return map[string]login{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("login: read %s: %w", path, err)
	}
	out := map[string]login{}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("login: %s is not valid: %w", path, err)
	}
	return out, nil
}

func writeLogins(all map[string]login) error {
	path, err := credentialsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	// The file holds the user's own tokens, written 0600 in a 0700 directory.
	b, err := json.MarshalIndent(all, "", "  ") //nolint:gosec // see above
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("login: write %s: %w", path, err)
	}
	return os.Rename(tmp, path)
}

// serverKey names a Keeper in the credentials file.
func serverKey(server string) string { return strings.TrimRight(server, "/") }

func newLoginCmd() *cobra.Command {
	var over loginInfo
	var scopes string
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Sign in to the Keeper with the deployment's OIDC identity provider.",
		Long: "Sign in with the OAuth 2.0 device flow at the issuer the Keeper publishes, and keep the\n" +
			"token for this --server. Later commands send it unless --token is given. The Keeper\n" +
			"grants the Colony that its Colonies claim names. Operator tokens from\n" +
			"`hived-keeper token issue` still work with --token, for automation.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info, err := keeperLoginInfo(cmd.Context())
			if err != nil {
				return err
			}
			if over.Issuer != "" {
				info.Issuer = over.Issuer
			}
			if over.ClientID != "" {
				info.ClientID = over.ClientID
			}
			if over.Audience != "" {
				info.Audience = over.Audience
			}
			if scopes != "" {
				info.Scopes = strings.Split(scopes, ",")
			}
			if info.Issuer == "" || info.ClientID == "" {
				return errors.New("login: the Keeper publishes no sign-in; give --issuer and --client-id")
			}
			l, err := deviceLogin(cmd.Context(), info, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			credentialsMu.Lock()
			defer credentialsMu.Unlock()
			all, err := readLogins()
			if err != nil {
				return err
			}
			all[serverKey(flags.server)] = l
			if err := writeLogins(all); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Signed in to %s as %s (%s).\n", serverKey(flags.server), subjectOf(l.Token), l.Issuer)
			return err
		},
	}
	cmd.Flags().StringVar(&over.Issuer, "issuer", "", "OIDC issuer URL (default: what the Keeper publishes)")
	cmd.Flags().StringVar(&over.ClientID, "client-id", "", "OAuth client ID (default: what the Keeper publishes)")
	cmd.Flags().StringVar(&over.Audience, "audience", "", "audience the Keeper expects (default: what the Keeper publishes)")
	cmd.Flags().StringVar(&scopes, "scopes", "", "comma-separated scopes (default: what the Keeper publishes)")
	return cmd
}

func newLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Forget the sign-in for this --server.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			credentialsMu.Lock()
			defer credentialsMu.Unlock()
			all, err := readLogins()
			if err != nil {
				return err
			}
			if _, ok := all[serverKey(flags.server)]; !ok {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Not signed in to %s.\n", serverKey(flags.server))
				return err
			}
			delete(all, serverKey(flags.server))
			if err := writeLogins(all); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Signed out of %s.\n", serverKey(flags.server))
			return err
		},
	}
}

// keeperLoginInfo reads what the Keeper publishes; a Keeper without OIDC
// publishes nothing, which is not an error here.
func keeperLoginInfo(ctx context.Context) (loginInfo, error) {
	ctx, cancel := commandContext(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serverKey(flags.server)+loginPath, nil)
	if err != nil {
		return loginInfo{}, err
	}
	res, err := httpClient().Do(req)
	if err != nil {
		return loginInfo{}, fmt.Errorf("login: ask the Keeper how to sign in: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusNotFound {
		return loginInfo{}, nil
	}
	if res.StatusCode != http.StatusOK {
		return loginInfo{}, fmt.Errorf("login: the Keeper answered %s at %s", res.Status, loginPath)
	}
	var info loginInfo
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&info); err != nil {
		return loginInfo{}, fmt.Errorf("login: the Keeper's sign-in details: %w", err)
	}
	return info, nil
}

func oauthConfig(ctx context.Context, info loginInfo) (*oauth2.Config, error) {
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, httpClient()), info.Issuer)
	if err != nil {
		return nil, fmt.Errorf("login: %w", err)
	}
	return &oauth2.Config{ClientID: info.ClientID, Endpoint: p.Endpoint(), Scopes: info.Scopes}, nil
}

func audienceOpts(info loginInfo) []oauth2.AuthCodeOption {
	if info.Audience == "" || info.Audience == info.ClientID {
		return nil
	}
	return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("audience", info.Audience)}
}

// deviceLogin runs the device authorization grant (RFC 8628).
func deviceLogin(ctx context.Context, info loginInfo, prompt io.Writer) (login, error) {
	conf, err := oauthConfig(ctx, info)
	if err != nil {
		return login{}, err
	}
	if conf.Endpoint.DeviceAuthURL == "" {
		return login{}, fmt.Errorf("login: the issuer %s offers no device authorization", info.Issuer)
	}
	octx := context.WithValue(ctx, oauth2.HTTPClient, httpClient())
	da, err := conf.DeviceAuth(octx, audienceOpts(info)...)
	if err != nil {
		return login{}, fmt.Errorf("login: start device authorization: %w", err)
	}
	where := da.VerificationURIComplete
	if where == "" {
		where = da.VerificationURI
	}
	_, _ = fmt.Fprintf(prompt, "Open %s and enter the code %s\nWaiting for you to sign in...\n", where, da.UserCode)
	tok, err := conf.DeviceAccessToken(octx, da, audienceOpts(info)...)
	if err != nil {
		return login{}, fmt.Errorf("login: %w", err)
	}
	return fromToken(info, tok, "")
}

// fromToken keeps the bearer the Keeper expects from an OAuth response.
func fromToken(info loginInfo, tok *oauth2.Token, oldRefresh string) (login, error) {
	l := login{loginInfo: info, RefreshToken: tok.RefreshToken}
	if l.RefreshToken == "" {
		l.RefreshToken = oldRefresh
	}
	if l.useIDToken() {
		id, _ := tok.Extra("id_token").(string)
		if id == "" {
			return login{}, errors.New("login: the issuer returned no ID token; is the openid scope asked for?")
		}
		l.Token = id
		l.Expiry = expiryOf(id)
	} else {
		l.Token = tok.AccessToken
		l.Expiry = tok.Expiry
		if exp := expiryOf(tok.AccessToken); !exp.IsZero() {
			l.Expiry = exp
		}
	}
	return l, nil
}

// jwtClaims reads a JWT's payload without verifying it. The CLI only uses it
// to know when to refresh and whom to greet; the Keeper verifies.
func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var c map[string]any
	if json.Unmarshal(b, &c) != nil {
		return nil
	}
	return c
}

func expiryOf(token string) time.Time {
	if exp, ok := jwtClaims(token)["exp"].(float64); ok {
		return time.Unix(int64(exp), 0)
	}
	return time.Time{}
}

func subjectOf(token string) string {
	if sub, ok := jwtClaims(token)["sub"].(string); ok {
		return sub
	}
	return "unknown"
}

// refreshMargin refreshes a token this long before it expires.
const refreshMargin = 30 * time.Second

// signedInToken returns the bearer kept for --server, refreshing it when it
// is about to expire. It returns "" when there is no sign-in.
func signedInToken(ctx context.Context) (string, error) {
	credentialsMu.Lock()
	defer credentialsMu.Unlock()
	all, err := readLogins()
	if err != nil {
		return "", err
	}
	key := serverKey(flags.server)
	l, ok := all[key]
	if !ok {
		return "", nil
	}
	if l.Expiry.IsZero() || time.Until(l.Expiry) > refreshMargin {
		return l.Token, nil
	}
	if l.RefreshToken == "" {
		return "", fmt.Errorf("login: the sign-in to %s has expired; run hived login", key)
	}
	conf, err := oauthConfig(ctx, l.loginInfo)
	if err != nil {
		return "", err
	}
	octx := context.WithValue(ctx, oauth2.HTTPClient, httpClient())
	tok, err := conf.TokenSource(octx, &oauth2.Token{RefreshToken: l.RefreshToken, Expiry: time.Unix(1, 0)}).Token()
	if err != nil {
		return "", fmt.Errorf("login: the sign-in to %s has expired and could not be renewed (%w); run hived login", key, err)
	}
	next, err := fromToken(l.loginInfo, tok, l.RefreshToken)
	if err != nil {
		return "", err
	}
	all[key] = next
	if err := writeLogins(all); err != nil {
		return "", err
	}
	return next.Token, nil
}
