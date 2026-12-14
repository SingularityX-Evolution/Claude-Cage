package workbench

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Local Mail Watch is a separate service on its own host. Cage talks to it with
// a service-to-service bearer token that only the trusted server-side profile
// may read. Nothing here is forwarded to the desktop bundle or the browser.
const (
	mailWatchBaseURLEnv    = "LOCAL_MAIL_WATCH_BASE_URL"
	mailWatchTokenEnv      = "LOCAL_MAIL_WATCH_TOKEN"
	mailTestEntryEnv       = "CAGE_MAIL_TEST_ENTRY"
	mailWatchPollInterval  = 5 * time.Second
	mailWatchTaskWindow    = 300 * time.Second
	mailWatchTimeoutNotice = "五分钟内未检测到验证邮件"
	mailWatchBodyLimit     = 64 << 10
	bindingRPCTimeout      = 8 * time.Second
	mailOriginalTimeout    = 25 * time.Second
)

// A test may lower the original cap; production keeps the fixed limit.
var mailOriginalMaxBytes = 10 << 20

var (
	errMailWatchUnauthorized = errors.New("mail watch rejected the service credential")
	errMailWatchUnavailable  = errors.New("mail watch is unavailable")
	errMailWatchRejected     = errors.New("mail watch rejected the request")
	errMailOriginalForbidden = errors.New("mail watch forbids reading the original")
	errMailOriginalTooLarge  = errors.New("mail original exceeds the size limit")
	errMailOriginalInvalid   = errors.New("mail original metadata is invalid")
)

// mailWatchConfig is deliberately small: endpoint and bearer token only.
type mailWatchConfig struct {
	baseURL string
	token   string
}

// loadMailWatchConfig reads the two server-side variables and rejects values
// that would make a bearer token travel somewhere unsafe. Plain HTTP is only
// accepted on loopback, including the local SSH forward.
func loadMailWatchConfig(lookup func(string) (string, bool)) (mailWatchConfig, error) {
	base := ""
	token := ""
	if lookup != nil {
		base, _ = lookup(mailWatchBaseURLEnv)
		token, _ = lookup(mailWatchTokenEnv)
	}
	base = strings.TrimSpace(base)
	token = strings.TrimSpace(token)
	if base == "" || token == "" {
		return mailWatchConfig{}, errors.New("尚未配置 Local Mail Watch 服务地址或服务凭据")
	}
	if strings.IndexFunc(base, unicode.IsControl) >= 0 || strings.IndexFunc(token, unicode.IsControl) >= 0 {
		return mailWatchConfig{}, errors.New("Local Mail Watch 配置含控制字符")
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return mailWatchConfig{}, errors.New("Local Mail Watch 服务地址无效")
	}
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && (isLoopbackHost(parsed.Hostname()) || isPrivateServiceName(parsed.Hostname()))) {
		return mailWatchConfig{}, errors.New("Local Mail Watch 服务地址必须使用 HTTPS")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return mailWatchConfig{baseURL: strings.TrimRight(parsed.String(), "/"), token: token}, nil
}

type mailTaskView struct {
	ID        string `json:"id"`
	Recipient string `json:"recipient"`
	Started   int64  `json:"started"`
	Expires   int64  `json:"expires"`
	Status    string `json:"status"`
	Folder    string `json:"folder"`
}

// mailWatchService is the whole remote surface Cage needs. A fake implements
// it in tests, so no test has to reach a real mailbox.
type mailWatchService interface {
	Health(context.Context) error
	CreateTask(context.Context, string) (mailTaskView, error)
	CreateTestTask(context.Context, string) (mailTaskView, error)
	GetTask(context.Context, string) (mailTaskView, error)
	Original(context.Context, string) (mailOriginal, error)
}

type mailEvent struct {
	Seq        int64  `json:"seq"`
	MessageID  string `json:"message_id"`
	Recipient  string `json:"recipient"`
	Folder     string `json:"folder"`
	Sender     string `json:"sender,omitempty"`
	Subject    string `json:"subject,omitempty"`
	ReceivedAt int64  `json:"received_at"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
}

type mailEventPage struct {
	Recipient string      `json:"recipient"`
	Events    []mailEvent `json:"events"`
	NextSeq   int64       `json:"next_seq"`
	HasMore   bool        `json:"has_more"`
}

type mailBindingResolution struct {
	Grant       string `json:"binding_grant"`
	Epoch       string `json:"binding_epoch"`
	Activated   bool   `json:"activated"`
	SSOEmail    string `json:"sso_email"`
	ClaudeEmail string `json:"claude_email"`
	UpdatedAt   string `json:"updated_at"`
	Reason      string `json:"reason"`
}

// mailBindingResolver resolves whether a single Feishu SSO email is bound and
// activated on the mac-mini control plane.
type mailBindingResolver interface {
	ResolveBinding(ctx context.Context, ssoEmail string) (mailBindingResolution, error)
}

type mailGrantKey struct{}
type mailWatchSSOEmailKey struct{}

func withMailWatchSSOEmail(ctx context.Context, email string) context.Context {
	clean := strings.ToLower(strings.TrimSpace(email))
	if clean == "" {
		return ctx
	}
	return context.WithValue(ctx, mailWatchSSOEmailKey{}, clean)
}

func mailWatchSSOEmail(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(mailWatchSSOEmailKey{}).(string)
	return strings.ToLower(strings.TrimSpace(v))
}

// mailStreamService is the continuous backfill and cursor-based incremental
// sync surface exposed by Local Mail Watch for managed recipients.
type mailStreamService interface {
	MailboxEvents(ctx context.Context, recipient string, afterSeq int64, limit int, wait time.Duration) (mailEventPage, error)
	MailboxOriginal(ctx context.Context, recipient, messageID string) (mailOriginal, error)
}

// mailOriginal is the one RFC 5322 message bound to an already matched task.
// The trusted service supplies a SHA-256 that Cage recomputes before storing.
type mailOriginal struct {
	Data      []byte
	SHA256    string
	Recipient string
	Folder    string
}

type mailWatchClient struct {
	resolverKey []byte
	baseURL     string
	token       string
	http        *http.Client
}

func newMailWatchClient(config mailWatchConfig) *mailWatchClient {
	return &mailWatchClient{
		baseURL: config.baseURL,
		token:   config.token,
		http: &http.Client{
			Timeout:   8 * time.Second,
			Transport: serviceHTTPTransport,
			// A redirected bearer token would leave the configured host. The
			// configured origin is controlled by the administrator.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (c *mailWatchClient) Health(ctx context.Context) error {
	_, status, err := c.request(ctx, http.MethodGet, "/health", nil)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return statusError(status)
	}
	return nil
}

func (c *mailWatchClient) CreateTask(ctx context.Context, recipient string) (mailTaskView, error) {
	body, status, err := c.request(ctx, http.MethodPost, "/v1/tasks", map[string]string{"recipient": recipient})
	if err != nil {
		return mailTaskView{}, err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return mailTaskView{}, statusError(status)
	}
	return decodeMailTask(body, recipient)
}

// CreateTestTask is the isolated pilot endpoint. The production task route
// still uses POST /v1/tasks; this one is only called by the test-account entry.
func (c *mailWatchClient) CreateTestTask(ctx context.Context, recipient string) (mailTaskView, error) {
	body, status, err := c.request(ctx, http.MethodPost, "/v1/test-tasks", map[string]string{"recipient": recipient})
	if err != nil {
		return mailTaskView{}, err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return mailTaskView{}, statusError(status)
	}
	return decodeMailTask(body, recipient)
}

func (c *mailWatchClient) GetTask(ctx context.Context, id string) (mailTaskView, error) {
	body, status, err := c.request(ctx, http.MethodGet, "/v1/tasks/"+url.PathEscape(id), nil)
	if err != nil {
		return mailTaskView{}, err
	}
	if status != http.StatusOK {
		return mailTaskView{}, statusError(status)
	}
	return decodeMailTask(body, "")
}

// Original fetches the single raw message bound to an already matched task.
// There is no list or search call; the path is derived only from a task ID that
// Cage itself persisted. Redirects are still refused and the body is capped.
func (c *mailWatchClient) Original(ctx context.Context, id string) (mailOriginal, error) {
	if !validMailTaskID(id) {
		return mailOriginal{}, errMailWatchRejected
	}
	return c.fetchOriginal(ctx, "/v1/tasks/"+url.PathEscape(id)+"/original")
}

// ResolveBinding queries mac-mini LocalMailWatch for one single SSO email's
// active Claude mailbox binding. Never requests or caches a full roster.
func (c *mailWatchClient) ResolveBinding(ctx context.Context, ssoEmail string) (mailBindingResolution, error) {
	email := strings.ToLower(strings.TrimSpace(ssoEmail))
	if !validMailbox(email) {
		return mailBindingResolution{}, errMailWatchRejected
	}
	ctx = withMailWatchSSOEmail(ctx, email)
	q := url.Values{"sso_email": {email}}
	body, status, err := c.requestWithTimeout(ctx, http.MethodGet, "/v1/bindings/resolve?"+q.Encode(), nil, bindingRPCTimeout)
	if err != nil {
		// Grace is for transport failures only. A non-OK HTTP response
		// (including a gateway error) never confirms a binding.
		if status != 0 && status != http.StatusOK && errors.Is(err, errMailWatchUnavailable) {
			return mailBindingResolution{}, &mailWatchStatusError{status: status}
		}
		return mailBindingResolution{}, err
	}
	if status != http.StatusOK {
		return mailBindingResolution{}, statusError(status)
	}
	var res mailBindingResolution
	if len(body) == 0 || json.Unmarshal(body, &res) != nil {
		return mailBindingResolution{}, errors.New("Local Mail Watch 返回了无效的激活绑定响应")
	}
	res.SSOEmail = strings.ToLower(strings.TrimSpace(res.SSOEmail))
	res.ClaudeEmail = strings.ToLower(strings.TrimSpace(res.ClaudeEmail))
	if res.SSOEmail != email || (res.Activated && strings.TrimSpace(res.Grant) == "") {
		return mailBindingResolution{}, errors.New("Local Mail Watch 返回的 SSO 身份与请求不一致")
	}
	if !res.Activated || !validMailbox(res.ClaudeEmail) {
		res.Activated = false
		res.ClaudeEmail = ""
	}
	return res, nil
}

// MailboxEvents queries the managed mailbox event stream after afterSeq.
func (c *mailWatchClient) MailboxEvents(ctx context.Context, recipient string, afterSeq int64, limit int, wait time.Duration) (mailEventPage, error) {
	recipient = strings.ToLower(strings.TrimSpace(recipient))
	if !validMailbox(recipient) {
		return mailEventPage{}, errMailWatchRejected
	}
	if afterSeq < 0 {
		afterSeq = 0
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	q := url.Values{
		"recipient": {recipient},
		"after_seq": {itoaInt64(afterSeq)},
		"limit":     {itoaInt(limit)},
	}
	waitMS := int(wait / time.Millisecond)
	if waitMS > 0 {
		if waitMS > 15000 {
			waitMS = 15000
		}
		q.Set("wait_ms", itoaInt(waitMS))
	}
	timeout := 12 * time.Second
	if wait > 0 {
		timeout += wait
	}
	body, status, err := c.requestWithTimeout(ctx, http.MethodGet, "/v1/mailbox/events?"+q.Encode(), nil, timeout)
	if err != nil {
		return mailEventPage{}, err
	}
	if status != http.StatusOK {
		return mailEventPage{}, statusError(status)
	}
	var page mailEventPage
	if len(body) == 0 || json.Unmarshal(body, &page) != nil || page.Events == nil || len(page.Events) > 100 {
		return mailEventPage{}, errors.New("Local Mail Watch 返回了无效的事件列表")
	}
	if !sameMailbox(page.Recipient, recipient) {
		return mailEventPage{}, errors.New("Local Mail Watch 返回的事件收件人与请求不一致")
	}
	last := afterSeq
	for _, ev := range page.Events {
		if ev.Seq <= last || !sameMailbox(ev.Recipient, recipient) || !validMailMessageID(ev.SHA256) || (ev.Folder != "INBOX" && ev.Folder != "SPAM") {
			return mailEventPage{}, errors.New("Local Mail Watch 返回了无效的邮件事件")
		}
		last = ev.Seq
	}
	if page.NextSeq != last {
		return mailEventPage{}, errors.New("Local Mail Watch 返回的游标不一致")
	}
	return page, nil
}

// MailboxOriginal fetches one verified raw RFC 5322 message for a managed recipient.
func (c *mailWatchClient) MailboxOriginal(ctx context.Context, recipient, messageID string) (mailOriginal, error) {
	recipient = strings.ToLower(strings.TrimSpace(recipient))
	if !validMailbox(recipient) || !validMailMessageID(messageID) {
		return mailOriginal{}, errMailWatchRejected
	}
	q := url.Values{"recipient": {recipient}}
	orig, err := c.fetchOriginal(ctx, "/v1/mailbox/messages/"+url.PathEscape(messageID)+"/original?"+q.Encode())
	if err != nil {
		return mailOriginal{}, err
	}
	if !sameMailbox(orig.Recipient, recipient) {
		return mailOriginal{}, errMailOriginalInvalid
	}
	return orig, nil
}

func mailAuthorizationFailure(err error) bool {
	return errors.Is(err, errMailWatchUnauthorized) || errors.Is(err, errMailOriginalForbidden) ||
		mailWatchStatus(err) == http.StatusUnauthorized || mailWatchStatus(err) == http.StatusForbidden
}

func (c *mailWatchClient) fetchOriginal(ctx context.Context, path string) (mailOriginal, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return mailOriginal{}, errMailWatchRejected
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Accept", "message/rfc822, application/octet-stream")
	if ssoEmail := mailWatchSSOEmail(ctx); ssoEmail != "" {
		request.Header.Set("X-Cage-SSO-Email", ssoEmail)
		if grant, ok := ctx.Value(mailGrantKey{}).(string); ok && grant != "" {
			request.Header.Set("X-Cage-Binding-Grant", grant)
		}
	}
	client := *c.http
	client.Timeout = mailOriginalTimeout
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return mailOriginal{}, err
		}
		return mailOriginal{}, errMailWatchUnavailable
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return mailOriginal{}, errMailWatchUnauthorized
	case http.StatusForbidden:
		return mailOriginal{}, errMailOriginalForbidden
	case http.StatusRequestEntityTooLarge:
		return mailOriginal{}, errMailOriginalTooLarge
	default:
		if statusError := statusError(response.StatusCode); statusError != nil {
			return mailOriginal{}, statusError
		}
		return mailOriginal{}, errMailWatchRejected
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]))
	if contentType != "message/rfc822" && contentType != "application/octet-stream" {
		return mailOriginal{}, errMailOriginalInvalid
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(mailOriginalMaxBytes)+1))
	if err != nil {
		return mailOriginal{}, errMailWatchUnavailable
	}
	if len(data) == 0 {
		return mailOriginal{}, errMailOriginalInvalid
	}
	if len(data) > mailOriginalMaxBytes {
		return mailOriginal{}, errMailOriginalTooLarge
	}
	digest := sha256.Sum256(data)
	sum := hex.EncodeToString(digest[:])
	if !strings.EqualFold(strings.TrimSpace(response.Header.Get("X-Cage-Original-Sha256")), sum) {
		return mailOriginal{}, errMailOriginalInvalid
	}
	recipient := strings.TrimSpace(response.Header.Get("X-Cage-Original-Recipient"))
	if !validMailbox(recipient) {
		return mailOriginal{}, errMailOriginalInvalid
	}
	folder := strings.TrimSpace(response.Header.Get("X-Cage-Original-Folder"))
	if folder != "INBOX" && folder != "SPAM" {
		return mailOriginal{}, errMailOriginalInvalid
	}
	size := strings.TrimSpace(response.Header.Get("X-Cage-Original-Size"))
	if size != "" && size != itoaInt(len(data)) {
		return mailOriginal{}, errMailOriginalInvalid
	}
	return mailOriginal{Data: data, SHA256: sum, Recipient: recipient, Folder: folder}, nil
}

func (c *mailWatchClient) request(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	return c.requestWithTimeout(ctx, method, path, body, c.http.Timeout)
}

func (c *mailWatchClient) requestWithTimeout(ctx context.Context, method, path string, body any, timeout time.Duration) ([]byte, int, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, 0, errMailWatchRejected
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Accept", "application/json")
	if strings.HasPrefix(path, "/v1/bindings/resolve?") {
		if len(c.resolverKey) != 32 {
			return nil, 0, errMailWatchRejected
		}
		stamp := strconv.FormatInt(time.Now().Unix(), 10) + "." + randomToken()
		mac := hmac.New(sha256.New, c.resolverKey)
		mac.Write([]byte("resolve-v1\n" + mailWatchSSOEmail(ctx) + "\n" + stamp))
		request.Header.Set("X-Cage-Subject-Proof", stamp+"."+hex.EncodeToString(mac.Sum(nil)))
	}
	if ssoEmail := mailWatchSSOEmail(ctx); ssoEmail != "" {
		request.Header.Set("X-Cage-SSO-Email", ssoEmail)
		if grant, ok := ctx.Value(mailGrantKey{}).(string); ok && grant != "" {
			request.Header.Set("X-Cage-Binding-Grant", grant)
		}
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := *c.http
	if timeout > 0 {
		client.Timeout = timeout
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, err
		}
		return nil, 0, errMailWatchUnavailable
	}
	defer response.Body.Close()
	// A denial is authoritative at the headers, even if the body stalls
	// or is truncated. Never classify it as a transient transport failure.
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return nil, response.StatusCode, errMailWatchUnauthorized
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, mailWatchBodyLimit))
	if readErr != nil {
		return nil, response.StatusCode, errMailWatchUnavailable
	}
	if statusError := statusError(response.StatusCode); statusError != nil {
		return nil, response.StatusCode, statusError
	}
	return data, response.StatusCode, nil
}

func itoaInt64(value int64) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var digits [24]byte
	index := len(digits)
	for value > 0 {
		index--
		digits[index] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		index--
		digits[index] = '-'
	}
	return string(digits[index:])
}

func statusError(status int) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return errMailWatchUnauthorized
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		return errMailWatchUnavailable
	}
	if status < 200 || status >= 300 {
		return &mailWatchStatusError{status: status}
	}
	return nil
}

type mailWatchStatusError struct {
	status int
}

func (e *mailWatchStatusError) Error() string {
	return fmt.Sprintf("%v: status %d", errMailWatchRejected, e.status)
}

func (e *mailWatchStatusError) Unwrap() error { return errMailWatchRejected }

func mailWatchStatus(err error) int {
	var statusErr *mailWatchStatusError
	if errors.As(err, &statusErr) {
		return statusErr.status
	}
	return 0
}

func decodeMailTask(data []byte, wantRecipient string) (mailTaskView, error) {
	var task mailTaskView
	if len(data) == 0 || json.Unmarshal(data, &task) != nil {
		return mailTaskView{}, errors.New("Local Mail Watch 返回了无法解析的任务")
	}
	if !validMailTaskID(task.ID) || task.Started <= 0 || task.Expires <= task.Started {
		return mailTaskView{}, errors.New("Local Mail Watch 返回了无效的任务")
	}
	if wantRecipient != "" && !sameMailbox(task.Recipient, wantRecipient) {
		return mailTaskView{}, errors.New("Local Mail Watch 返回的任务收件人与请求不一致")
	}
	if !validMailbox(task.Recipient) {
		return mailTaskView{}, errors.New("Local Mail Watch 返回了无效的收件人")
	}
	if !validMailStatus(task.Status, task.Folder) {
		return mailTaskView{}, errors.New("Local Mail Watch 返回了未知的任务状态")
	}
	return task, nil
}

func validMailTaskID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func validMailStatus(status, folder string) bool {
	switch status {
	case "pending", "expired", "sync_failed":
		return folder == ""
	case "mail_received":
		return folder == "INBOX" || folder == "SPAM"
	default:
		return false
	}
}

func sameMailbox(a, b string) bool {
	return validMailbox(a) && validMailbox(b) && strings.EqualFold(a, b)
}
