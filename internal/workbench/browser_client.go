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
	"strings"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
)

const browserResponseLimit = 1 << 20
const browserOrigin = "http://127.0.0.1:18500"

// browserClient owns host connections to the guest browser controller. Closing
// it cancels those connections; the guest browser process remains untouched.
type browserClient struct {
	ctx    context.Context
	cancel context.CancelFunc
	http   *http.Client
}

func newBrowserClient(parent context.Context) *browserClient {
	ctx, cancel := context.WithCancel(parent)
	return &browserClient{ctx: ctx, cancel: cancel, http: &http.Client{
		Transport:     &http.Transport{Proxy: nil, IdleConnTimeout: 30 * time.Second, MaxIdleConnsPerHost: 4, DialContext: (&net.Dialer{Timeout: 8 * time.Second}).DialContext},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") },
	}}
}

func (c *browserClient) closeIdle() {
	if c != nil && c.http != nil {
		c.http.CloseIdleConnections()
	}
}

func (c *browserClient) close() {
	c.cancel()
	c.http.CloseIdleConnections()
}

// The response owns cancellation until its body is closed. This also covers
// event subscriptions, whose lifetime extends beyond receiving HTTP headers.
func (c *browserClient) open(parent context.Context, token, method, path, contentType string, body io.Reader, length int64, timeout time.Duration) (*http.Response, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(c.ctx, cancel)
	finish := func() { stop(); cancel() }
	if timeout > 0 {
		var cancelTimeout context.CancelFunc
		ctx, cancelTimeout = context.WithTimeout(ctx, timeout)
		finish = func() { stop(); cancelTimeout(); cancel() }
	}
	req, err := http.NewRequestWithContext(ctx, method, browserOrigin+path, body)
	if err != nil {
		finish()
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
		req.ContentLength = length
	}
	response, err := c.http.Do(req)
	if err != nil {
		finish()
		return nil, err
	}
	response.Body = &browserResponseBody{ReadCloser: response.Body, finish: finish}
	return response, nil
}

type browserResponseBody struct {
	io.ReadCloser
	finish func()
}

func (b *browserResponseBody) Close() error {
	b.finish()
	return b.ReadCloser.Close()
}

func (c *browserClient) request(ctx context.Context, token, method, path string, body []byte) ([]byte, error) {
	timeout := 5 * time.Second
	switch path {
	case "/new", "/login-open", "/mail-open", "/editor":
		timeout = 25 * time.Second
	case "/audit", "/paste-image", "/tailnet":
		timeout = 20 * time.Second
	case "/editor-restart":
		timeout = 30 * time.Second
	case "/extensions":
		timeout = 25 * time.Second
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	response, err := c.open(ctx, token, method, path, "application/json", reader, int64(len(body)), timeout)
	if err != nil {
		failure := browserTransportError(browserOperation(path), err, "请确认环境仍在运行，并重新连接浏览器；持续失败时在设置中导出诊断包。")
		route, _, _ := strings.Cut(path, "?")
		diagnostics.Log("warn", "browser", fmt.Sprintf("operation=%s transport=%v", route, failure))
		return nil, failure
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, browserResponseLimit+1))
	if err != nil {
		return nil, browserTransportError(browserOperation(path), err, "浏览器结果没有完整返回，请重新连接后核对本次操作是否已生效。")
	}
	if len(data) > browserResponseLimit {
		return nil, errors.New(browserOperation(path) + "失败：浏览器返回的数据超过 1 MiB，已停止读取。请关闭不再使用的标签页或扩展后再试；持续出现时导出诊断包。")
	}
	if response.StatusCode != http.StatusOK {
		var result struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		_ = json.Unmarshal(data, &result)
		// Older guests sent Node's ENOSPC message in a 400. Never forward
		// the raw message: it can contain a private path.
		if path == "/homepage" && ((response.StatusCode == http.StatusInsufficientStorage && result.Code == "disk_full") ||
			(response.StatusCode == http.StatusBadRequest && strings.HasPrefix(result.Error, "ENOSPC:"))) {
			diagnostics.Log("warn", "browser", "operation=/homepage reason=disk_full")
			return nil, errors.New("客机磁盘空间不足，无法保存浏览器主页。请在设置的“环境与恢复”中查看客机磁盘用量并清理 APT 安装包缓存，再重新检测。")
		}

		known := map[string]string{
			"Tab no longer exists": "标签页已关闭。请重新打开网页后再操作。",
			"Browser is starting":  "浏览器仍在启动。请等待启动完成后再操作。",
			"Input target changed": "接收内容的页面已切换。请回到原页面并重新点击输入框。",
			"Image target changed": "接收图片的页面已切换。请回到原页面并重新点击输入框。",
			"Copy target changed":  "要复制内容的页面已切换。请回到原页面重新复制。",
			"Image too large":      "图片超过允许大小。请缩小图片后重新粘贴。",
			"Invalid PNG":          "图片不是有效的 PNG 文件。请重新复制或导出图片。",
			"Only HTTP(S) URLs without credentials are accepted":         "网址中包含账号或密码。请使用不带登录凭据的 http 或 https 网址。",
			"Only HTTP(S) URLs and supported browser pages are accepted": "不支持这个网址类型。请使用 http 或 https 网址。",
			"Unknown browser action":                                     "浏览器组件不支持这次操作。请更新环境组件后再试。",
			"Split controller unavailable":                               "分屏组件没有就绪。请更新环境组件后重新打开分屏。",
			"Editor authentication is unavailable":                       "编辑器的本地登录会话不可用。请从 Cage 重新打开编辑器。",
			"Editor is not installed":                                    "请先在设置中更新环境工具，再打开编辑器。",
			"文件接收网页已切换，请返回原网页重试":                                         "文件接收网页已切换，请返回原网页重试。",
			"浏览器组件未能恢复，请重启环境":                                            "浏览器组件未能恢复，请保存工作后重启环境。",
			"不同浏览会话不能分屏":                                                 "所选页面属于不同浏览会话，无法放在同一个分屏中。请在同一会话中打开两个网页。",
			"无痕标签暂不支持双网页分屏":                                              "无痕标签暂不支持双网页分屏。请使用普通标签页。",
			"设置页请在单个浏览器窗格内使用":                                            "设置页请在单个浏览器窗格内使用。请先退出分屏。",
			"扩展 ZIP 不能超过 32 MB":                                          "扩展 ZIP 不能超过 32 MB。请缩小扩展包后重新导入。",
			"网页已切换，请重新打开 Cookie 管理":                                      "网页已切换。请重新打开 Cookie 管理。",
			"当前标签不可管理 Cookie":                                            "当前标签不可管理 Cookie。请切换到普通网页标签。",
			"当前页面没有网站 Cookie，请选择所有网站":                                    "当前页面没有网站 Cookie。请选择所有网站。",
			"Cookie 操作无效":                                                "Cookie 操作参数无效。请核对 mode、scope、query 与 page。",
			"请选择要删除的 Cookie":                                             "请选择要删除的 Cookie。",
			"诊断时区无效":                                                     "诊断时区无效。请重新应用时区设置后再试。",
			"浏览器配置诊断未完成":                                                 "浏览器配置诊断未完成。请重新检测，或重启环境后再试。",
			"诊断页面无法连接":                                                   "浏览器诊断页面无法连接。请重新检测，或重启环境后再试。",
			"诊断页面尚未就绪":                                                   "浏览器诊断页面尚未就绪。请重新检测，或重启环境后再试。",
			"浏览器诊断未完成":                                                   "浏览器诊断未完成。请重新检测，或重启环境后再试。",
			"Failed to open new tab - no browser is open":                "浏览器当前没有打开的窗口。请打开任意浏览器标签页或更新环境组件后再试。",
			"Browser window did not change state":                        "浏览器窗口状态切换超时，请重试。",
			"登录任务无效":                                                     "登录任务无效，请重新发起授权。",
			"仅可打开官方登录地址":                                                 "仅可打开官方登录地址。",
			"授权账号无效":                                                     "授权账号无效，请刷新账号列表后重试。",
			"授权页面未能打开":                                                   "浏览器未能打开授权页面，请检查浏览器状态并重试。",
			"账号出口无效":                                                     "账号独立出口配置无效，请检查节点设置后重试。",
		}
		if reason := known[result.Error]; reason != "" {
			diagnostics.Log("warn", "browser", fmt.Sprintf("operation=%s http=%d reason=%s", path, response.StatusCode, result.Error))
			return nil, errors.New(browserOperation(path) + "失败：" + reason)
		}
		diagnostics.Log("warn", "browser", fmt.Sprintf("operation=%s http=%d", path, response.StatusCode))
		return nil, serviceHTTPFailure(browserOperation(path), response.StatusCode)
	}
	return data, nil
}

func (c *browserClient) events(ctx context.Context, token string) (io.ReadCloser, error) {
	response, err := c.open(ctx, token, http.MethodGet, "/events", "", nil, 0, 0)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, serviceHTTPFailure("接收浏览器状态", response.StatusCode)
	}
	return response.Body, nil
}

func (c *browserClient) file(ctx context.Context, token, method, path string, body io.Reader, length int64) (*http.Response, error) {
	return c.open(ctx, token, method, path, "application/octet-stream", body, length, 30*time.Minute)
}
