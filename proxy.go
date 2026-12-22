package main

import (
	"bufio"
	"encoding/binary"
	"io"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
)

// A request or answer larger than this passes through but is not checked.
const captureLimit = 1 << 20

// batch is everything the app sends before it waits for an answer.
type batch struct {
	messages  []message
	answer    result
	held      int
	skip      string
	lostParse bool
}

type proxy struct {
	live     string
	user, db string
	check    *checker
}

type session struct {
	app, live net.Conn
	check     *checker

	mu      sync.Mutex
	ready   bool
	waiting []*batch

	// Only the goroutine reading answers uses these.
	wrote      bool
	statements statements
	// uncheckable says why nothing in this session can be compared.
	uncheckable string
}

func (p *proxy) serve(app net.Conn) {
	defer app.Close()
	fromApp := bufio.NewReaderSize(app, 32<<10)
	live, err := net.Dial("tcp", p.live)
	if err != nil {
		log.Printf("live database: %v", err)
		return
	}
	defer live.Close()
	settings, ok := passStartup(app, live, fromApp)
	if !ok {
		return
	}
	s := &session{app: app, live: live, check: p.check}
	s.statements.forgetAll()
	s.uncheckable = p.whyUncheckable(settings)
	go func() {
		s.toLive(fromApp)
		live.Close()
	}()
	s.toApp(bufio.NewReaderSize(live, 32<<10))
}

const (
	ownSettings = "session has its own settings"
	ownTables   = "session has its own tables"
)

// whyUncheckable compares the app's sign-in with the one used on the copies.
// Another user may see other rows, and another search path other tables.
func (p *proxy) whyUncheckable(settings map[string]string) string {
	db := settings["database"]
	if db == "" {
		db = settings["user"]
	}
	if settings["user"] != p.user || db != p.db {
		return "another user or database"
	}
	for name := range settings {
		switch strings.ToLower(name) {
		case "options", "search_path", "role":
			return ownSettings
		}
	}
	return ""
}

// passStartup declines encryption and hands everything else, sign-in and
// cancel requests included, to the live database untouched.
func passStartup(app, live net.Conn, r *bufio.Reader) (map[string]string, bool) {
	for {
		var size [4]byte
		if _, err := io.ReadFull(r, size[:]); err != nil {
			return nil, false
		}
		n := int(binary.BigEndian.Uint32(size[:])) - 4
		if n < 4 || n > 10000 {
			return nil, false
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, false
		}
		const wantsTLS, wantsGSS = 80877103, 80877104
		if code := binary.BigEndian.Uint32(body); code == wantsTLS || code == wantsGSS {
			if _, err := app.Write([]byte{'N'}); err != nil {
				return nil, false
			}
			continue
		}
		settings := map[string]string{}
		for rest := body[4:]; len(rest) > 1; {
			var name, value string
			name, rest = cString(rest)
			value, rest = cString(rest)
			settings[name] = value
		}
		_, err := live.Write(append(size[:], body...))
		return settings, err == nil
	}
}

// pass copies one message to w. keep says whether to also return its body.
func pass(r *bufio.Reader, w *bufio.Writer, header [headerSize]byte, n int, keep bool) ([]byte, error) {
	w.Write(header[:])
	if !keep {
		_, err := io.CopyN(w, r, int64(n))
		return nil, err
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	_, err := w.Write(body)
	return body, err
}

func (s *session) toLive(r *bufio.Reader) {
	w := bufio.NewWriterSize(s.live, 32<<10)
	b := &batch{}
	for {
		header, n, err := readHeader(r)
		if err != nil {
			return
		}
		typ := header[0]
		b.held += n + headerSize
		keep := typ != 'p' && typ != 'd' && b.held <= captureLimit
		var body []byte
		if keep {
			body = make([]byte, n)
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			b.messages = append(b.messages, message{typ, body})
		} else if typ != 'p' {
			b.skip = tooLarge
			b.lostParse = b.lostParse || typ == 'P'
		}
		// The batch must be waiting before its last byte leaves, or the answer
		// could arrive first.
		if typ == 'Q' || typ == 'S' {
			s.mu.Lock()
			s.waiting = append(s.waiting, b)
			s.mu.Unlock()
			b = &batch{}
		}
		w.Write(header[:])
		if keep {
			_, err = w.Write(body)
		} else {
			_, err = io.CopyN(w, r, int64(n))
		}
		if err == nil && r.Buffered() == 0 {
			err = w.Flush()
		}
		if err != nil {
			return
		}
	}
}

const tooLarge = "too large or a bulk copy"

func (s *session) toApp(r *bufio.Reader) {
	w := bufio.NewWriterSize(s.app, 32<<10)
	for {
		header, n, err := readHeader(r)
		if err != nil {
			w.Flush()
			return
		}
		b := s.current()
		keep := false
		switch header[0] {
		case 'Z':
			keep = true
		case 'T', 'C', 'E', '1', 't', 's':
			keep = b != nil
		case 'S':
			keep = true
		case 'D':
			if b != nil {
				b.held += n + headerSize
				keep = b.held <= captureLimit
				if !keep {
					b.skip = tooLarge
				}
			}
		}
		body, err := pass(r, w, header, n, keep)
		if err == nil && r.Buffered() == 0 {
			err = w.Flush()
		}
		if err != nil {
			return
		}
		switch {
		case header[0] == 'Z':
			s.answered(body)
		case header[0] == 'S':
			s.settingChanged(body)
		case keep:
			b.answer.add(header[0], body)
		}
	}
}

// settingChanged sees the settings Postgres announces when they change, even
// from inside a function. It announces the time zone and date style, and since
// version 18 the search path.
func (s *session) settingChanged(body []byte) {
	name, _ := cString(body)
	if s.ready && name != "application_name" {
		s.uncheckable = ownSettings
	}
}

func (s *session) current() *batch {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready || len(s.waiting) == 0 {
		return nil
	}
	return s.waiting[0]
}

func (s *session) answered(state []byte) {
	s.mu.Lock()
	if !s.ready {
		s.ready = true
		s.mu.Unlock()
		return
	}
	if len(s.waiting) == 0 {
		s.mu.Unlock()
		return
	}
	b := s.waiting[0]
	s.waiting = s.waiting[1:]
	s.mu.Unlock()

	j, reason := s.statements.replay(b)
	wroteBefore, uncheckable := s.wrote, s.uncheckable
	reads := s.follow(b, j)
	if len(state) > 0 && state[0] == 'I' {
		s.wrote = false
	}

	switch {
	case reads == 0:
	case uncheckable != "":
		s.check.skip(uncheckable, reads)
	case reason != "" || j == nil:
		s.check.skip(reason, reads)
	case b.answer.partial || len(b.answer.tags) > 0 && strings.HasPrefix(b.answer.tags[0], "FETCH"):
		s.check.skip("result read in pieces", reads)
	case len(b.answer.tags) > 1 || len(b.answer.tags) == 0 && b.answer.errCode == "":
		s.check.skip("several queries at once", reads)
	case wroteBefore:
		s.check.skip("follows a write in the same transaction", reads)
	default:
		j.live = &b.answer
		s.check.submit(j)
	}
}

func isRead(verb string) bool {
	return verb == "select" || verb == "with" || verb == "values" || verb == "table"
}

// follow counts the reads in a batch and keeps track of what the session did
// that affects later ones.
func (s *session) follow(b *batch, j *job) (reads int) {
	if b.answer.partial {
		reads++
	}
	var words []string
	if j != nil {
		words = tokens(j.sql)
	}
	if slices.Contains(words, "set_config") {
		s.uncheckable = ownSettings
	}
	makesTable := len(words) > 0 && words[0] == "create" || slices.Contains(words, "into")
	if makesTable && (slices.Contains(words, "temp") || slices.Contains(words, "temporary")) {
		s.uncheckable = ownTables
	}
	for _, tag := range b.answer.tags {
		verb, _, _ := strings.Cut(tag, " ")
		switch verb {
		case "SELECT", "FETCH":
			// Creating a table from a query is also announced as SELECT.
			if makesTable {
				s.wrote = true
			} else {
				reads++
			}
		case "SET":
			// Setting the transaction's own mode changes nothing later on.
			if len(words) < 2 || words[1] != "transaction" {
				s.uncheckable = ownSettings
			}
		case "BEGIN", "START", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE", "SHOW", "RESET",
			"DECLARE", "CLOSE", "MOVE", "PREPARE", "DEALLOCATE", "DISCARD", "EXPLAIN":
		default:
			s.wrote = true
		}
	}
	if b.answer.errCode != "" {
		// A read that fails the same way every time is still an answer.
		if len(words) > 0 && isRead(words[0]) && !passing(b.answer.errCode) {
			return 1
		}
		return 0
	}
	return reads
}
