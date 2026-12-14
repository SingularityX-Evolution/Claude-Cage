package workbench

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const (
	mailMessageDirName   = "mail"
	mailMessagesDirName  = "messages"
	mailMessageMaxBytes  = 10 << 20
	mailMessagePartLimit = 1 << 20
	mailMessageListLimit = 100
	mailBodyLimit        = 256 << 10
)

type mailAddress struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

type mailMessageSummary struct {
	ID      string        `json:"id"`
	From    mailAddress   `json:"from"`
	To      []mailAddress `json:"to"`
	Subject string        `json:"subject"`
	Date    int64         `json:"date"`
	Test    bool          `json:"test,omitempty"`
	Preview string        `json:"preview,omitempty"`
}

type mailMessageView struct {
	mailMessageSummary
	BodyHTML string   `json:"body_html"`
	BodyText string   `json:"body_text,omitempty"`
	Links    []string `json:"links"`
}

func mailboxPartition(recipient string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(recipient))))
	return hex.EncodeToString(sum[:])
}
func (m *mailMessageStore) forRecipient(recipient string) *mailMessageStore {
	return &mailMessageStore{root: filepath.Join(m.root, mailboxPartition(recipient)), recipient: recipient, partitioned: true, cache: map[string]cachedMailSummary{}}
}
func (m *mailMessageStore) accepts(data []byte) bool {
	if !m.partitioned {
		return true
	}
	msg, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil || !validMailbox(m.recipient) || len(msg.Header["To"]) != 1 || len(msg.Header["Cc"])+len(msg.Header["Bcc"]) != 0 {
		return false
	}
	to, err := msg.Header.AddressList("To")
	return err == nil && len(to) == 1 && sameMailbox(to[0].Address, m.recipient)
}

type mailMessageStore struct {
	recipient   string
	partitioned bool
	mu          sync.Mutex
	root        string
	cache       map[string]cachedMailSummary
}

type cachedMailSummary struct {
	modTime int64
	size    int64
	summary mailMessageSummary
}

func newMailMessageStore(profile string) *mailMessageStore {
	return &mailMessageStore{
		root:  filepath.Join(profile, mailMessageDirName, mailMessagesDirName),
		cache: map[string]cachedMailSummary{},
	}
}

func (m *mailMessageStore) accountDir(accountID string) (string, error) {
	if !validClaudeID(accountID) {
		return "", errors.New("账号标识无效")
	}
	return filepath.Join(m.root, accountID), nil
}

func (m *mailMessageStore) list(accountID string) []mailMessageSummary {
	dir, err := m.accountDir(accountID)
	if err != nil {
		return []mailMessageSummary{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []mailMessageSummary{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	messages := make([]mailMessageSummary, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(name), ".eml") {
			continue
		}
		id := strings.TrimSuffix(name, filepath.Ext(name))
		if !validMailMessageID(id) {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := entry.Info()
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > mailMessageMaxBytes {
			continue
		}
		key := accountID + "/" + id
		if cached, ok := m.cache[key]; ok && !m.partitioned && cached.modTime == info.ModTime().UnixNano() && cached.size == info.Size() {
			messages = append(messages, cached.summary)
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if !m.accepts(data) {
			continue
		}
		summary, err := parseMailSummary(id, data, info.ModTime())
		if err != nil {
			continue
		}
		m.cache[key] = cachedMailSummary{modTime: info.ModTime().UnixNano(), size: info.Size(), summary: summary}
		messages = append(messages, summary)
	}
	sort.SliceStable(messages, func(i, j int) bool {
		if messages[i].Date == messages[j].Date {
			return messages[i].ID > messages[j].ID
		}
		return messages[i].Date > messages[j].Date
	})
	if len(messages) > mailMessageListLimit {
		messages = messages[:mailMessageListLimit]
	}
	return messages
}

func (m *mailMessageStore) read(accountID, id string) (mailMessageView, error) {
	dir, err := m.accountDir(accountID)
	if err != nil {
		return mailMessageView{}, err
	}
	if !validMailMessageID(id) {
		return mailMessageView{}, errors.New("邮件标识无效")
	}
	path := filepath.Join(dir, id+".eml")
	if filepath.Dir(path) != dir {
		return mailMessageView{}, errors.New("邮件标识无效")
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return mailMessageView{}, errors.New("未找到这封邮件")
	}
	if info.Size() > mailMessageMaxBytes {
		return mailMessageView{}, errors.New("邮件副本过大，无法显示")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return mailMessageView{}, errors.New("邮件副本无法读取")
	}
	if !m.accepts(data) {
		return mailMessageView{}, errMailOriginalInvalid
	}
	return parseMailMessage(accountID, id, data, info.ModTime())
}

// writeOriginal atomically stores one verified original in the account's
// managed directory with owner-only permissions. The caller supplies a stable
// SHA-256 identifier, so a repeated sync of the same message is a no-op.
func (m *mailMessageStore) writeOriginal(accountID, id string, data []byte) (bool, error) {
	dir, err := m.accountDir(accountID)
	if err != nil {
		return false, err
	}
	if !validMailMessageID(id) {
		return false, errors.New("邮件标识无效")
	}
	if len(data) == 0 || len(data) > mailMessageMaxBytes {
		return false, errors.New("邮件副本大小无效")
	}
	if !m.accepts(data) {
		return false, errMailOriginalInvalid
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, errors.New("无法创建邮件目录")
	}
	path := filepath.Join(dir, id+".eml")
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() && info.Size() == int64(len(data)) {
			return false, nil
		}
		return false, errors.New("已存在同标识但内容不同的邮件副本")
	}
	temp, err := os.CreateTemp(dir, ".mail-sync-*")
	if err != nil {
		return false, errors.New("无法创建邮件临时文件")
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return false, errors.New("无法设置邮件副本权限")
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return false, errors.New("无法写入邮件副本")
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return false, errors.New("无法落盘邮件副本")
	}
	if err := temp.Close(); err != nil {
		return false, errors.New("无法关闭邮件副本")
	}
	if err := os.Rename(tempName, path); err != nil {
		return false, errors.New("无法保存邮件副本")
	}
	m.mu.Lock()
	delete(m.cache, accountID+"/"+id)
	m.mu.Unlock()
	return true, nil
}

func validMailMessageID(id string) bool {
	if len(id) == 0 || len(id) > 96 {
		return false
	}
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return id != "." && id != ".."
}

func parseMailSummary(id string, data []byte, modTime time.Time) (mailMessageSummary, error) {
	view, err := parseMailMessage("", id, data, modTime)
	if err != nil {
		return mailMessageSummary{}, err
	}
	return view.mailMessageSummary, nil
}

func parseMailMessage(accountID, id string, data []byte, modTime time.Time) (mailMessageView, error) {
	message, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return mailMessageView{}, errors.New("邮件副本格式无效")
	}
	header := message.Header
	from := mailAddress{}
	if parsed, err := mail.ParseAddress(decodeMailHeader(header.Get("From"))); err == nil {
		from = mailAddress{Name: cleanMailText(parsed.Name), Address: parsed.Address}
	}
	to := make([]mailAddress, 0)
	if parsed, err := mail.ParseAddressList(decodeMailHeader(header.Get("To"))); err == nil {
		for _, address := range parsed {
			to = append(to, mailAddress{Name: cleanMailText(address.Name), Address: address.Address})
		}
	}
	subject := cleanMailText(decodeMailHeader(header.Get("Subject")))
	if utf8.RuneCountInString(subject) > 300 {
		subject = string([]rune(subject)[:300])
	}
	date := modTime.UnixMilli()
	if parsed, err := mail.ParseDate(header.Get("Date")); err == nil {
		date = parsed.UnixMilli()
	}
	var plain, rich strings.Builder
	_ = collectMailParts(textproto.MIMEHeader(header), message.Body, 0, &plain, &rich)
	rawHTML := rich.String()
	bodyHTML := ""
	links := []string{}
	if strings.TrimSpace(rawHTML) != "" {
		bodyHTML, links = sanitizeMailHTML(rawHTML, links)
	}
	bodyText := cleanMailBody(plain.String())
	if strings.TrimSpace(bodyHTML) == "" {
		if bodyText == "" {
			bodyText = cleanMailText(htmlToText(rawHTML))
		}
		bodyHTML, links = mailPlainHTML(bodyText), mailTextLinks(bodyText, links)
	} else if bodyText == "" {
		bodyText = cleanMailText(htmlToText(bodyHTML))
	}
	if len(bodyHTML) > mailBodyLimit {
		bodyHTML = bodyHTML[:mailBodyLimit]
	}
	if len(bodyText) > mailBodyLimit {
		bodyText = bodyText[:mailBodyLimit]
	}
	preview := []rune(strings.Join(strings.Fields(bodyText), " "))
	if len(preview) > 120 {
		preview = preview[:120]
	}
	links = uniqueMailLinks(links)
	view := mailMessageView{
		mailMessageSummary: mailMessageSummary{
			ID:      id,
			From:    from,
			To:      to,
			Subject: subject,
			Date:    date,
			Test:    strings.HasPrefix(id, "test-"),
			Preview: string(preview),
		},
		BodyHTML: bodyHTML,
		BodyText: bodyText,
		Links:    links,
	}
	return view, nil
}

var mailWordDecoder = &mime.WordDecoder{CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
	return charsetReader(charset, input)
}}

func decodeMailHeader(value string) string {
	if value == "" {
		return ""
	}
	if decoded, err := mailWordDecoder.DecodeHeader(value); err == nil {
		return decoded
	}
	return value
}

func charsetReader(label string, input io.Reader) (io.Reader, error) {
	return charset.NewReaderLabel(label, input)
}

func collectMailParts(header textproto.MIMEHeader, body io.Reader, depth int, plain, rich *strings.Builder) error {
	if depth > 8 {
		return nil
	}
	contentType, params, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil || contentType == "" {
		contentType, params = "text/plain", map[string]string{}
	}
	if strings.HasPrefix(contentType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return nil
		}
		reader := multipart.NewReader(body, boundary)
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return nil
			}
			_ = collectMailParts(part.Header, part, depth+1, plain, rich)
			_ = part.Close()
		}
	}
	if contentType != "text/plain" && contentType != "text/html" {
		return nil
	}
	decoded, err := decodeMailTransfer(header.Get("Content-Transfer-Encoding"), body)
	if err != nil {
		return nil
	}
	label := params["charset"]
	if label == "" {
		label = "utf-8"
	}
	converted, err := charsetReader(label, decoded)
	if err != nil {
		converted = decoded
	}
	data, err := io.ReadAll(io.LimitReader(converted, mailMessagePartLimit))
	if err != nil {
		return nil
	}
	text := strings.ToValidUTF8(string(data), "\uFFFD")
	if contentType == "text/html" {
		if rich.Len() < mailMessagePartLimit {
			rich.WriteString(text)
		}
	} else if plain.Len() < mailMessagePartLimit {
		plain.WriteString(text)
	}
	return nil
}

func decodeMailTransfer(encoding string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, input), nil
	case "quoted-printable":
		return quotedprintable.NewReader(input), nil
	default:
		return input, nil
	}
}

var mailControl = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]`)

func cleanMailText(value string) string {
	return strings.TrimSpace(mailControl.ReplaceAllString(strings.ToValidUTF8(value, "\uFFFD"), ""))
}

func cleanMailBody(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	value = mailControl.ReplaceAllString(strings.ToValidUTF8(value, "\uFFFD"), "")
	return strings.TrimSpace(value)
}

var mailHTMLTags = map[string]bool{
	"p": true, "div": true, "br": true, "hr": true, "ul": true, "ol": true, "li": true,
	"strong": true, "b": true, "em": true, "i": true, "u": true, "s": true,
	"blockquote": true, "pre": true, "code": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"table": true, "thead": true, "tbody": true, "tfoot": true, "tr": true, "td": true, "th": true,
	"a": true, "span": true, "dl": true, "dt": true, "dd": true, "sup": true, "sub": true, "small": true,
}

var mailHTMLDropped = map[string]bool{
	"script": true, "style": true, "head": true, "title": true, "iframe": true, "object": true,
	"embed": true, "svg": true, "math": true, "form": true, "input": true, "button": true,
	"link": true, "meta": true, "base": true, "img": true, "video": true, "audio": true,
	"source": true, "track": true, "canvas": true, "template": true, "noscript": true,
}

var mailVoidTags = map[string]bool{"br": true, "hr": true}

func sanitizeMailHTML(raw string, links []string) (string, []string) {
	doc, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		return mailPlainHTML(cleanMailText(raw)), links
	}
	var out strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if out.Len() >= mailBodyLimit {
			return
		}
		switch node.Type {
		case html.TextNode:
			out.WriteString(html.EscapeString(node.Data))
		case html.ElementNode:
			tag := strings.ToLower(node.Data)
			if mailHTMLDropped[tag] {
				return
			}
			if tag == "html" || tag == "body" {
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					walk(child)
				}
				return
			}
			if !mailHTMLTags[tag] {
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					walk(child)
				}
				return
			}
			if tag == "a" {
				href := ""
				for _, attr := range node.Attr {
					if strings.EqualFold(attr.Key, "href") {
						href = strings.TrimSpace(attr.Val)
						break
					}
				}
				safe := safeMailWebURL(href)
				if safe == "" {
					for child := node.FirstChild; child != nil; child = child.NextSibling {
						walk(child)
					}
					return
				}
				links = append(links, safe)
				out.WriteString(mailAnchor(safe))
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					walk(child)
				}
				out.WriteString("</a>")
				return
			}
			out.WriteString("<" + tag + ">")
			for child := node.FirstChild; child != nil; child = child.NextSibling {
				walk(child)
			}
			if !mailVoidTags[tag] {
				out.WriteString("</" + tag + ">")
			}
		}
	}
	for child := doc.FirstChild; child != nil; child = child.NextSibling {
		walk(child)
	}
	return out.String(), links
}

var mailPlainLink = regexp.MustCompile(`https?://[^\s<>"'` + "`" + `]+`)

func mailPlainHTML(text string) string {
	var out strings.Builder
	for len(text) > 0 {
		index := strings.IndexByte(text, '\n')
		line := text
		if index >= 0 {
			line = text[:index]
		}
		writeMailTextLine(&out, line)
		if index < 0 {
			break
		}
		out.WriteString("<br>")
		text = text[index+1:]
	}
	return out.String()
}

func writeMailTextLine(out *strings.Builder, line string) {
	last := 0
	for _, match := range mailPlainLink.FindAllStringIndex(line, -1) {
		raw := line[match[0]:match[1]]
		trimmed := trimMailLink(raw)
		safe := safeMailWebURL(trimmed)
		if safe == "" {
			continue
		}
		out.WriteString(html.EscapeString(line[last:match[0]]))
		out.WriteString(mailAnchor(safe) + html.EscapeString(trimmed) + `</a>`)
		last = match[0] + len(trimmed)
	}
	out.WriteString(html.EscapeString(line[last:]))
}

func mailTextLinks(text string, links []string) []string {
	for _, match := range mailPlainLink.FindAllString(text, -1) {
		if safe := safeMailWebURL(trimMailLink(match)); safe != "" {
			links = append(links, safe)
		}
	}
	return links
}

func trimMailLink(raw string) string {
	raw = strings.TrimSpace(raw)
	for len(raw) > 0 {
		last := raw[len(raw)-1]
		if strings.ContainsRune(".,;:!?)]}", rune(last)) {
			raw = raw[:len(raw)-1]
			continue
		}
		break
	}
	return raw
}

func uniqueMailLinks(links []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(links))
	for _, link := range links {
		if !seen[link] {
			seen[link] = true
			out = append(out, link)
		}
	}
	return out
}

// A fragment is valid only for the official sign-in endpoint. Its destination
// stays out of href so native browser navigation cannot open it on the host.
func mailAnchor(safe string) string {
	address := html.EscapeString(safe)
	if strings.Contains(safe, "#") {
		return `<a href="#" data-mail-link="1" data-mail-url="` + address + `" rel="noreferrer noopener">`
	}
	return `<a href="` + address + `" data-mail-link="1" rel="noreferrer noopener">`
}

func safeMailWebURL(raw string) string {
	if raw == "" || len(raw) > 2048 || strings.Contains(raw, `\`) || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.Host == "" {
		return ""
	}
	if parsed.Fragment != "" && !(parsed.Scheme == "https" && strings.EqualFold(parsed.Host, "claude.ai") && parsed.EscapedPath() == "/magic-link" && parsed.RawQuery == "" && !parsed.ForceQuery) {
		return ""
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast()) {
		return ""
	}
	return parsed.String()
}

func htmlToText(raw string) string {
	doc, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		return raw
	}
	var out strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			out.WriteString(node.Data)
			return
		}
		if node.Type == html.ElementNode {
			tag := strings.ToLower(node.Data)
			if mailHTMLDropped[tag] {
				return
			}
			if tag == "br" || tag == "p" || tag == "div" || tag == "li" || strings.HasPrefix(tag, "h") {
				out.WriteString("\n")
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	lines := strings.Split(out.String(), "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(strings.Join(strings.Fields(line), " "))
		if line != "" {
			cleaned = append(cleaned, line)
		}
	}
	return strings.Join(cleaned, "\n")
}
