package main

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Postgres messages are one type byte, a four byte length that counts itself,
// and the body.
const (
	headerSize      = 5
	protocolVersion = 3 << 16
)

func frame(typ byte, body []byte) []byte {
	out := make([]byte, headerSize, headerSize+len(body))
	out[0] = typ
	binary.BigEndian.PutUint32(out[1:], uint32(len(body)+4))
	return append(out, body...)
}

func readHeader(r *bufio.Reader) (header [headerSize]byte, bodyLen int, err error) {
	if _, err = io.ReadFull(r, header[:]); err != nil {
		return
	}
	bodyLen = int(binary.BigEndian.Uint32(header[1:])) - 4
	if bodyLen < 0 {
		err = errors.New("message length below its minimum")
	}
	return
}

func readMessage(r *bufio.Reader) (byte, []byte, error) {
	header, n, err := readHeader(r)
	if err != nil {
		return 0, nil, err
	}
	body := make([]byte, n)
	_, err = io.ReadFull(r, body)
	return header[0], body, err
}

// result is one answer. Rows stay in wire form because two servers given the
// same bytes must return the same bytes.
type result struct {
	fields  []string
	rows    []string
	tags    []string
	parsed  int
	params  [][]uint32
	partial bool
	errCode string
	errText string
}

func (r *result) add(typ byte, body []byte) {
	switch typ {
	case 'T':
		r.fields = fieldNames(body)
	case 'D':
		r.rows = append(r.rows, string(body))
	case 'C':
		tag, _ := cString(body)
		r.tags = append(r.tags, tag)
	case '1':
		r.parsed++
	case 't':
		if len(body) >= 2 {
			r.params = append(r.params, typeList(body[2:]))
		}
	case 's':
		r.partial = true
	case 'E':
		for len(body) > 1 {
			value, rest := cString(body[1:])
			switch body[0] {
			case 'C':
				r.errCode = value
			case 'M':
				r.errText = value
			}
			body = rest
		}
	}
}

func cString(b []byte) (string, []byte) {
	for i, c := range b {
		if c == 0 {
			return string(b[:i]), b[i+1:]
		}
	}
	return string(b), nil
}

func fieldNames(b []byte) []string {
	if len(b) < 2 {
		return nil
	}
	n := int(binary.BigEndian.Uint16(b))
	b = b[2:]
	names := make([]string, 0, n)
	for range n {
		name, rest := cString(b)
		names = append(names, name)
		if len(rest) < 18 {
			break
		}
		b = rest[18:]
	}
	return names
}

// values splits a data row into its columns. A NULL becomes the text NULL, which is only for display and
// for comparing sort keys.
func values(b []byte) []string {
	if len(b) < 2 {
		return nil
	}
	n := int(binary.BigEndian.Uint16(b))
	b = b[2:]
	out := make([]string, 0, n)
	for range n {
		if len(b) < 4 {
			break
		}
		size := int(int32(binary.BigEndian.Uint32(b)))
		b = b[4:]
		if size < 0 {
			out = append(out, "NULL")
			continue
		}
		if size > len(b) {
			break
		}
		out = append(out, string(b[:size]))
		b = b[size:]
	}
	return out
}

// copyServer is one copy of the database, or the live one, and how to sign in.
type copyServer struct {
	name, addr, user, password, db string
	// live marks the live database, which has no replication position to look up.
	live bool
	// limit is how long one query may take.
	limit time.Duration

	mu   sync.Mutex
	said string
}

// tell logs a copy's state only when it changes, since every worker would
// otherwise repeat it.
func (s *copyServer) tell(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.said != state {
		log.Printf("%s database %s: %s", s.name, s.addr, state)
		s.said = state
	}
}

// copyConn is one connection to a copy of the database.
type copyConn struct {
	server   *copyServer
	conn     net.Conn
	r        *bufio.Reader
	position []byte
	failedAt time.Time
}

const (
	dialTimeout = 2 * time.Second
	replyMargin = time.Second
	redialPause = 500 * time.Millisecond
)

var errResting = errors.New("copy failed a moment ago")

func (c *copyConn) close() {
	if c.conn != nil {
		c.conn.Close()
	}
	c.conn = nil
	c.failedAt = time.Now()
}

func (c *copyConn) open() error {
	if c.conn != nil {
		return nil
	}
	if time.Since(c.failedAt) < redialPause {
		return errResting
	}
	if err := c.connect(); err != nil {
		c.close()
		c.server.tell(err.Error())
		return err
	}
	c.server.tell("ready")
	return nil
}

func (c *copyConn) connect() error {
	conn, err := net.DialTimeout("tcp", c.server.addr, dialTimeout)
	if err != nil {
		return err
	}
	c.conn, c.r = conn, bufio.NewReaderSize(conn, 32<<10)
	c.allow(1)

	body := binary.BigEndian.AppendUint32(nil, protocolVersion)
	for _, s := range []string{
		"user", c.server.user, "database", c.server.db, "application_name", "pgrehearse",
		"default_transaction_read_only", "on",
		"statement_timeout", fmt.Sprint(c.server.limit.Milliseconds()),
	} {
		body = append(append(body, s...), 0)
	}
	body = append(body, 0)
	startup := binary.BigEndian.AppendUint32(nil, uint32(len(body)+4))
	if _, err := conn.Write(append(startup, body...)); err != nil {
		return err
	}
	if err := c.signIn(); err != nil {
		return err
	}
	first, err := c.readResult()
	if err != nil {
		return err
	}
	if first.errCode != "" {
		return errors.New(first.errText)
	}
	if c.server.live {
		c.position = frame('Q', []byte("select pg_current_wal_lsn(), null\x00"))
		return nil
	}
	found, err := c.simple("select oid, (select count(*) from pg_subscription_rel where srsubstate <> 'r') from pg_subscription")
	if err != nil {
		return err
	}
	if len(found.rows) != 1 {
		return fmt.Errorf("expected one subscription to the live database, found %d", len(found.rows))
	}
	subscription := values([]byte(found.rows[0]))
	if subscription[1] != "0" {
		return fmt.Errorf("still loading %s tables", subscription[1])
	}
	c.position = frame('Q', fmt.Appendf(nil, "select pg_replication_origin_progress('pg_%s', false), "+
		"(select latest_end_lsn from pg_stat_subscription where subid = %[1]s and relid is null)\x00", subscription[0]))
	return nil
}

// allow sets how long the next few queries may take in all.
func (c *copyConn) allow(queries int) {
	c.conn.SetDeadline(time.Now().Add(time.Duration(queries)*c.server.limit + replyMargin))
}

// reached is how far this database has got, or zero if it does not say, and
// whether it answers at all.
func (c *copyConn) reached() (uint64, bool) {
	r := c.ask()
	return r.before.reached(), r.err == nil
}

// query runs one of the tool's own queries.
func (c *copyConn) query(sql string) ([][]string, error) {
	if err := c.open(); err != nil {
		return nil, err
	}
	c.allow(1)
	res, err := c.simple(sql)
	if err != nil {
		c.close()
		return nil, err
	}
	if res.errCode != "" {
		return nil, errors.New(res.errText)
	}
	var out [][]string
	for _, row := range res.rows {
		out = append(out, values([]byte(row)))
	}
	return out, nil
}

func (c *copyConn) signIn() error {
	login := scram{password: c.server.password, nonce: rand.Text()}
	for {
		typ, body, err := readMessage(c.r)
		if err != nil {
			return err
		}
		if typ == 'E' {
			var refused result
			refused.add(typ, body)
			return errors.New(refused.errText)
		}
		if typ != 'R' || len(body) < 4 {
			return fmt.Errorf("unexpected message %q during sign-in", typ)
		}
		const signedIn, scramStart, scramContinue, scramFinal = 0, 10, 11, 12
		data := string(body[4:])
		var reply []byte
		switch binary.BigEndian.Uint32(body) {
		case signedIn:
			return nil
		case scramStart:
			first := login.first()
			reply = append([]byte("SCRAM-SHA-256"), 0)
			reply = binary.BigEndian.AppendUint32(reply, uint32(len(first)))
			reply = append(reply, first...)
		case scramContinue:
			final, err := login.final(data)
			if err != nil {
				return err
			}
			reply = []byte(final)
		case scramFinal:
			if err := login.verify(data); err != nil {
				return err
			}
			continue
		default:
			return errors.New("copy wants a sign-in method other than SCRAM-SHA-256")
		}
		if _, err := c.conn.Write(frame('p', reply)); err != nil {
			return err
		}
	}
}

func (c *copyConn) readResult() (*result, error) {
	res := &result{}
	for {
		typ, body, err := readMessage(c.r)
		if err != nil {
			return nil, err
		}
		if typ == 'Z' {
			return res, nil
		}
		res.add(typ, body)
	}
}

func (c *copyConn) simple(sql string) (*result, error) {
	if _, err := c.conn.Write(frame('Q', append([]byte(sql), 0))); err != nil {
		return nil, err
	}
	return c.readResult()
}

// position says which of the live database's changes a copy holds. Changes
// arrive in order, so equal positions mean equal data.
type position struct {
	// applied is the last change made here. It is empty on a quiet database.
	applied uint64
	// heard is the point up to which the live database says nothing is missing.
	heard uint64
}

// reached is the last point this copy is known to be complete up to.
func (p position) reached() uint64 { return max(p.applied, p.heard) }

// samePosition reports whether every position holds the same data.
func samePosition(all ...position) bool {
	applied, reached := all[0].applied != 0, all[0].reached() != 0
	for _, p := range all[1:] {
		applied = applied && p.applied == all[0].applied
		reached = reached && p.reached() == all[0].reached()
	}
	return applied || reached
}

func parsePosition(s string) uint64 {
	high, low, _ := strings.Cut(s, "/")
	h, _ := strconv.ParseUint(high, 16, 32)
	l, _ := strconv.ParseUint(low, 16, 32)
	return h<<32 | l
}

// reply is what one copy said, together with how far replication had got
// before and after it was asked.
type reply struct {
	before, after position
	answers       []*result
	took          time.Duration
	err           error
}

// ask sends the requests between two position checks in one go, so as little
// time as possible passes between them.
func (c *copyConn) ask(requests ...[]byte) (out reply) {
	if out.err = c.open(); out.err != nil {
		return
	}
	defer func() {
		if out.err != nil {
			c.server.tell(out.err.Error())
			c.close()
		}
	}()
	c.allow(len(requests))
	send := append([]byte(nil), c.position...)
	for _, request := range requests {
		send = append(send, request...)
	}
	send = append(send, c.position...)
	if _, out.err = c.conn.Write(send); out.err != nil {
		return
	}
	if out.before, out.err = c.readPosition(); out.err != nil {
		return
	}
	start := time.Now()
	for i := range requests {
		var res *result
		if res, out.err = c.readResult(); out.err != nil {
			return
		}
		if i == 0 {
			out.took = time.Since(start)
		}
		out.answers = append(out.answers, res)
	}
	out.after, out.err = c.readPosition()
	return
}

func (c *copyConn) readPosition() (position, error) {
	res, err := c.readResult()
	if err != nil {
		return position{}, err
	}
	if res.errCode != "" || len(res.rows) != 1 {
		return position{}, fmt.Errorf("position check failed: %s", res.errText)
	}
	v := values([]byte(res.rows[0]))
	return position{applied: parsePosition(v[0]), heard: parsePosition(v[1])}, nil
}

// repeat runs the request many times against one frozen view of the data, so
// any change in the answer comes from the query itself.
func (c *copyConn) repeat(request []byte, times int) ([]*result, error) {
	if err := c.open(); err != nil {
		return nil, err
	}
	c.allow(1)
	const freeze = "begin isolation level repeatable read read only"
	if _, err := c.simple(freeze); err != nil {
		c.close()
		return nil, err
	}
	var out []*result
	for range times {
		if _, err := c.conn.Write(request); err != nil {
			c.close()
			return nil, err
		}
		res, err := c.readResult()
		if err != nil {
			c.close()
			return nil, err
		}
		out = append(out, res)
		if res.errCode != "" {
			// After an error Postgres refuses everything until a rollback, and
			// that refusal would look like another answer.
			if _, err := c.simple("rollback;" + freeze); err != nil {
				c.close()
				return nil, err
			}
		}
	}
	if _, err := c.simple("rollback"); err != nil {
		c.close()
		return nil, err
	}
	return out, nil
}
