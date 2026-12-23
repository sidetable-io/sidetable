// Package auth finds Google Cloud credentials the same way the official
// client libraries do (Application Default Credentials), without pulling in
// the full Google SDK. Supported sources, in order:
//
//  1. GOOGLE_OAUTH_ACCESS_TOKEN environment variable (a ready access token)
//  2. GOOGLE_APPLICATION_CREDENTIALS, or the gcloud ADC file created by
//     `gcloud auth application-default login`. Supported types:
//     authorized_user, service_account, impersonated_service_account
//  3. The metadata server (Cloud Shell, Compute Engine, Cloud Run, GKE)
//  4. `gcloud auth print-access-token` as a last resort
//
// Tokens are requested with the read-only cloud-platform scope wherever the
// credential type allows choosing a scope.
package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ReadOnlyScope is the only OAuth scope sidetable ever asks for.
const ReadOnlyScope = "https://www.googleapis.com/auth/cloud-platform.read-only"

const defaultTokenURL = "https://oauth2.googleapis.com/token"

// Token is an OAuth2 access token.
type Token struct {
	AccessToken string
	Expiry      time.Time
}

func (t *Token) valid() bool {
	return t != nil && t.AccessToken != "" && (t.Expiry.IsZero() || time.Until(t.Expiry) > time.Minute)
}

// Source returns access tokens, refreshing them when they expire.
type Source struct {
	// Description says where the credentials came from, for the log.
	Description string
	// QuotaProject is sent as x-goog-user-project when set. User credentials
	// need it for some APIs (for example Cloud Monitoring).
	QuotaProject string

	mu    sync.Mutex
	tok   *Token
	fetch func(ctx context.Context) (*Token, error)
}

// Token returns a valid access token.
func (s *Source) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok.valid() {
		return s.tok.AccessToken, nil
	}
	t, err := s.fetch(ctx)
	if err != nil {
		return "", err
	}
	s.tok = t
	return t.AccessToken, nil
}

// Find locates credentials. httpClient is used for token requests.
func Find(ctx context.Context, httpClient *http.Client) (*Source, error) {
	if tok := os.Getenv("GOOGLE_OAUTH_ACCESS_TOKEN"); tok != "" {
		return &Source{
			Description: "access token from GOOGLE_OAUTH_ACCESS_TOKEN",
			fetch: func(context.Context) (*Token, error) {
				return &Token{AccessToken: tok, Expiry: time.Now().Add(time.Hour)}, nil
			},
		}, nil
	}

	path := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	if path == "" {
		if p := wellKnownADCPath(); p != "" {
			if _, err := os.Stat(p); err == nil {
				path = p
			}
		}
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading credentials file %s: %w", path, err)
		}
		src, err := fromJSON(data, httpClient)
		if err != nil {
			return nil, fmt.Errorf("credentials file %s: %w", path, err)
		}
		src.Description += " (" + path + ")"
		return src, nil
	}

	if onMetadataServer(ctx, httpClient) {
		return metadataSource(httpClient), nil
	}

	if gcloud, err := exec.LookPath("gcloud"); err == nil {
		return &Source{
			Description: "gcloud auth print-access-token",
			fetch: func(ctx context.Context) (*Token, error) {
				out, err := exec.CommandContext(ctx, gcloud, "auth", "print-access-token").Output()
				if err != nil {
					return nil, fmt.Errorf("gcloud auth print-access-token: %w", err)
				}
				// gcloud tokens last one hour; refresh a little earlier.
				return &Token{AccessToken: strings.TrimSpace(string(out)), Expiry: time.Now().Add(50 * time.Minute)}, nil
			},
		}, nil
	}

	return nil, errors.New("no Google Cloud credentials found; run `gcloud auth application-default login` " +
		"or set GOOGLE_APPLICATION_CREDENTIALS")
}

func wellKnownADCPath() string {
	if runtime.GOOS == "windows" {
		if appData := os.Getenv("APPDATA"); appData != "" {
			return filepath.Join(appData, "gcloud", "application_default_credentials.json")
		}
		return ""
	}
	if cfg := os.Getenv("CLOUDSDK_CONFIG"); cfg != "" {
		return filepath.Join(cfg, "application_default_credentials.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
}

type credFile struct {
	Type string `json:"type"`

	// authorized_user
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	QuotaProject string `json:"quota_project_id"`

	// service_account
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	PrivateKeyID string `json:"private_key_id"`
	TokenURI     string `json:"token_uri"`

	// impersonated_service_account
	ImpersonationURL  string          `json:"service_account_impersonation_url"`
	SourceCredentials json.RawMessage `json:"source_credentials"`
}

func fromJSON(data []byte, hc *http.Client) (*Source, error) {
	var f credFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parsing: %w", err)
	}
	switch f.Type {
	case "authorized_user":
		if f.RefreshToken == "" {
			return nil, errors.New("authorized_user credentials without refresh_token")
		}
		return &Source{
			Description:  "user credentials (gcloud application-default login)",
			QuotaProject: f.QuotaProject,
			fetch: func(ctx context.Context) (*Token, error) {
				return postToken(ctx, hc, defaultTokenURL, url.Values{
					"grant_type":    {"refresh_token"},
					"client_id":     {f.ClientID},
					"client_secret": {f.ClientSecret},
					"refresh_token": {f.RefreshToken},
				})
			},
		}, nil

	case "service_account":
		key, err := parseRSAKey(f.PrivateKey)
		if err != nil {
			return nil, err
		}
		tokenURL := f.TokenURI
		if tokenURL == "" {
			tokenURL = defaultTokenURL
		}
		return &Source{
			Description:  "service account " + f.ClientEmail,
			QuotaProject: f.QuotaProject,
			fetch: func(ctx context.Context) (*Token, error) {
				assertion, err := signJWT(key, f.PrivateKeyID, map[string]any{
					"iss":   f.ClientEmail,
					"scope": ReadOnlyScope,
					"aud":   tokenURL,
					"iat":   time.Now().Unix(),
					"exp":   time.Now().Add(time.Hour).Unix(),
				})
				if err != nil {
					return nil, err
				}
				return postToken(ctx, hc, tokenURL, url.Values{
					"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
					"assertion":  {assertion},
				})
			},
		}, nil

	case "impersonated_service_account":
		if f.ImpersonationURL == "" || len(f.SourceCredentials) == 0 {
			return nil, errors.New("impersonated_service_account credentials are incomplete")
		}
		inner, err := fromJSON(f.SourceCredentials, hc)
		if err != nil {
			return nil, fmt.Errorf("source credentials: %w", err)
		}
		target := f.ImpersonationURL
		if i := strings.LastIndex(target, "/serviceAccounts/"); i >= 0 {
			target = strings.TrimSuffix(target[i+len("/serviceAccounts/"):], ":generateAccessToken")
		}
		return &Source{
			Description:  "impersonating " + target,
			QuotaProject: f.QuotaProject,
			fetch: func(ctx context.Context) (*Token, error) {
				return impersonate(ctx, hc, inner, f.ImpersonationURL)
			},
		}, nil

	case "external_account", "external_account_authorized_user":
		return nil, fmt.Errorf("credential type %q is not supported directly; "+
			"unset GOOGLE_APPLICATION_CREDENTIALS to fall back to gcloud", f.Type)
	default:
		return nil, fmt.Errorf("unknown credential type %q", f.Type)
	}
}

func postToken(ctx context.Context, hc *http.Client, tokenURL string, form url.Values) (*Token, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token request failed (%s): %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var r struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("token response: %w", err)
	}
	if r.AccessToken == "" {
		return nil, errors.New("token response without access_token")
	}
	return &Token{AccessToken: r.AccessToken, Expiry: time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)}, nil
}

func impersonate(ctx context.Context, hc *http.Client, src *Source, impersonationURL string) (*Token, error) {
	srcTok, err := src.Token(ctx)
	if err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(map[string]any{"scope": []string{ReadOnlyScope}, "lifetime": "3600s"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, impersonationURL, strings.NewReader(string(payload)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+srcTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("impersonation request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("impersonation failed (%s): %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var r struct {
		AccessToken string    `json:"accessToken"`
		ExpireTime  time.Time `json:"expireTime"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("impersonation response: %w", err)
	}
	return &Token{AccessToken: r.AccessToken, Expiry: r.ExpireTime}, nil
}

func parseRSAKey(pemKey string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil {
		return nil, errors.New("service account private_key is not PEM")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, errors.New("service account key is not RSA")
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

func signJWT(key *rsa.PrivateKey, keyID string, claims map[string]any) (string, error) {
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	if keyID != "" {
		header["kid"] = keyID
	}
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(h) + "." + enc.EncodeToString(c)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

func metadataHost() string {
	if h := os.Getenv("GCE_METADATA_HOST"); h != "" {
		return h
	}
	return "169.254.169.254"
}

func onMetadataServer(ctx context.Context, hc *http.Client) bool {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+metadataHost()+"/computeMetadata/v1/", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Metadata-Flavor", "Google")
	// The metadata server must never go through a proxy.
	direct := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := direct.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.Header.Get("Metadata-Flavor") == "Google"
}

func metadataSource(_ *http.Client) *Source {
	direct := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}
	return &Source{
		Description: "metadata server (Cloud Shell / Compute Engine)",
		fetch: func(ctx context.Context) (*Token, error) {
			// The scopes of the attached service account apply; not every
			// environment accepts a scopes parameter here.
			u := "http://" + metadataHost() + "/computeMetadata/v1/instance/service-accounts/default/token"
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Metadata-Flavor", "Google")
			resp, err := direct.Do(req)
			if err != nil {
				return nil, fmt.Errorf("metadata token: %w", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("metadata token (%s): %s", resp.Status, strings.TrimSpace(string(body)))
			}
			var r struct {
				AccessToken string `json:"access_token"`
				ExpiresIn   int64  `json:"expires_in"`
			}
			if err := json.Unmarshal(body, &r); err != nil {
				return nil, err
			}
			return &Token{AccessToken: r.AccessToken, Expiry: time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)}, nil
		},
	}
}

// Static returns a Source that always returns tok. Useful for tests.
func Static(tok string) *Source {
	return &Source{
		Description: "static token",
		fetch: func(context.Context) (*Token, error) {
			return &Token{AccessToken: tok, Expiry: time.Now().Add(time.Hour)}, nil
		},
	}
}
