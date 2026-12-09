package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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
)

var (
	errMailWatchUnauthorized = errors.New("mail watch rejected the service credential")
	errMailWatchUnavailable  = errors.New("mail watch is unavailable")
	errMailWatchRejected     = errors.New("mail watch rejected the request")
)

// mailWatchConfig is deliberately small: endpoint and bearer token only.
type mailWatchConfig struct {
	baseURL string
	token   string
}

// loadMailWatchConfig reads the two server-side variables and rejects values
// that would make a bearer token travel somewhere unsafe. Plain HTTP is only
// accepted for a loopback test service; the temporary public tunnel endpoint is
// always HTTPS and can be replaced without restarting the workbench code.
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
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && mailWatchLoopback(parsed.Hostname())) {
		return mailWatchConfig{}, errors.New("Local Mail Watch 服务地址必须使用 HTTPS")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return mailWatchConfig{baseURL: strings.TrimRight(parsed.String(), "/"), token: token}, nil
}

func mailWatchLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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
}

type mailWatchClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func newMailWatchClient(config mailWatchConfig) *mailWatchClient {
	return &mailWatchClient{
		baseURL: config.baseURL,
		token:   config.token,
		http: &http.Client{
			Timeout: 8 * time.Second,
			// A redirected bearer token would leave the configured host. The
			// temporary tunnel endpoint may rotate, but only an administrator
			// changes the address.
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

func (c *mailWatchClient) request(ctx context.Context, method, path string, body any) ([]byte, int, error) {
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
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, err
		}
		return nil, 0, errMailWatchUnavailable
	}
	defer response.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(response.Body, mailWatchBodyLimit))
	if readErr != nil {
		return nil, response.StatusCode, errMailWatchUnavailable
	}
	if statusError := statusError(response.StatusCode); statusError != nil {
		return nil, response.StatusCode, statusError
	}
	return data, response.StatusCode, nil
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
	if len(id) == 0 || len(id) > 128 {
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
