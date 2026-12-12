package workbench

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode"
)

// ssoEmployeeAccount is one managed Claude account and the mailbox assigned to
// it by the administrator. The mapping is authoritative on the server: a
// browser request can never choose a different account or recipient.
type ssoEmployeeAccount struct {
	AccountID string `json:"account_id"`
	Mailbox   string `json:"mailbox"`
}

// ssoEmployeeIdentity maps a Casdoor subject or a normalized employee email to
// the managed accounts that employee may use. Both keys are optional, but at
// least one must be present and matching is exact on the server side.
type ssoEmployeeIdentity struct {
	Subject     string               `json:"subject,omitempty"`
	Sub         string               `json:"sub,omitempty"`
	Email       string               `json:"email,omitempty"`
	DisplayName string               `json:"display_name,omitempty"`
	Role        string               `json:"role,omitempty"`
	Accounts    []ssoEmployeeAccount `json:"accounts"`
}

// subject is the legacy v2 spelling. Preserve the opaque OIDC identifier exactly.
func (e ssoEmployeeIdentity) pinnedSubject() string {
	if e.Sub != "" {
		return e.Sub
	}
	return e.Subject
}

func (e ssoEmployeeIdentity) lookupEmail() string {
	return strings.ToLower(strings.TrimSpace(e.Email))
}

func (e ssoEmployeeIdentity) authorizedAccounts() map[string]string {
	accounts := make(map[string]string, len(e.Accounts))
	for _, account := range e.Accounts {
		accounts[account.AccountID] = account.Mailbox
	}
	return accounts
}

// ssoIdentityStore is loaded once per workbench process. It only contains data
// the administrator wrote; no HTTP route can modify it.
type ssoIdentityStore struct {
	bySubject map[string]ssoEmployeeIdentity
	byEmail   map[string]ssoEmployeeIdentity
}

func (s *ssoIdentityStore) find(subject, email string, verified bool) (ssoEmployeeIdentity, bool) {
	if s == nil {
		return ssoEmployeeIdentity{}, false
	}
	if subject != "" {
		if employee, ok := s.bySubject[subject]; ok {
			return employee, true
		}
	}
	email = canonicalEmployeeEmail(email)
	if verified && email != "" {
		if employee, ok := s.byEmail[email]; ok {
			return employee, true
		}
	}
	return ssoEmployeeIdentity{}, false
}

// Both the mail worker and the SSO gate use this same immutable, fully
// validated file snapshot, even if the file is replaced while starting.
func (s *Server) mailIdentitySnapshot() (mailIdentityConfig, error) {
	s.mailIdentityOnce.Do(func() { s.mailMapping, s.mailMappingErr = loadMailIdentityConfig(s.profile) })
	return s.mailMapping, s.mailMappingErr
}

func newSSOIdentityStore(employees []ssoEmployeeIdentity) *ssoIdentityStore {
	store := &ssoIdentityStore{bySubject: map[string]ssoEmployeeIdentity{}, byEmail: map[string]ssoEmployeeIdentity{}}
	for _, employee := range employees {
		if subject := employee.pinnedSubject(); subject != "" {
			store.bySubject[subject] = employee
		} else if email := employee.lookupEmail(); email != "" {
			store.byEmail[email] = employee
		}
	}
	return store
}

// validateSSOEmployees checks the administrator-owned employee mapping. Account
// IDs and mailboxes must be well formed; when the legacy accounts map already
// names an account, the two entries must agree so a typo cannot silently
// reassign another employee's mailbox.
func validateSSOEmployees(employees []ssoEmployeeIdentity, accounts map[string]string, seenMailbox map[string]bool) error {
	seenSubject := map[string]bool{}
	seenEmail := map[string]bool{}
	seenAccount := map[string]bool{}
	for _, employee := range employees {
		subject := employee.pinnedSubject()
		if (employee.Subject != "" && employee.Sub != "" && employee.Subject != employee.Sub) || (subject != "" && strings.TrimSpace(subject) == "") {
			return errors.New("员工身份映射无效，请联系管理员")
		}
		email := employee.lookupEmail()
		if subject == "" && email == "" {
			return errors.New("员工身份映射缺少 subject 或 email，请联系管理员")
		}
		if subject != "" {
			if len(subject) > 256 || strings.IndexFunc(subject, unicode.IsControl) >= 0 || seenSubject[subject] {
				return errors.New("员工身份映射的 subject 无效或重复，请联系管理员")
			}
			seenSubject[subject] = true
		}
		if email != "" {
			if canonicalEmployeeEmail(email) == "" || seenEmail[email] {
				return errors.New("员工身份映射的邮箱无效或重复，请联系管理员")
			}
			seenEmail[email] = true
		}
		if employee.DisplayName != "" && (len(employee.DisplayName) > 120 || strings.IndexFunc(employee.DisplayName, unicode.IsControl) >= 0) {
			return errors.New("员工身份映射的显示名无效，请联系管理员")
		}
		for _, account := range employee.Accounts {
			if !validClaudeID(account.AccountID) || seenAccount[account.AccountID] {
				return errors.New("员工身份映射的账号无效或重复，请联系管理员")
			}
			if !validMailbox(account.Mailbox) {
				return errors.New("员工身份映射的分配邮箱无效，请联系管理员")
			}
			key := strings.ToLower(account.Mailbox)
			if existing, ok := accounts[account.AccountID]; ok {
				// The employee entry repeats the administrator's canonical
				// account-to-mailbox pair; it must agree, not count as a
				// second mailbox.
				if !strings.EqualFold(existing, account.Mailbox) {
					return errors.New("员工身份映射与账号邮箱记录不一致，请联系管理员")
				}
			} else {
				if seenMailbox[key] {
					return errors.New("员工身份映射的分配邮箱重复，请联系管理员")
				}
				seenMailbox[key] = true
			}
			seenAccount[account.AccountID] = true
		}
	}
	return nil
}

// claimValue finds a claim by any of its known names. OIDC standard claims are
// lowercase, but Casdoor JWT-Custom fields are commonly PascalCase
// (Email/DisplayName/IsForbidden), so matching falls back to a case-insensitive
// scan after the exact names.
func claimValue(claims map[string]any, keys ...string) (any, bool) {
	for _, key := range keys {
		if value, ok := claims[key]; ok {
			return value, true
		}
	}
	for _, key := range keys {
		for existing, value := range claims {
			if strings.EqualFold(existing, key) {
				return value, true
			}
		}
	}
	return nil, false
}

// Keep email and verification bound to one document. An ID token may omit
// verification when the provider returns the verified email in UserInfo.
func employeeEmail(claims, userinfo map[string]any) (string, bool) {
	var email string
	verified := false
	for _, doc := range []map[string]any{claims, userinfo} {
		raw, present := claimValue(doc, "email", "Email")
		if !present {
			continue
		}
		address := canonicalEmployeeEmail(toSSOString(raw))
		if address == "" || (email != "" && address != email) {
			return "", false
		}
		email = address
		docVerified := false
		consistent := true
		for key, value := range doc {
			if strings.EqualFold(key, "email") && canonicalEmployeeEmail(toSSOString(value)) != address {
				return "", false
			}
			if !strings.EqualFold(key, "email_verified") && !strings.EqualFold(key, "EmailVerified") {
				continue
			}
			text, _ := value.(string)
			if value == true || strings.EqualFold(text, "true") {
				docVerified = true
			} else {
				consistent = false
			}
		}
		verified = verified || (docVerified && consistent)
	}
	return email, verified
}

func employeeForbidden(doc map[string]any) bool {
	for key, value := range doc {
		if !strings.EqualFold(key, "isForbidden") && !strings.EqualFold(key, "is_forbidden") {
			continue
		}
		// Every prohibition claim must be an explicitly recognized false.
		switch v := value.(type) {
		case bool:
			if !v {
				continue
			}
		case float64:
			if v == 0 {
				continue
			}
		case json.Number:
			mantissa, _, _ := strings.Cut(strings.ToLower(v.String()), "e")
			if json.Valid([]byte(v)) && strings.Trim(mantissa, "-0.") == "" {
				continue
			}
		case string:
			if v == "0" || strings.EqualFold(v, "false") {
				continue
			}
		}
		return true
	}
	return false
}

func claimsString(claims map[string]any, keys ...string) string {
	if value, ok := claimValue(claims, keys...); ok {
		text, _ := value.(string)
		return strings.TrimSpace(text)
	}
	return ""
}

func canonicalEmployeeEmail(raw string) string {
	if strings.Count(raw, "@") != 1 || !validMailbox(raw) {
		return ""
	}
	return strings.ToLower(raw)
}
