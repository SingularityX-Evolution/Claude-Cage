package workbench

import (
	"errors"
	"net"
	"net/url"
	"strings"
	"unicode"
)

// SSO configuration is read only by the trusted workbench process. None of
// these values are compiled into the desktop bundle or sent to the renderer;
// the browser sees only the login URL and the resulting employee profile.
const (
	ssoEnabledEnv        = "CAGE_SSO_ENABLED"
	ssoIssuerEnv         = "CAGE_SSO_ISSUER"
	ssoClientIDEnv       = "CAGE_SSO_CLIENT_ID"
	ssoClientSecretEnv   = "CAGE_SSO_CLIENT_SECRET"
	ssoRedirectURLEnv    = "CAGE_SSO_REDIRECT_URL"
	ssoAllowedDomainsEnv = "CAGE_SSO_ALLOWED_DOMAINS"
	ssoScopesEnv         = "CAGE_SSO_SCOPES"

	ssoDefaultIssuer = "https://sso.singularity-x.ai"
	ssoDefaultScopes = "openid profile email"
)

// ssoConfig is immutable after construction.
type ssoConfig struct {
	enabled        bool
	issuer         string
	clientID       string
	clientSecret   string
	redirectURL    *url.URL
	allowedDomains []string
	scopes         []string
}

func ssoConfigured(lookup func(string) (string, bool)) bool {
	if lookup == nil {
		return false
	}
	raw, _ := lookup(ssoEnabledEnv)
	return raw == "1" || strings.EqualFold(raw, "true")
}

// loadSSOConfig reads server-side environment variables. It never returns a
// partially valid enabled configuration: an enabled SSO with a missing or
// unsafe value fails closed and the status endpoint reports the error.
func loadSSOConfig(lookup func(string) (string, bool)) (ssoConfig, error) {
	config := ssoConfig{}
	if lookup == nil {
		return config, nil
	}
	if !ssoConfigured(lookup) {
		return config, nil
	}
	config.enabled = true
	issuer, _ := lookup(ssoIssuerEnv)
	issuer = strings.TrimSpace(issuer)
	if issuer == "" {
		issuer = ssoDefaultIssuer
	}
	parsedIssuer, err := url.Parse(issuer)
	if err != nil || !safeSSOEndpoint(parsedIssuer) || parsedIssuer.RawQuery != "" || parsedIssuer.Fragment != "" {
		return ssoConfig{enabled: true}, errors.New("CAGE_SSO_ISSUER 必须是有效的 HTTPS 地址")
	}
	config.issuer = issuer

	clientID, _ := lookup(ssoClientIDEnv)
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || strings.IndexFunc(clientID, unicode.IsControl) >= 0 || len(clientID) > 256 {
		return ssoConfig{enabled: true}, errors.New("启用单点登录前必须配置 CAGE_SSO_CLIENT_ID")
	}
	config.clientID = clientID

	secret, _ := lookup(ssoClientSecretEnv)
	secret = strings.TrimSpace(secret)
	if strings.IndexFunc(secret, unicode.IsControl) >= 0 || len(secret) > 1024 {
		return ssoConfig{enabled: true}, errors.New("CAGE_SSO_CLIENT_SECRET 含无效字符")
	}
	config.clientSecret = secret

	redirect, _ := lookup(ssoRedirectURLEnv)
	redirect = strings.TrimSpace(redirect)
	if redirect == "" {
		return ssoConfig{enabled: true}, errors.New("启用单点登录前必须配置 CAGE_SSO_REDIRECT_URL")
	}
	parsedRedirect, err := url.Parse(redirect)
	if err != nil || !safeSSOEndpoint(parsedRedirect) || parsedRedirect.User != nil ||
		parsedRedirect.RawQuery != "" || parsedRedirect.Fragment != "" || parsedRedirect.Path == "" || parsedRedirect.Path == "/" {
		return ssoConfig{enabled: true}, errors.New("CAGE_SSO_REDIRECT_URL 必须是 OIDC 回调地址")
	}
	config.redirectURL = parsedRedirect

	domains, _ := lookup(ssoAllowedDomainsEnv)
	for _, entry := range strings.Split(domains, ",") {
		domain := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(entry), "@"))
		if domain == "" {
			continue
		}
		if !validSSOAllowedDomain(domain) {
			return ssoConfig{enabled: true}, errors.New("CAGE_SSO_ALLOWED_DOMAINS 含无效域名")
		}
		config.allowedDomains = append(config.allowedDomains, domain)
	}

	if strings.TrimSpace(domains) != "" && len(config.allowedDomains) == 0 {
		return ssoConfig{enabled: true}, errors.New("CAGE_SSO_ALLOWED_DOMAINS 缺少有效域名")
	}
	scopes, _ := lookup(ssoScopesEnv)
	scopes = strings.TrimSpace(scopes)
	if scopes == "" {
		scopes = ssoDefaultScopes
	}
	seenScope := map[string]bool{}
	for _, scope := range strings.Fields(scopes) {
		if seenScope[scope] {
			continue
		}
		if strings.IndexFunc(scope, unicode.IsControl) >= 0 || strings.ContainsAny(scope, " \t\"'<>") {
			return ssoConfig{enabled: true}, errors.New("CAGE_SSO_SCOPES 含无效范围")
		}
		seenScope[scope] = true
		config.scopes = append(config.scopes, scope)
	}
	hasOpenID := false
	for _, scope := range config.scopes {
		if scope == "openid" {
			hasOpenID = true
		}
	}
	if !hasOpenID {
		return ssoConfig{enabled: true}, errors.New("CAGE_SSO_SCOPES 必须包含 openid")
	}
	return config, nil
}

// safeSSOEndpoint accepts HTTPS everywhere, plus plain HTTP only for loopback
// hosts. The local fake IdP used by the integration tests listens on loopback;
// a real deployment must present HTTPS discovery metadata.
func safeSSOEndpoint(u *url.URL) bool {
	if u == nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validSSOAllowedDomain(domain string) bool {
	if domain == "" || len(domain) > 253 || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return false
	}
	for _, label := range strings.Split(domain, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
				continue
			}
			return false
		}
	}
	return strings.Contains(domain, ".")
}

// emailAllowedDomain is the server-side allow-list check. An empty list means
// the administrator relies solely on the explicit employee mapping.
func (c ssoConfig) emailAllowedDomain(email string) bool {
	if len(c.allowedDomains) == 0 {
		return true
	}
	if canonicalEmployeeEmail(email) == "" {
		return false
	}
	at := strings.IndexByte(email, '@')
	if at <= 0 || at == len(email)-1 {
		return false
	}
	domain := strings.ToLower(email[at+1:])
	for _, allowed := range c.allowedDomains {
		if domain == allowed {
			return true
		}
	}
	return false
}
