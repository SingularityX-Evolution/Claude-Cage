package workbench

import (
	"errors"
	"net/mail"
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
	Email       string               `json:"email,omitempty"`
	DisplayName string               `json:"display_name,omitempty"`
	IsAdmin     bool                 `json:"is_admin,omitempty"`
	Accounts    []ssoEmployeeAccount `json:"accounts"`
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

func (s *ssoIdentityStore) find(subject, email string) (ssoEmployeeIdentity, bool) {
	if s == nil {
		return ssoEmployeeIdentity{}, false
	}
	if subject != "" {
		if employee, ok := s.bySubject[subject]; ok {
			return employee, true
		}
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email != "" {
		if employee, ok := s.byEmail[email]; ok {
			return employee, true
		}
	}
	return ssoEmployeeIdentity{}, false
}

func loadSSOIdentityStore(profile string) (*ssoIdentityStore, error) {
	config, err := loadMailIdentityConfig(profile)
	if err != nil {
		return nil, err
	}
	return newSSOIdentityStore(config.Employees), nil
}

func newSSOIdentityStore(employees []ssoEmployeeIdentity) *ssoIdentityStore {
	store := &ssoIdentityStore{bySubject: map[string]ssoEmployeeIdentity{}, byEmail: map[string]ssoEmployeeIdentity{}}
	for _, employee := range employees {
		if employee.Subject != "" {
			store.bySubject[employee.Subject] = employee
		}
		if email := employee.lookupEmail(); email != "" {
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
	for _, employee := range employees {
		subject := strings.TrimSpace(employee.Subject)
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
			if !validMailbox(email) || seenEmail[email] {
				return errors.New("员工身份映射的邮箱无效或重复，请联系管理员")
			}
			seenEmail[email] = true
		}
		if employee.DisplayName != "" && (len(employee.DisplayName) > 120 || strings.IndexFunc(employee.DisplayName, unicode.IsControl) >= 0) {
			return errors.New("员工身份映射的显示名无效，请联系管理员")
		}
		seenAccount := map[string]bool{}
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

// claimsEmail extracts the employee email from merged ID token and userinfo
// claims. Casdoor returns both `email` and `preferred_username` depending on
// the deployment, so the explicit email always wins.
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

func claimsEmail(claims map[string]any) string {
	for _, key := range []string{"email", "Email", "preferred_username", "preferredUsername", "PreferredUsername", "upn", "UPN"} {
		if value, ok := claimValue(claims, key); ok {
			text, _ := value.(string)
			text = strings.TrimSpace(text)
			if text != "" && validMailbox(text) {
				return text
			}
		}
	}
	return ""
}

func claimsString(claims map[string]any, keys ...string) string {
	if value, ok := claimValue(claims, keys...); ok {
		text, _ := value.(string)
		return strings.TrimSpace(text)
	}
	return ""
}

func claimsBool(claims map[string]any, keys ...string) bool {
	value, ok := claimValue(claims, keys...)
	if !ok {
		return false
	}
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return strings.EqualFold(typed, "true") || typed == "1"
	default:
		return false
	}
}

// canonicalEmployeeEmail parses and normalizes an address for mapping.
func canonicalEmployeeEmail(raw string) string {
	address, err := mail.ParseAddress(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(address.Address)
}
