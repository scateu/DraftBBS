// main.go
// Draft BBS - 4chan over IMAP
// Save a draft to post. Reply to reply. /delete to delete.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/server"
)

// ─── Configuration ──────────────────────────────────────────────────────────

var (
	salt          = envOr("BBS_SALT", "draftbbs2025")
	defaultBoards = []string{"公告", "水区", "技术", "随机"}
	draftsFolder  = "Drafts"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ─── Tripcode / Identity ────────────────────────────────────────────────────

var replyPrefixes = regexp.MustCompile(`(?i)^(Re|RE|回复|Fwd|FW|转发|Aw|Sv|Vs)\s*[:：]\s*`)
var boardTagRe = regexp.MustCompile(`\[([^\]]+)\]`)

func stripReplyPrefixes(subject string) string {
	s := strings.TrimSpace(subject)
	for {
		n := replyPrefixes.ReplaceAllString(s, "")
		n = strings.TrimSpace(n)
		if n == s {
			break
		}
		s = n
	}
	return s
}

func detectBoard(subject string) string {
	clean := stripReplyPrefixes(subject)
	m := boardTagRe.FindStringSubmatch(clean)
	if m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func makeTripcode(username, password string) string {
	raw := fmt.Sprintf("%s||%s||%s", salt, username, password)
	h := sha256.Sum256([]byte(raw))
	b64 := base64.URLEncoding.EncodeToString(h[:])
	var clean []byte
	for _, c := range []byte(b64) {
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			clean = append(clean, c)
		}
	}
	if len(clean) > 8 {
		clean = clean[:8]
	}
	return string(clean)
}

func parseFromIdentity(fromStr string) (username string, password string) {
	addr, err := mail.ParseAddress(fromStr)
	var raw string
	if err == nil {
		if addr.Name != "" {
			raw = addr.Name
		} else {
			raw = strings.Split(addr.Address, "@")[0]
		}
	} else {
		raw = strings.TrimSpace(fromStr)
		raw = strings.Trim(raw, "\"'")
	}
	raw = strings.TrimSpace(raw)
	raw = strings.Trim(raw, "\"'")

	if idx := strings.Index(raw, "#"); idx >= 0 {
		username = strings.TrimSpace(raw[:idx])
		password = strings.TrimSpace(raw[idx+1:])
		return
	}
	username = raw
	password = ""
	return
}

func makeDisplayFrom(username, password string) string {
	if password != "" {
		tc := makeTripcode(username, password)
		return fmt.Sprintf("%s!%s", username, tc)
	}
	return username
}

func extractDisplayIdentity(fromStr string) string {
	addr, err := mail.ParseAddress(fromStr)
	var raw string
	if err == nil {
		if addr.Name != "" {
			raw = addr.Name
		} else {
			raw = strings.Split(addr.Address, "@")[0]
		}
	} else {
		raw = strings.TrimSpace(fromStr)
	}
	return strings.TrimSpace(raw)
}

func generateMessageID() string {
	ts := time.Now().Unix()
	h := sha256.Sum256([]byte(fmt.Sprintf("%d-%d", ts, time.Now().UnixNano())))
	short := fmt.Sprintf("%x", h[:6])
	return fmt.Sprintf("<%d.%s@draftbbs>", ts, short)
}

// ─── HTML to Text ───────────────────────────────────────────────────────────

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)
var reStyleBlock = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
var reScriptBlock = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
var reBr = regexp.MustCompile(`(?i)<br\s*/?\s*>`)
var reEndP = regexp.MustCompile(`(?i)</p>`)
var reEndDiv = regexp.MustCompile(`(?i)</div>`)
var reEndLi = regexp.MustCompile(`(?i)</li>`)
var reEndTr = regexp.MustCompile(`(?i)</tr>`)
var reEndBlockquote = regexp.MustCompile(`(?i)</blockquote>`)
var reStartBlockquote = regexp.MustCompile(`(?i)<blockquote[^>]*>`)
var reNumericEntity = regexp.MustCompile(`&#(\d+);`)
var reHexEntity = regexp.MustCompile(`(?i)&#x([0-9a-f]+);`)

func htmlLooksLike(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "<html") ||
		strings.Contains(lower, "<body") ||
		strings.Contains(lower, "<div") ||
		strings.Contains(lower, "<p>") ||
		strings.Contains(lower, "<br") ||
		strings.Contains(lower, "<span") ||
		strings.Contains(lower, "<table") ||
		strings.Contains(lower, "<!doctype")
}

func htmlToText(s string) string {
	s = reStyleBlock.ReplaceAllString(s, "")
	s = reScriptBlock.ReplaceAllString(s, "")
	s = reBr.ReplaceAllString(s, "\n")
	s = reEndP.ReplaceAllString(s, "\n")
	s = reEndDiv.ReplaceAllString(s, "\n")
	s = reEndLi.ReplaceAllString(s, "\n")
	s = reEndTr.ReplaceAllString(s, "\n")
	s = reEndBlockquote.ReplaceAllString(s, "\n")
	s = reStartBlockquote.ReplaceAllString(s, "> ")
	s = htmlTagRe.ReplaceAllString(s, "")
	s = decodeHTMLEntities(s)

	lines := strings.Split(s, "\n")
	var result []string
	blankCount := 0
	for _, line := range lines {
		line = strings.TrimRight(line, " \t\r")
		if line == "" {
			blankCount++
			if blankCount <= 2 {
				result = append(result, "")
			}
		} else {
			blankCount = 0
			result = append(result, line)
		}
	}
	return strings.TrimSpace(strings.Join(result, "\n"))
}

func decodeHTMLEntities(s string) string {
	replacer := strings.NewReplacer(
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&quot;", "\"",
		"&#39;", "'",
		"&apos;", "'",
		"&nbsp;", " ",
		"&mdash;", "—",
		"&ndash;", "–",
		"&hellip;", "…",
		"&copy;", "©",
		"&reg;", "®",
		"&trade;", "™",
		"&laquo;", "«",
		"&raquo;", "»",
	)
	s = replacer.Replace(s)
	s = reNumericEntity.ReplaceAllStringFunc(s, func(m string) string {
		var n int
		fmt.Sscanf(m, "&#%d;", &n)
		if n > 0 && n < 0x10FFFF {
			return string(rune(n))
		}
		return m
	})
	s = reHexEntity.ReplaceAllStringFunc(s, func(m string) string {
		var n int
		fmt.Sscanf(strings.ToLower(m), "&#x%x;", &n)
		if n > 0 && n < 0x10FFFF {
			return string(rune(n))
		}
		return m
	})
	return s
}

// ─── Message body extraction ────────────────────────────────────────────────

func getTextBody(msg *mail.Message) string {
	ct := msg.Header.Get("Content-Type")
	if ct == "" {
		ct = "text/plain"
	}
	mediaType, params, _ := mime.ParseMediaType(ct)

	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return readBody(msg.Body, msg.Header)
		}
		return extractFromMultipart(msg.Body, boundary)
	}

	return readBody(msg.Body, msg.Header)
}

func extractFromMultipart(r io.Reader, boundary string) string {
	data, _ := io.ReadAll(r)
	parts := splitMultipart(data, boundary)
	var textPlain, textHTML string
	for _, part := range parts {
		pmsg, err := mail.ReadMessage(bytes.NewReader(part))
		if err != nil {
			continue
		}
		ct := pmsg.Header.Get("Content-Type")
		if ct == "" {
			ct = "text/plain"
		}
		mt, _, _ := mime.ParseMediaType(ct)
		body := readBody(pmsg.Body, pmsg.Header)
		if mt == "text/plain" && textPlain == "" {
			textPlain = body
		} else if mt == "text/html" && textHTML == "" {
			textHTML = body
		}
	}
	if textPlain != "" {
		return textPlain
	}
	if textHTML != "" {
		return htmlToText(textHTML)
	}
	return ""
}

func splitMultipart(data []byte, boundary string) [][]byte {
	delim := []byte("--" + boundary)
	var parts [][]byte
	sections := bytes.Split(data, delim)
	for _, sec := range sections {
		sec = bytes.TrimSpace(sec)
		if len(sec) == 0 || bytes.HasPrefix(sec, []byte("--")) {
			continue
		}
		sec = bytes.TrimSuffix(sec, []byte("--"))
		sec = bytes.TrimSpace(sec)
		parts = append(parts, sec)
	}
	return parts
}

func readBody(r io.Reader, hdr mail.Header) string {
	cte := strings.ToLower(strings.TrimSpace(hdr.Get("Content-Transfer-Encoding")))
	ct := hdr.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(ct)

	var bodyReader io.Reader = r
	switch cte {
	case "base64":
		bodyReader = base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		bodyReader = quotedprintable.NewReader(r)
	}
	data, _ := io.ReadAll(bodyReader)

	if !utf8.Valid(data) {
		data = bytes.ToValidUTF8(data, []byte("?"))
	}

	text := string(data)

	// Always strip HTML: if declared as HTML or if content looks like HTML
	if strings.EqualFold(mediaType, "text/html") || htmlLooksLike(text) {
		text = htmlToText(text)
	}

	return text
}

func isDeleteCommand(body string) bool {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		matched, _ := regexp.MatchString(`(?i)^/(delete|remove|del|删除)\s*$`, line)
		return matched
	}
	return false
}

// ─── mbox storage ───────────────────────────────────────────────────────────

type MboxMessage struct {
	MessageID string
	From      string
	Subject   string
	Date      time.Time
	InReplyTo string
	Refs      string
	Body      string
	Raw       []byte
}

type MboxStore struct {
	mu       sync.RWMutex
	dataDir  string
	boards   []string
	messages map[string][]*MboxMessage
	subs     map[string][]chan struct{}
}

func NewMboxStore(dataDir string, boards []string) *MboxStore {
	os.MkdirAll(dataDir, 0755)
	s := &MboxStore{
		dataDir:  dataDir,
		boards:   append([]string{}, boards...),
		messages: make(map[string][]*MboxMessage),
		subs:     make(map[string][]chan struct{}),
	}
	for _, b := range s.boards {
		s.loadMbox(b)
	}
	s.messages[draftsFolder] = nil
	return s
}

func (s *MboxStore) mboxPath(board string) string {
	safe := board
	for _, c := range []string{"/", "\\", "\x00"} {
		safe = strings.ReplaceAll(safe, c, "_")
	}
	return filepath.Join(s.dataDir, safe)
}

func (s *MboxStore) loadMbox(board string) {
	path := s.mboxPath(board)
	data, err := os.ReadFile(path)
	if err != nil {
		s.messages[board] = nil
		return
	}
	msgs := parseMbox(data)
	s.messages[board] = msgs
}

func (s *MboxStore) saveMbox(board string) {
	path := s.mboxPath(board)
	msgs := s.messages[board]
	var buf bytes.Buffer
	for _, m := range msgs {
		fromLine := fmt.Sprintf("From %s %s\n",
			strings.ReplaceAll(m.From, " ", "_"),
			m.Date.UTC().Format("Mon Jan  2 15:04:05 2006"))
		buf.WriteString(fromLine)
		raw := bytes.ReplaceAll(m.Raw, []byte("\r\n"), []byte("\n"))
		lines := bytes.Split(raw, []byte("\n"))
		for i, line := range lines {
			if bytes.HasPrefix(line, []byte("From ")) {
				buf.WriteByte('>')
			}
			buf.Write(line)
			if i < len(lines)-1 {
				buf.WriteByte('\n')
			}
		}
		buf.WriteString("\n\n")
	}
	os.WriteFile(path, buf.Bytes(), 0644)
}

func parseMbox(data []byte) []*MboxMessage {
	var msgs []*MboxMessage
	lines := bytes.Split(data, []byte("\n"))
	var current []byte
	inMsg := false
	for _, line := range lines {
		if bytes.HasPrefix(line, []byte("From ")) && !inMsg {
			inMsg = true
			current = nil
			continue
		}
		if bytes.HasPrefix(line, []byte("From ")) && inMsg {
			if len(current) > 0 {
				m := parseOneMessage(current)
				if m != nil {
					msgs = append(msgs, m)
				}
			}
			current = nil
			continue
		}
		if inMsg {
			if bytes.HasPrefix(line, []byte(">From ")) {
				line = line[1:]
			}
			current = append(current, line...)
			current = append(current, '\n')
		}
	}
	if len(current) > 0 {
		m := parseOneMessage(current)
		if m != nil {
			msgs = append(msgs, m)
		}
	}
	return msgs
}

func parseOneMessage(data []byte) *MboxMessage {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil
	}
	msg, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return &MboxMessage{
			Body: string(data),
			Date: time.Now(),
			Raw:  normalizeCRLF(data),
		}
	}
	body := getTextBody(msg)
	date, _ := mail.ParseDate(msg.Header.Get("Date"))
	if date.IsZero() {
		date = time.Now()
	}

	raw := normalizeCRLF(data)

	return &MboxMessage{
		MessageID: msg.Header.Get("Message-Id"),
		From:      msg.Header.Get("From"),
		Subject:   decodeHeader(msg.Header.Get("Subject")),
		Date:      date,
		InReplyTo: msg.Header.Get("In-Reply-To"),
		Refs:      msg.Header.Get("References"),
		Body:      body,
		Raw:       raw,
	}
}

func normalizeCRLF(data []byte) []byte {
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	data = bytes.ReplaceAll(data, []byte("\n"), []byte("\r\n"))
	return data
}

func decodeHeader(s string) string {
	dec := new(mime.WordDecoder)
	result, err := dec.DecodeHeader(s)
	if err != nil {
		return s
	}
	return result
}

func (s *MboxStore) EnsureBoard(board string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.boards {
		if b == board {
			return
		}
	}
	s.boards = append(s.boards, board)
	if _, ok := s.messages[board]; !ok {
		s.messages[board] = nil
		s.saveMbox(board)
	}
}

func (s *MboxStore) ListFolders() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := []string{draftsFolder}
	result = append(result, s.boards...)
	return result
}

func (s *MboxStore) CountMessages(folder string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.messages[folder])
}

func (s *MboxStore) GetMessages(folder string) []*MboxMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	msgs := s.messages[folder]
	result := make([]*MboxMessage, len(msgs))
	copy(result, msgs)
	return result
}

func (s *MboxStore) AppendMessage(folder string, m *MboxMessage) {
	s.mu.Lock()
	s.messages[folder] = append(s.messages[folder], m)
	s.saveMbox(folder)
	s.mu.Unlock()
	s.notify(folder)
}

func (s *MboxStore) DeleteByMessageID(folder, messageID string) bool {
	s.mu.Lock()
	msgs := s.messages[folder]
	found := false
	var newMsgs []*MboxMessage
	for _, m := range msgs {
		if strings.TrimSpace(m.MessageID) == strings.TrimSpace(messageID) {
			found = true
			continue
		}
		newMsgs = append(newMsgs, m)
	}
	if found {
		s.messages[folder] = newMsgs
		s.saveMbox(folder)
	}
	s.mu.Unlock()
	if found {
		s.notify(folder)
	}
	return found
}

func (s *MboxStore) FindMessageByID(messageID string) (string, *MboxMessage) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	mid := strings.TrimSpace(messageID)
	for _, board := range s.boards {
		for _, m := range s.messages[board] {
			if strings.TrimSpace(m.MessageID) == mid {
				return board, m
			}
		}
	}
	return "", nil
}

func (s *MboxStore) Subscribe(folder string) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan struct{}, 1)
	s.subs[folder] = append(s.subs[folder], ch)
	return ch
}

func (s *MboxStore) Unsubscribe(folder string, ch chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	subs := s.subs[folder]
	for i, c := range subs {
		if c == ch {
			s.subs[folder] = append(subs[:i], subs[i+1:]...)
			break
		}
	}
}

func (s *MboxStore) notify(folder string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ch := range s.subs[folder] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// ─── Build message ──────────────────────────────────────────────────────────

func buildMessage(headers map[string]string, body string) *MboxMessage {
	var buf bytes.Buffer
	order := []string{"MIME-Version", "Content-Type", "Content-Transfer-Encoding",
		"From", "Subject", "Date", "Message-ID", "In-Reply-To", "References"}
	written := map[string]bool{}

	buf.WriteString("MIME-Version: 1.0\r\n")
	buf.WriteString("Content-Type: text/plain; charset=\"utf-8\"\r\n")
	buf.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	written["MIME-Version"] = true
	written["Content-Type"] = true
	written["Content-Transfer-Encoding"] = true

	for _, k := range order {
		if written[k] {
			continue
		}
		if v, ok := headers[k]; ok && v != "" {
			buf.WriteString(fmt.Sprintf("%s: %s\r\n", k, v))
			written[k] = true
		}
	}
	for k, v := range headers {
		if !written[k] && v != "" {
			buf.WriteString(fmt.Sprintf("%s: %s\r\n", k, v))
		}
	}
	buf.WriteString("\r\n")
	buf.WriteString(body)

	raw := buf.Bytes()
	raw = normalizeCRLF(raw)

	date, _ := mail.ParseDate(headers["Date"])
	if date.IsZero() {
		date = time.Now()
	}

	return &MboxMessage{
		MessageID: headers["Message-ID"],
		From:      headers["From"],
		Subject:   decodeHeader(headers["Subject"]),
		Date:      date,
		InReplyTo: headers["In-Reply-To"],
		Refs:      headers["References"],
		Body:      body,
		Raw:       raw,
	}
}

func encodeSubject(s string) string {
	return mime.QEncoding.Encode("utf-8", s)
}

// ─── go-imap Backend ────────────────────────────────────────────────────────

type BBSBackend struct {
	store *MboxStore
}

func (b *BBSBackend) Login(_ *imap.ConnInfo, username, password string) (backend.User, error) {
	return &BBSUser{store: b.store}, nil
}

type BBSUser struct {
	store *MboxStore
}

func (u *BBSUser) Username() string { return "bbs" }
func (u *BBSUser) Logout() error    { return nil }

func (u *BBSUser) ListMailboxes(subscribed bool) ([]backend.Mailbox, error) {
	folders := u.store.ListFolders()
	var result []backend.Mailbox
	for _, f := range folders {
		result = append(result, &BBSMailbox{name: f, store: u.store})
	}
	result = append(result, &BBSMailbox{name: "INBOX", store: u.store, realName: "公告"})
	return result, nil
}

func (u *BBSUser) GetMailbox(name string) (backend.Mailbox, error) {
	real := u.resolveFolder(name)
	return &BBSMailbox{name: name, realName: real, store: u.store}, nil
}

func (u *BBSUser) CreateMailbox(name string) error {
	u.store.EnsureBoard(name)
	return nil
}

func (u *BBSUser) DeleteMailbox(name string) error {
	return fmt.Errorf("folder deletion not permitted")
}

func (u *BBSUser) RenameMailbox(existingName, newName string) error {
	return fmt.Errorf("folder rename not permitted")
}

func (u *BBSUser) resolveFolder(name string) string {
	if strings.EqualFold(name, "INBOX") {
		return "公告"
	}
	folders := u.store.ListFolders()
	for _, f := range folders {
		if f == name {
			return f
		}
	}
	for _, f := range folders {
		if strings.EqualFold(f, name) {
			return f
		}
	}
	return name
}

// ─── Mailbox ────────────────────────────────────────────────────────────────

type BBSMailbox struct {
	name     string
	realName string
	store    *MboxStore
}

func (m *BBSMailbox) folder() string {
	if m.realName != "" {
		return m.realName
	}
	return m.name
}

func (m *BBSMailbox) Name() string { return m.name }

func (m *BBSMailbox) Info() (*imap.MailboxInfo, error) {
	info := &imap.MailboxInfo{
		Delimiter: "/",
		Name:      m.name,
	}
	if m.name == draftsFolder {
		info.Attributes = []string{"\\Drafts", "\\NoInferiors"}
	} else {
		info.Attributes = []string{"\\NoInferiors"}
	}
	return info, nil
}

func (m *BBSMailbox) Status(items []imap.StatusItem) (*imap.MailboxStatus, error) {
	status := imap.NewMailboxStatus(m.name, items)
	count := uint32(m.store.CountMessages(m.folder()))
	for _, item := range items {
		switch item {
		case imap.StatusMessages:
			status.Messages = count
		case imap.StatusRecent:
			status.Recent = 0
		case imap.StatusUnseen:
			status.Unseen = 0
		case imap.StatusUidNext:
			status.UidNext = count + 1
		case imap.StatusUidValidity:
			status.UidValidity = 1
		}
	}
	return status, nil
}

func (m *BBSMailbox) SetSubscribed(subscribed bool) error { return nil }

func (m *BBSMailbox) Check() error { return nil }

func (m *BBSMailbox) ListMessages(uid bool, seqSet *imap.SeqSet, items []imap.FetchItem, ch chan<- *imap.Message) error {
	defer close(ch)

	msgs := m.store.GetMessages(m.folder())

	for i, msg := range msgs {
		seqNum := uint32(i + 1)
		msgUid := uint32(i + 1)

		var match bool
		if uid {
			match = seqSet.Contains(msgUid)
		} else {
			match = seqSet.Contains(seqNum)
		}
		if !match {
			continue
		}

		fetched := imap.NewMessage(seqNum, items)
		fetched.Uid = msgUid

		for _, item := range items {
			switch item {
			case imap.FetchUid:
				fetched.Uid = msgUid
			case imap.FetchFlags:
				fetched.Flags = []string{imap.SeenFlag}
			case imap.FetchRFC822Size:
				fetched.Size = uint32(len(msg.Raw))
			case imap.FetchInternalDate:
				fetched.InternalDate = msg.Date
			case imap.FetchEnvelope:
				fetched.Envelope = m.buildEnvelope(msg)
			case imap.FetchBodyStructure:
				fetched.BodyStructure = m.buildBodyStructure(msg)
			default:
				section, err := imap.ParseBodySectionName(item)
				if err != nil {
					continue
				}
				body := m.fetchSection(msg, section)
				fetched.Body[section] = body
			}
		}

		ch <- fetched
	}
	return nil
}

func (m *BBSMailbox) buildEnvelope(msg *MboxMessage) *imap.Envelope {
	env := &imap.Envelope{
		Date:      msg.Date,
		Subject:   msg.Subject,
		MessageId: msg.MessageID,
		InReplyTo: msg.InReplyTo,
	}
	fromAddr := parseIMAPAddress(msg.From)
	env.From = []*imap.Address{fromAddr}
	env.Sender = []*imap.Address{fromAddr}
	env.ReplyTo = []*imap.Address{fromAddr}
	return env
}

func parseIMAPAddress(s string) *imap.Address {
	addr, err := mail.ParseAddress(s)
	if err != nil {
		return &imap.Address{
			PersonalName: s,
			MailboxName:  s,
			HostName:     "draftbbs",
		}
	}
	parts := strings.SplitN(addr.Address, "@", 2)
	host := "draftbbs"
	if len(parts) == 2 {
		host = parts[1]
	}
	return &imap.Address{
		PersonalName: addr.Name,
		MailboxName:  parts[0],
		HostName:     host,
	}
}

func (m *BBSMailbox) buildBodyStructure(msg *MboxMessage) *imap.BodyStructure {
	return &imap.BodyStructure{
		MIMEType:    "text",
		MIMESubType: "plain",
		Params:      map[string]string{"charset": "utf-8"},
		Encoding:    "8bit",
		Size:        uint32(len(msg.Body)),
		Lines:       uint32(strings.Count(msg.Body, "\n") + 1),
	}
}

func (m *BBSMailbox) fetchSection(msg *MboxMessage, section *imap.BodySectionName) imap.Literal {
	raw := msg.Raw

	switch {
	case section.Specifier == imap.EntireSpecifier && len(section.Path) == 0:
		return bytes.NewReader(raw)
	case section.Specifier == imap.HeaderSpecifier:
		if len(section.Fields) > 0 {
			// BODY[HEADER.FIELDS (...)]
			parsed, err := mail.ReadMessage(bytes.NewReader(raw))
			if err != nil {
				return bytes.NewReader(raw)
			}
			var buf bytes.Buffer
			for _, field := range section.Fields {
				val := parsed.Header.Get(field)
				if val != "" {
					buf.WriteString(fmt.Sprintf("%s: %s\r\n", field, val))
				}
			}
			buf.WriteString("\r\n")
			return bytes.NewReader(buf.Bytes())
		}
		// BODY[HEADER]
		idx := bytes.Index(raw, []byte("\r\n\r\n"))
		if idx >= 0 {
			return bytes.NewReader(raw[:idx+4])
		}
		return bytes.NewReader(raw)
	case section.Specifier == imap.TextSpecifier:
		idx := bytes.Index(raw, []byte("\r\n\r\n"))
		if idx >= 0 {
			return bytes.NewReader(raw[idx+4:])
		}
		return bytes.NewReader(nil)
	case section.Specifier == imap.MIMESpecifier:
		idx := bytes.Index(raw, []byte("\r\n\r\n"))
		if idx >= 0 {
			return bytes.NewReader(raw[:idx+4])
		}
		return bytes.NewReader(raw)
	default:
		return bytes.NewReader(raw)
	}
}

func (m *BBSMailbox) SearchMessages(uid bool, criteria *imap.SearchCriteria) ([]uint32, error) {
	msgs := m.store.GetMessages(m.folder())
	var results []uint32
	for i, msg := range msgs {
		seqNum := uint32(i + 1)
		msgUid := uint32(i + 1)
		ok := true

		if criteria.Header != nil {
			for key, vals := range criteria.Header {
				hdrVal := ""
				parsed, err := mail.ReadMessage(bytes.NewReader(msg.Raw))
				if err == nil {
					hdrVal = parsed.Header.Get(key)
				}
				for _, v := range vals {
					if v != "" && !strings.Contains(strings.ToLower(hdrVal), strings.ToLower(v)) {
						ok = false
					}
				}
			}
		}

		if ok {
			if uid {
				results = append(results, msgUid)
			} else {
				results = append(results, seqNum)
			}
		}
	}
	return results, nil
}

func (m *BBSMailbox) CreateMessage(flags []string, date time.Time, body imap.Literal) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}

	parsed, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid message: %v", err)
	}

	fromRaw := parsed.Header.Get("From")
	username, password := parseFromIdentity(fromRaw)
	displayFrom := makeDisplayFrom(username, password)

	subject := decodeHeader(parsed.Header.Get("Subject"))
	board := detectBoard(subject)

	if board == "" {
		return fmt.Errorf("no board tag found. Use [board] in Subject, e.g. [水区] Hello")
	}

	m.store.EnsureBoard(board)
	textBody := getTextBody(parsed)

	if isDeleteCommand(textBody) {
		return m.handleDelete(parsed, username, password, displayFrom, board)
	}

	headers := map[string]string{
		"From":       displayFrom,
		"Subject":    parsed.Header.Get("Subject"),
		"Date":       parsed.Header.Get("Date"),
		"Message-ID": generateMessageID(),
	}
	if headers["Date"] == "" {
		headers["Date"] = time.Now().Format(time.RFC1123Z)
	}
	if irt := parsed.Header.Get("In-Reply-To"); irt != "" {
		headers["In-Reply-To"] = irt
	}
	if refs := parsed.Header.Get("References"); refs != "" {
		headers["References"] = refs
	}

	newMsg := buildMessage(headers, textBody)
	m.store.AppendMessage(board, newMsg)
	log.Printf("POST by %s to [%s]: %s", displayFrom, board, subject)
	return nil
}

func (m *BBSMailbox) handleDelete(parsed *mail.Message, username, password, displayFrom, board string) error {
	if password == "" {
		return fmt.Errorf("delete requires identity: set From to username#password")
	}

	targetMsgID := strings.TrimSpace(parsed.Header.Get("In-Reply-To"))
	if targetMsgID == "" {
		refs := strings.TrimSpace(parsed.Header.Get("References"))
		if refs != "" {
			parts := strings.Fields(refs)
			targetMsgID = parts[len(parts)-1]
		}
	}
	if targetMsgID == "" {
		return fmt.Errorf("reply to the post you want to delete")
	}

	targetBoard, targetMsg := m.store.FindMessageByID(targetMsgID)
	if targetMsg == nil {
		return fmt.Errorf("message %s not found", targetMsgID)
	}

	targetIdentity := extractDisplayIdentity(targetMsg.From)
	myIdentity := displayFrom

	if targetIdentity != myIdentity {
		log.Printf("DELETE auth failed: %s vs %s", myIdentity, targetIdentity)

		failHeaders := map[string]string{
			"From":        "SYSTEM!draftbbs",
			"Subject":     encodeSubject(fmt.Sprintf("[%s] Auth failed: delete attempt", targetBoard)),
			"Date":        time.Now().Format(time.RFC1123Z),
			"Message-ID":  generateMessageID(),
			"In-Reply-To": targetMsgID,
		}
		failBody := fmt.Sprintf(
			"Authentication failed for delete request.\nAttempted by: %s\nTarget post by: %s\nTarget Message-ID: %s\n",
			myIdentity, targetIdentity, targetMsgID)
		failMsg := buildMessage(failHeaders, failBody)
		m.store.AppendMessage(targetBoard, failMsg)
		return fmt.Errorf("authentication failed. Attempt logged")
	}

	deleted := m.store.DeleteByMessageID(targetBoard, targetMsgID)
	if deleted {
		log.Printf("DELETE by %s: %s from [%s]", myIdentity, targetMsgID, targetBoard)
		return nil
	}
	return fmt.Errorf("message not found")
}

func (m *BBSMailbox) UpdateMessagesFlags(uid bool, seqSet *imap.SeqSet, op imap.FlagsOp, flags []string) error {
	// Accept all flag operations silently (iPad needs DELETE flag to work)
	return nil
}

func (m *BBSMailbox) CopyMessages(uid bool, seqSet *imap.SeqSet, dest string) error {
	return fmt.Errorf("COPY not permitted")
}

func (m *BBSMailbox) Expunge() error {
	// Accept silently, do nothing (iPad sends EXPUNGE after setting \Deleted)
	return nil
}

// ─── Welcome message ────────────────────────────────────────────────────────

func initWelcome(store *MboxStore) {
	msgs := store.GetMessages("公告")
	if len(msgs) > 0 {
		return
	}

	headers := map[string]string{
		"From":       "SysOp!SYSTEM",
		"Subject":    encodeSubject("[公告] Welcome to Draft BBS / 欢迎来到 Draft BBS"),
		"Date":       time.Now().Format(time.RFC1123Z),
		"Message-ID": "<welcome@draftbbs>",
	}

	body := `==========================================
       Welcome to Draft BBS
      Save a Draft to Post!
       欢迎来到 Draft BBS
      保存草稿即发帖！
==========================================

How to post / 发帖方法:
  1. Compose a new message / 新建邮件
  2. From: nickname#password (例: scateu#passw0rd)
     - With password: you get a tripcode, can delete your posts
       带密码：生成身份码(tripcode)，可以删除自己的帖子
     - Without password: anonymous, posts cannot be deleted
       不带密码：匿名发帖，帖子无法被任何人通过客户端删除
  3. Subject: [board] title (例: [水区] nice weather)
  4. Save as Draft -> published! / 保存草稿 -> 即刻发布！

Reply / 回复:
  Reply to a post, then Save Draft / 回复帖子后保存草稿

Delete / 删除:
  Reply to target post, body = /delete, Save Draft
  回复目标帖子，正文写 /delete，保存草稿
  (From must match original post / From 必须与原帖一致)
  (Anonymous posts without # cannot be deleted / 无密码的匿名帖无法删除)

Identity examples / 身份示例:
  scateu#passw0rd  ->  scateu!C200SBxq  (can delete own posts / 可删帖)
  scateu           ->  scateu            (anonymous / 匿名，不可删帖)

Boards / 版面: [公告] [水区] [技术] [随机]
  Use [boardname] in Subject to post to any board.
  在标题中使用 [版面名] 即可发到对应版面。
  New board names are auto-created. / 新版面名会自动创建。
`
	welcome := buildMessage(headers, body)
	store.AppendMessage("公告", welcome)
	log.Println("Created welcome message / 已创建欢迎信息")
}

// ─── Main ───────────────────────────────────────────────────────────────────

func main() {
	port := flag.Int("port", 1143, "IMAP server port")
	host := flag.String("host", "0.0.0.0", "Listen address")
	dataDir := flag.String("data-dir", "./bbs_data", "Data directory")
	saltFlag := flag.String("salt", "", "Override tripcode salt")
	flag.Parse()

	if *saltFlag != "" {
		salt = *saltFlag
	}

	store := NewMboxStore(*dataDir, defaultBoards)
	initWelcome(store)

	be := &BBSBackend{store: store}
	s := server.New(be)
	s.Addr = fmt.Sprintf("%s:%d", *host, *port)
	s.AllowInsecureAuth = true

	log.Printf("Draft BBS listening on %s", s.Addr)
	log.Printf("Data directory: %s", *dataDir)
	log.Printf("Boards: %s", strings.Join(store.boards, ", "))

	listener, err := net.Listen("tcp", s.Addr)
	if err != nil {
		log.Fatal(err)
	}

	if err := s.Serve(listener); err != nil {
		log.Fatal(err)
	}
}