// main.go
// Draft BBS - 4chan over IMAP
// Save a draft to post. Reply to reply. /delete to delete.

package main

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"mime/multipart"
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
	"github.com/emersion/go-imap/backend/backendutil"
	"github.com/emersion/go-imap/server"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/textproto"
	"github.com/emersion/go-sasl"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/transform"
)

// ─── Configuration ──────────────────────────────────────────────────────────

var (
	salt          = envOr("BBS_SALT", "")
	defaultBoards = []string{"公告", "水区", "技术", "随机"}
	draftsFolder  = "Drafts"
	fallbackBoard = "Express"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ─── Tripcode / Identity ────────────────────────────────────────────────────

var replyPrefixes = regexp.MustCompile(`(?i)^(Re|RE|回复|Fwd|FW|转发|Aw|Sv|Vs)\s*[:：]\s*`)
var boardTagRe = regexp.MustCompile(`^\[([^\]]+)\]`)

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
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(username))
	mac.Write([]byte{0})
	mac.Write([]byte(password))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:12])
}

func parseFromIdentity(fromStr string) (username string, password string) {
	fromStr = decodeHeader(fromStr)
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
		password = raw[idx+1:]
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
	fromStr = decodeHeader(fromStr)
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
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		panic(err)
	}
	return fmt.Sprintf("<%x@draftbbs>", token)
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
	return html.UnescapeString(s)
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
	reader := multipart.NewReader(r, boundary)
	var textPlain, textHTML string
	for {
		part, err := reader.NextRawPart()
		if err != nil {
			break
		}
		disposition, _, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if disposition == "attachment" {
			part.Close()
			continue
		}
		mt, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if mt == "" {
			mt = "text/plain"
		}
		pmsg := &mail.Message{Header: mail.Header(part.Header), Body: part}
		if (mt == "text/plain" || strings.HasPrefix(mt, "multipart/")) && textPlain == "" {
			textPlain = getTextBody(pmsg)
		} else if mt == "text/html" && textHTML == "" {
			textHTML = getTextBody(pmsg)
		}
		part.Close()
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
	mediaType, params, _ := mime.ParseMediaType(ct)
	if mediaType != "" && mediaType != "text/plain" && mediaType != "text/html" {
		return ""
	}

	var bodyReader io.Reader = r
	switch cte {
	case "base64":
		bodyReader = base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		bodyReader = quotedprintable.NewReader(r)
	}
	if charset := params["charset"]; charset != "" && !strings.EqualFold(charset, "utf-8") {
		if encoding, err := htmlindex.Get(charset); err == nil {
			bodyReader = transform.NewReader(bodyReader, encoding.NewDecoder())
		}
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
	UID       uint32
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
	states   map[string]*mailboxState
	initErr  error
	updates  chan backend.Update
}

func NewMboxStore(dataDir string, boards []string) *MboxStore {
	s := &MboxStore{
		dataDir:  dataDir,
		boards:   append([]string{}, boards...),
		messages: make(map[string][]*MboxMessage),
		subs:     make(map[string][]chan struct{}),
		states:   make(map[string]*mailboxState),
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		s.initErr = err
		return s
	}
	if err := s.initialize(boards); err != nil {
		s.initErr = err
		return s
	}
	for _, b := range s.boards {
		if err := s.refresh(b); err != nil {
			s.initErr = err
			return s
		}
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

func (s *MboxStore) saveMbox(board string) error {
	path := s.mboxPath(board)
	msgs := s.messages[board]
	var buf bytes.Buffer
	for _, m := range msgs {
		fromLine := fmt.Sprintf("From bbs@draftbbs %s\n",
			m.Date.UTC().Format("Mon Jan  2 15:04:05 2006"))
		buf.WriteString(fromLine)
		raw := bytes.ReplaceAll(m.Raw, []byte("\r\n"), []byte("\n"))
		lines := bytes.Split(raw, []byte("\n"))
		for i, line := range lines {
			if bytes.HasPrefix(bytes.TrimLeft(line, ">"), []byte("From ")) {
				buf.WriteByte('>')
			}
			buf.Write(line)
			if i < len(lines)-1 {
				buf.WriteByte('\n')
			}
		}
		buf.WriteString("\n\n")
	}
	return atomicWrite(path, buf.Bytes())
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
			if bytes.HasPrefix(line, []byte(">")) && bytes.HasPrefix(bytes.TrimLeft(line, ">"), []byte("From ")) {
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
	dec := &mime.WordDecoder{CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
		encoding, err := htmlindex.Get(charset)
		if err != nil {
			return nil, err
		}
		return transform.NewReader(input, encoding.NewDecoder()), nil
	}}
	result, err := dec.DecodeHeader(s)
	if err != nil {
		return s
	}
	return result
}

func (s *MboxStore) EnsureBoard(board string) error {
	if !validBoard(board) {
		return fmt.Errorf("invalid board name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.boards {
		if b == board {
			return nil
		}
	}
	if err := s.refresh(board); err != nil {
		return err
	}
	s.boards = append(s.boards, board)
	if _, ok := s.messages[board]; !ok {
		s.messages[board] = nil
		return s.saveMbox(board)
	}
	return nil
}

func (s *MboxStore) ListFolders() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := []string{draftsFolder}
	result = append(result, s.boards...)
	return result
}

func (s *MboxStore) CountMessages(folder string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refresh(folder); err != nil {
		log.Printf("reload %s: %v", folder, err)
	}
	return len(s.messages[folder])
}

func (s *MboxStore) GetMessages(folder string) []*MboxMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refresh(folder); err != nil {
		log.Printf("reload %s: %v", folder, err)
	}
	msgs := s.messages[folder]
	result := make([]*MboxMessage, len(msgs))
	copy(result, msgs)
	return result
}

func (s *MboxStore) AppendMessage(folder string, m *MboxMessage) error {
	s.mu.Lock()
	err := s.change(folder, func() error {
		s.messages[folder] = append(s.messages[folder], m)
		return nil
	})
	s.mu.Unlock()
	if err == nil {
		s.notify(folder)
	}
	return err
}

func (s *MboxStore) DeleteByMessageID(folder, messageID, identity string) error {
	s.mu.Lock()
	err := s.change(folder, func() error {
		for index, msg := range s.messages[folder] {
			if strings.TrimSpace(msg.MessageID) == strings.TrimSpace(messageID) {
				if extractDisplayIdentity(msg.From) != identity {
					return fmt.Errorf("authentication failed")
				}
				s.messages[folder] = append(s.messages[folder][:index:index], s.messages[folder][index+1:]...)
				return nil
			}
		}
		return fmt.Errorf("message not found")
	})
	s.mu.Unlock()
	if err == nil {
		s.notify(folder)
	}
	return err
}

func (s *MboxStore) FindMessageByID(messageID string) (string, *MboxMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mid := strings.TrimSpace(messageID)
	for _, board := range s.boards {
		if err := s.refresh(board); err != nil {
			continue
		}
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
			buf.WriteString(fmt.Sprintf("%s: %s\r\n", k, strings.Join(strings.Fields(v), " ")))
			written[k] = true
		}
	}
	for k, v := range headers {
		if !written[k] && v != "" {
			buf.WriteString(fmt.Sprintf("%s: %s\r\n", k, strings.Join(strings.Fields(v), " ")))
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

func (b *BBSBackend) Updates() <-chan backend.Update { return b.store.updates }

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
	return result, nil
}

func (u *BBSUser) GetMailbox(name string) (backend.Mailbox, error) {
	real := u.resolveFolder(name)
	found := false
	for _, folder := range u.store.ListFolders() {
		if folder == real {
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("mailbox does not exist")
	}
	return &BBSMailbox{name: real, store: u.store}, nil
}

func (u *BBSUser) CreateMailbox(name string) error {
	return fmt.Errorf("board creation is administrator-only")
}

func (u *BBSUser) DeleteMailbox(name string) error {
	return fmt.Errorf("folder deletion not permitted")
}

func (u *BBSUser) RenameMailbox(existingName, newName string) error {
	return fmt.Errorf("folder rename not permitted")
}

func (u *BBSUser) resolveFolder(name string) string {
	if strings.EqualFold(name, "INBOX") {
		return "INBOX"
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
	validity, next, err := m.store.uidStatus(m.folder())
	if err != nil {
		return nil, err
	}
	status.Flags = []string{imap.SeenFlag}
	status.PermanentFlags = []string{}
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
			status.UidNext = next
		case imap.StatusUidValidity:
			status.UidValidity = validity
		}
	}
	return status, nil
}

func (m *BBSMailbox) SetSubscribed(subscribed bool) error { return nil }

func (m *BBSMailbox) Check() error { return nil }

func (m *BBSMailbox) Poll() error {
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	return m.store.refresh(m.folder())
}

func (m *BBSMailbox) ListMessages(uid bool, seqSet *imap.SeqSet, items []imap.FetchItem, ch chan<- *imap.Message) error {
	defer close(ch)

	msgs := m.store.GetMessages(m.folder())

	for i, msg := range msgs {
		seqNum := uint32(i + 1)
		msgUid := msg.UID

		var match bool
		if uid {
			match = containsSequence(seqSet, msgUid, maxUID(msgs))
		} else {
			match = containsSequence(seqSet, seqNum, uint32(len(msgs)))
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
			case imap.FetchBodyStructure, imap.FetchBody:
				fetched.BodyStructure = m.buildBodyStructure(msg)
			default:
				section, err := imap.ParseBodySectionName(item)
				if err != nil {
					continue
				}
				body, err := m.fetchSection(msg, section)
				if err != nil {
					return err
				}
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

func (m *BBSMailbox) fetchSection(msg *MboxMessage, section *imap.BodySectionName) (imap.Literal, error) {
	reader := bufio.NewReader(bytes.NewReader(msg.Raw))
	header, err := textproto.ReadHeader(reader)
	if err != nil {
		return nil, err
	}
	return backendutil.FetchBodySection(header, reader, section)
}

func (m *BBSMailbox) SearchMessages(uid bool, criteria *imap.SearchCriteria) ([]uint32, error) {
	msgs := m.store.GetMessages(m.folder())
	var results []uint32
	for i, msg := range msgs {
		seqNum := uint32(i + 1)
		msgUid := msg.UID
		entity, err := message.Read(bytes.NewReader(msg.Raw))
		if err != nil {
			return nil, err
		}
		resolved := resolveCriteria(criteria, uint32(len(msgs)), maxUID(msgs))
		ok, err := backendutil.Match(entity, seqNum, msgUid, msg.Date, []string{imap.SeenFlag}, resolved)
		if err != nil {
			return nil, err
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
	if m.folder() != draftsFolder {
		return fmt.Errorf("save posts to Drafts only")
	}
	data, err := io.ReadAll(io.LimitReader(body, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 1<<20 {
		return fmt.Errorf("message exceeds 1 MiB limit")
	}

	parsed, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid message: %v", err)
	}

	fromRaw := parsed.Header.Get("From")
	username, password := parseFromIdentity(fromRaw)
	if username == "" {
		username = "Anonymous"
	}
	if strings.ContainsAny(username, "!\x00\r\n") {
		return fmt.Errorf("nickname cannot contain ! or control characters")
	}
	displayFrom := makeDisplayFrom(username, password)

	subject := decodeHeader(parsed.Header.Get("Subject"))
	board := detectBoard(subject)
	if board == "" {
		if parentBoard, parent := m.store.FindMessageByID(replyTarget(parsed.Header)); parent != nil {
			board = parentBoard
		}
	}

	known := false
	for _, folder := range m.store.ListFolders() {
		if folder != draftsFolder && folder == board {
			known = true
		}
	}
	if !known {
		board = fallbackBoard
	}
	textBody := getTextBody(parsed)

	if isDeleteCommand(textBody) {
		return m.handleDelete(parsed, password, displayFrom, textBody)
	}

	headers := map[string]string{
		"From":       (&mail.Address{Name: displayFrom, Address: "bbs@draftbbs"}).String(),
		"Subject":    encodeSubject(subject),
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
	if err := m.store.AppendMessage(board, newMsg); err != nil {
		return err
	}
	log.Printf("POST by %s to [%s]: %s", displayFrom, board, subject)
	return nil
}

func (m *BBSMailbox) handleDelete(parsed *mail.Message, password, displayFrom, originalBody string) error {
	if password == "" {
		return fmt.Errorf("delete requires identity: set From to username#password")
	}

	targetMsgID := replyTarget(parsed.Header)
	if targetMsgID == "" {
		return fmt.Errorf("reply to the post you want to delete")
	}

	targetBoard, targetMsg := m.store.FindMessageByID(targetMsgID)
	if targetMsg == nil {
		return fmt.Errorf("message %s not found", targetMsgID)
	}

	targetIdentity := extractDisplayIdentity(targetMsg.From)
	myIdentity := displayFrom

	if !strings.Contains(targetIdentity, "!") || targetIdentity != myIdentity {
		log.Printf("DELETE auth failed: %s vs %s", myIdentity, targetIdentity)

		failHeaders := map[string]string{
			"From":        "SYSTEM!draftbbs",
			"Subject":     encodeSubject(fmt.Sprintf("[%s] Auth failed: delete attempt", targetBoard)),
			"Date":        time.Now().Format(time.RFC1123Z),
			"Message-ID":  generateMessageID(),
			"In-Reply-To": targetMsgID,
		}
		failBody := fmt.Sprintf("authenticate failed\nAttempted by: %s\nTarget post by: %s\n\n%s", myIdentity, targetIdentity, originalBody)
		failMsg := buildMessage(failHeaders, failBody)
		return m.store.AppendMessage(targetBoard, failMsg)
	}

	return m.store.DeleteByMessageID(targetBoard, targetMsgID, myIdentity)
}

func replyTarget(header mail.Header) string {
	if target := strings.TrimSpace(header.Get("In-Reply-To")); target != "" {
		return target
	}
	refs := strings.Fields(header.Get("References"))
	if len(refs) > 0 {
		return refs[len(refs)-1]
	}
	return ""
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

Boards / 版面: [公告] [水区] [技术] [随机] [Express]
  Use [boardname] in Subject to post to any board.
  在标题中使用 [版面名] 即可发到对应版面。
  Unknown or missing board tags go to Express. / 无版面标签或未知版面转入 Express。
  Unknown board names are not auto-created. / 未知版面不会自动创建。
  Replies without tags inherit the parent's board when found. / 无标签回复优先继承父帖版面。
`
	welcome := buildMessage(headers, body)
	if err := store.AppendMessage("公告", welcome); err != nil {
		log.Fatal(err)
	}
	log.Println("Created welcome message / 已创建欢迎信息")
}

// ─── Main ───────────────────────────────────────────────────────────────────

func main() {
	port := flag.Int("port", 1143, "IMAP server port")
	host := flag.String("host", "127.0.0.1", "Listen address")
	dataDir := flag.String("data-dir", "./bbs_data", "Data directory")
	saltFlag := flag.String("salt", "", "Override tripcode salt")
	flag.Parse()

	if *saltFlag != "" {
		salt = *saltFlag
	}

	store := NewMboxStore(*dataDir, defaultBoards)
	if store.initErr != nil {
		log.Fatal(store.initErr)
	}
	if salt == "" {
		var err error
		salt, err = loadSalt(*dataDir)
		if err != nil {
			log.Fatal(err)
		}
	}
	initWelcome(store)
	store.updates = make(chan backend.Update, 256)

	be := &BBSBackend{store: store}
	s := server.New(be)
	s.Addr = net.JoinHostPort(*host, fmt.Sprint(*port))
	s.AllowInsecureAuth = true
	s.EnableAuth("LOGIN", func(conn server.Conn) sasl.Server {
		return &loginAuthenticator{conn: conn}
	})
	s.MaxLiteralSize = 1 << 20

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
