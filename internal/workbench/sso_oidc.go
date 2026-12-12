package workbench

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	ssoDiscoveryTTL = time.Hour
	ssoJWKSTTL      = 15 * time.Minute
	ssoJWKSMaxAge   = time.Hour
	ssoJWKSMinRetry = 5 * time.Second
	ssoHTTPTimeout  = 10 * time.Second
	ssoBodyLimit    = 1 << 20
	ssoClockSkew    = 2 * time.Minute
)

var (
	errSSODiscovery = errors.New("无法读取单点登录元数据")
	errSSOToken     = errors.New("单点登录令牌交换失败")
	errSSOIDToken   = errors.New("单点登录身份令牌无效")
)

// ssoDiscovery mirrors the subset of the OIDC discovery document Cage needs.
type ssoDiscovery struct {
	Issuer                        string   `json:"issuer"`
	AuthorizationEndpoint         string   `json:"authorization_endpoint"`
	TokenEndpoint                 string   `json:"token_endpoint"`
	UserinfoEndpoint              string   `json:"userinfo_endpoint"`
	JWKSURI                       string   `json:"jwks_uri"`
	EndSessionEndpoint            string   `json:"end_session_endpoint"`
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported"`
	ScopesSupported               []string `json:"scopes_supported"`
}

type ssoJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type ssoJWKS struct {
	Keys []ssoJWK `json:"keys"`
}

type ssoTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresIn    int64  `json:"expires_in,omitempty"`
}

// ssoOIDC implements the OIDC Authorization Code + PKCE client used by the
// trusted server. Discovery and JWKS documents are cached and refreshed when a
// new signing key appears, so an IdP key rotation does not require a restart.
type ssoOIDC struct {
	config     ssoConfig
	client     *http.Client
	now        func() time.Time
	mu         sync.Mutex
	discovery  ssoDiscovery
	discovered time.Time
	refreshing chan struct{}
	retryAfter time.Time
	jwks       map[string]*rsa.PublicKey
	jwksAt     time.Time
}

func newSSOOIDC(config ssoConfig) *ssoOIDC {
	return &ssoOIDC{
		config: config,
		client: &http.Client{Transport: serviceHTTPTransport, Timeout: ssoHTTPTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		now:    time.Now,
	}
}

func (o *ssoOIDC) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// metadata returns a cached discovery document. A stale cache is still served
// when a refresh fails, so an IdP outage does not lock out active employees.
func (o *ssoOIDC) metadata(ctx context.Context) (ssoDiscovery, error) {
	o.mu.Lock()
	cached, fetched := o.discovery, o.discovered
	o.mu.Unlock()
	if cached.AuthorizationEndpoint != "" && o.clock().Sub(fetched) < ssoDiscoveryTTL {
		return cached, nil
	}
	document, err := o.fetchJSON(ctx, strings.TrimRight(o.config.issuer, "/")+"/.well-known/openid-configuration")
	if err != nil {
		if cached.AuthorizationEndpoint != "" {
			return cached, nil
		}
		return ssoDiscovery{}, errSSODiscovery
	}
	var discovery ssoDiscovery
	if json.Unmarshal(document, &discovery) != nil {
		if cached.AuthorizationEndpoint != "" {
			return cached, nil
		}
		return ssoDiscovery{}, errSSODiscovery
	}
	if err := o.validateDiscovery(discovery); err != nil {
		return ssoDiscovery{}, err
	}
	o.mu.Lock()
	o.discovery, o.discovered = discovery, o.clock()
	o.mu.Unlock()
	return discovery, nil
}

func (o *ssoOIDC) validateDiscovery(d ssoDiscovery) error {
	if d.Issuer != o.config.issuer {
		return fmt.Errorf("%w：issuer 不匹配", errSSODiscovery)
	}
	for _, endpoint := range []string{d.AuthorizationEndpoint, d.TokenEndpoint, d.JWKSURI} {
		parsed, err := url.Parse(endpoint)
		if err != nil || !safeSSOEndpoint(parsed) {
			return fmt.Errorf("%w：端点必须使用 HTTPS", errSSODiscovery)
		}
	}
	if d.UserinfoEndpoint != "" {
		if parsed, err := url.Parse(d.UserinfoEndpoint); err != nil || !safeSSOEndpoint(parsed) {
			return fmt.Errorf("%w：userinfo 端点必须使用 HTTPS", errSSODiscovery)
		}
	}
	// Cage always sends S256. Refuse a provider that explicitly only supports
	// the insecure "plain" method instead of silently downgrading.
	if len(d.CodeChallengeMethodsSupported) > 0 {
		hasS256 := false
		for _, method := range d.CodeChallengeMethodsSupported {
			if method == "S256" {
				hasS256 = true
			}
		}
		if !hasS256 {
			return fmt.Errorf("%w：不支持 PKCE S256", errSSODiscovery)
		}
	}
	return nil
}

func (o *ssoOIDC) authorizeURL(ctx context.Context, state, nonce, verifier, redirectURL string) (string, error) {
	discovery, err := o.metadata(ctx)
	if err != nil {
		return "", err
	}
	endpoint, err := url.Parse(discovery.AuthorizationEndpoint)
	if err != nil {
		return "", errSSODiscovery
	}
	challenge := ssoCodeChallenge(verifier)
	query := endpoint.Query()
	query.Set("response_type", "code")
	query.Set("client_id", o.config.clientID)
	query.Set("redirect_uri", redirectURL)
	query.Set("scope", strings.Join(o.config.scopes, " "))
	query.Set("state", state)
	query.Set("nonce", nonce)
	query.Set("code_challenge", challenge)
	query.Set("code_challenge_method", "S256")
	endpoint.RawQuery = query.Encode()
	return endpoint.String(), nil
}

func (o *ssoOIDC) exchangeCode(ctx context.Context, code, verifier, redirectURL string) (ssoTokenResponse, error) {
	discovery, err := o.metadata(ctx)
	if err != nil {
		return ssoTokenResponse{}, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURL)
	form.Set("client_id", o.config.clientID)
	form.Set("code_verifier", verifier)
	if o.config.clientSecret != "" {
		form.Set("client_secret", o.config.clientSecret)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, discovery.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return ssoTokenResponse{}, errSSOToken
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	response, err := o.client.Do(request)
	if err != nil {
		return ssoTokenResponse{}, errSSOToken
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, ssoBodyLimit))
	if err != nil || response.StatusCode != http.StatusOK {
		return ssoTokenResponse{}, errSSOToken
	}
	var tokens ssoTokenResponse
	if json.Unmarshal(body, &tokens) != nil || tokens.IDToken == "" {
		return ssoTokenResponse{}, errSSOToken
	}
	return tokens, nil
}

func (o *ssoOIDC) userinfo(ctx context.Context, accessToken string) (map[string]any, error) {
	discovery, err := o.metadata(ctx)
	if err != nil {
		return nil, err
	}
	if discovery.UserinfoEndpoint == "" {
		return nil, nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, discovery.UserinfoEndpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Accept", "application/json")
	response, err := o.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, ssoBodyLimit))
	if err != nil || response.StatusCode != http.StatusOK {
		return nil, errSSOIDToken
	}
	var claims map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&claims) != nil || claims == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errSSOIDToken
	}
	return claims, nil
}

// verifyIDToken validates the RS256 signature, issuer, audience, expiry,
// issued-at time and nonce before returning the claims. Any failure is a hard
// rejection; callers never fall back to unverified claims.
func (o *ssoOIDC) verifyIDToken(ctx context.Context, raw, nonce string) (map[string]any, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errSSOIDToken
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errSSOIDToken
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errSSOIDToken
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errSSOIDToken
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(headerBytes, &header) != nil || header.Alg != "RS256" || strings.TrimSpace(header.Kid) == "" {
		return nil, errSSOIDToken
	}
	key, err := o.verificationKey(ctx, header.Kid)
	if err != nil {
		return nil, errSSOIDToken
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) != nil {
		return nil, errSSOIDToken
	}
	decoder := json.NewDecoder(bytes.NewReader(claimsBytes))
	decoder.UseNumber()
	var claims map[string]any
	if decoder.Decode(&claims) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errSSOIDToken
	}
	if err := o.validateClaims(claims, nonce); err != nil {
		return nil, err
	}
	return claims, nil
}

func (o *ssoOIDC) validateClaims(claims map[string]any, nonce string) error {
	issuer, _ := claims["iss"].(string)
	if issuer != o.config.issuer {
		return fmt.Errorf("%w：issuer 不匹配", errSSOIDToken)
	}
	if !ssoAudienceContains(claims["aud"], o.config.clientID) {
		return fmt.Errorf("%w：audience 不匹配", errSSOIDToken)
	}
	audiences, _ := claims["aud"].([]any)
	if azp, present := claims["azp"]; (len(audiences) > 1 || present) && azp != o.config.clientID {
		return fmt.Errorf("%w：authorized party 不匹配", errSSOIDToken)
	}
	now := o.clock()
	exp, ok := ssoClaimTime(claims["exp"])
	if !ok || now.After(exp.Add(ssoClockSkew)) {
		return fmt.Errorf("%w：已过期", errSSOIDToken)
	}
	iat, ok := ssoClaimTime(claims["iat"])
	if !ok || iat.After(now.Add(ssoClockSkew)) {
		return fmt.Errorf("%w：签发时间无效", errSSOIDToken)
	}
	if raw, present := claims["nbf"]; present {
		if nbf, ok := ssoClaimTime(raw); !ok || now.Add(ssoClockSkew).Before(nbf) {
			return fmt.Errorf("%w：尚未生效", errSSOIDToken)
		}
	}
	gotNonce, _ := claims["nonce"].(string)
	if nonce == "" || subtle.ConstantTimeCompare([]byte(gotNonce), []byte(nonce)) != 1 {
		return fmt.Errorf("%w：nonce 不匹配", errSSOIDToken)
	}
	if subject, _ := claims["sub"].(string); strings.TrimSpace(subject) == "" {
		return fmt.Errorf("%w：缺少 subject", errSSOIDToken)
	}
	return nil
}

func ssoAudienceContains(audience any, clientID string) bool {
	switch value := audience.(type) {
	case string:
		return value == clientID
	case []any:
		found := false
		for _, item := range value {
			text, ok := item.(string)
			if !ok || text == "" {
				return false
			}
			found = found || text == clientID
		}
		return found
	}
	return false
}

func ssoClaimTime(value any) (time.Time, bool) {
	switch typed := value.(type) {
	case json.Number:
		seconds, err := typed.Int64()
		if err != nil || seconds <= 0 {
			return time.Time{}, false
		}
		return time.Unix(seconds, 0), true
	case float64:
		if typed <= 0 || typed >= math.MaxInt64 || typed != math.Trunc(typed) {
			return time.Time{}, false
		}
		return time.Unix(int64(typed), 0), true
	default:
		return time.Time{}, false
	}
}

func (o *ssoOIDC) verificationKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if strings.TrimSpace(kid) == "" {
		return nil, errSSOIDToken
	}
	for {
		o.mu.Lock()
		now := o.clock()
		key := o.jwks[kid]
		age := now.Sub(o.jwksAt)
		if key != nil && age < ssoJWKSTTL {
			o.mu.Unlock()
			return key, nil
		}
		if done := o.refreshing; done != nil {
			o.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-done:
				continue
			}
		}
		if now.Before(o.retryAfter) {
			o.mu.Unlock()
			if key != nil && age < ssoJWKSMaxAge {
				return key, nil
			}
			return nil, errSSOIDToken
		}
		o.refreshing = make(chan struct{})
		o.mu.Unlock()
		keys, err := o.fetchJWKS(ctx)
		o.mu.Lock()
		now = o.clock()
		if err == nil {
			o.jwks, o.jwksAt = keys, now
		} else if errors.Is(err, errSSOIDToken) {
			// A published but invalid key set cannot authorize even a cached key.
			o.jwks = nil
		}
		key = o.jwks[kid]
		if err != nil || key == nil {
			o.retryAfter = now.Add(ssoJWKSMinRetry)
		}
		if now.Sub(o.jwksAt) >= ssoJWKSMaxAge {
			key = nil
		}
		close(o.refreshing)
		o.refreshing = nil
		o.mu.Unlock()
		if key == nil {
			return nil, errSSOIDToken
		}
		return key, nil
	}
}

func (o *ssoOIDC) fetchJWKS(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	discovery, err := o.metadata(ctx)
	if err != nil {
		return nil, err
	}
	document, err := o.fetchJSON(ctx, discovery.JWKSURI)
	if err != nil {
		return nil, err
	}
	var set ssoJWKS
	if json.Unmarshal(document, &set) != nil {
		return nil, errSSOIDToken
	}
	keys := map[string]*rsa.PublicKey{}
	seen := map[string]bool{}
	for _, jwk := range set.Keys {
		if strings.TrimSpace(jwk.Kid) == "" {
			continue
		}
		if seen[jwk.Kid] {
			return nil, errSSOIDToken
		}
		seen[jwk.Kid] = true
		if (jwk.Use != "" && jwk.Use != "sig") || jwk.Kty != "RSA" || (jwk.Alg != "" && jwk.Alg != "RS256") {
			continue
		}
		key, err := parseSSORSAKey(jwk)
		if err != nil {
			continue
		}
		keys[jwk.Kid] = key
	}
	if len(keys) == 0 {
		return nil, errSSOIDToken
	}
	return keys, nil
}

func parseSSORSAKey(jwk ssoJWK) (*rsa.PublicKey, error) {
	if jwk.N == "" || jwk.E == "" {
		return nil, errors.New("缺少 RSA 参数")
	}
	modulus, err := base64.RawURLEncoding.DecodeString(jwk.N)
	if err != nil {
		return nil, err
	}
	exponentBytes, err := base64.RawURLEncoding.DecodeString(jwk.E)
	if err != nil {
		return nil, err
	}
	exponent := 0
	for _, b := range exponentBytes {
		exponent = exponent<<8 | int(b)
	}
	if len(modulus) == 0 || exponent < 2 {
		return nil, errors.New("RSA 参数无效")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: exponent}, nil
}

func (o *ssoOIDC) fetchJSON(ctx context.Context, endpoint string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	response, err := o.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", response.StatusCode)
	}
	return io.ReadAll(io.LimitReader(response.Body, ssoBodyLimit))
}
