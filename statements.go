package main

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"strconv"
	"time"
)

// Past this many bytes of remembered queries a session's new ones are not
// remembered, so they run normally but go unchecked.
const statementLimit = 4 << 20

type message struct {
	typ  byte
	body []byte
}

// statement is a query the app prepared earlier and now runs by name.
type statement struct {
	sql   string
	parse []byte
	types []uint32
}

type statements struct {
	byName map[string]*statement
	bytes  int
}

func (s *statements) forget(name string) {
	if old := s.byName[name]; old != nil {
		s.bytes -= len(old.parse)
		delete(s.byName, name)
	}
}

func (s *statements) forgetAll() { *s = statements{byName: map[string]*statement{}} }

func (s *statements) remember(name string, parse []byte) {
	s.forget(name)
	if s.bytes+len(parse) > statementLimit {
		return
	}
	s.byName[name] = newStatement(parse)
	s.bytes += len(parse)
}

func newStatement(parse []byte) *statement {
	st := &statement{parse: parse}
	var rest []byte
	st.sql, rest = cString(parse)
	if len(rest) >= 2 {
		st.types = typeList(rest[2:])
	}
	return st
}

func typeList(b []byte) []uint32 {
	var out []uint32
	for ; len(b) >= 4; b = b[4:] {
		out = append(out, binary.BigEndian.Uint32(b))
	}
	return out
}

// replay turns a batch the app sent into one the copies can run on their own.
// A query run by name is sent in full, because the copies never saw it being
// prepared. It must see every batch in order, checked or not, to know what
// each name means. The reason is set when the batch cannot be repeated.
func (s *statements) replay(b *batch) (*job, string) {
	if b.lostParse {
		// Some name may now mean something else, and which one is unknown.
		s.forgetAll()
	}
	var (
		j                   *job
		bound               string
		parsed, described   int
		binds, runs, reason = 0, 0, b.skip
		// Queries the live database would not prepare. They count in this
		// batch only, to see whether the copies refuse them too.
		refused = map[string]*statement{}
	)
	for _, m := range b.messages {
		name, rest := cString(m.body)
		switch m.typ {
		case 'Q':
			request := frame('Q', m.body)
			j = &job{sql: name, request: request, readable: request,
				readableAs: func(sql string) []byte { return frame('Q', append([]byte(sql), 0)) }}
		case 'P':
			// A name keeps its old meaning when preparing it again fails.
			if parsed++; parsed <= b.answer.parsed {
				s.remember(name, rest)
			} else {
				refused[name] = newStatement(rest)
			}
		case 'C':
			if name != "" && name[0] == 'S' {
				s.forget(name[1:])
			}
		case 'D':
			if name != "" && name[0] == 'S' && described < len(b.answer.params) {
				if st := s.byName[name[1:]]; st != nil {
					st.types = b.answer.params[described]
				}
				described++
			}
		case 'B':
			binds++
			bound = name
			name, rest = cString(rest)
			st := refused[name]
			if st == nil {
				st = s.byName[name]
			}
			if st != nil {
				j = st.run(bound, rest)
			} else {
				reason = "query was prepared out of sight"
			}
		case 'E':
			if runs++; binds == 0 || name != bound {
				reason = "result read in pieces"
			} else if j != nil {
				j.addRun(bound, m.body)
			}
		}
	}
	for _, tag := range b.answer.tags {
		if tag == "DEALLOCATE ALL" || tag == "DISCARD ALL" {
			s.forgetAll()
		}
	}
	if binds > 1 || runs > 1 {
		reason = "several queries at once"
	}
	return j, reason
}

// run starts a stand-alone request: prepare without a name, then bind. The
// readable twin asks for text results, for showing to a person.
func (st *statement) run(portal string, bind []byte) *job {
	head := append([]byte(portal), 0, 0)
	prepare := frame('P', append([]byte{0}, st.parse...))
	j := &job{sql: st.sql}
	resultFormats := len(bind)
	j.args, resultFormats = st.arguments(bind)
	j.request = append(append(j.request, prepare...), frame('B', append(append([]byte{}, head...), bind...))...)
	asText := append(append(append([]byte{}, head...), bind[:resultFormats]...), 0, 0)
	types := st.parse[len(st.sql)+1:]
	j.readableAs = func(sql string) []byte {
		parse := append(append(append([]byte{0}, sql...), 0), types...)
		return append(frame('P', parse), frame('B', asText)...)
	}
	j.readable = j.readableAs(st.sql)
	return j
}

func (j *job) addRun(portal string, execute []byte) {
	rest := frame('D', append(append([]byte{'P'}, portal...), 0))
	rest = append(rest, frame('E', execute)...)
	rest = append(rest, frame('S', nil)...)
	j.request = append(j.request, rest...)
	j.readable = append(j.readable, rest...)
	start := j.readableAs
	j.readableAs = func(sql string) []byte { return append(start(sql), rest...) }
}

// arguments decodes the bound values for display and returns where the list
// of result formats starts.
func (st *statement) arguments(bind []byte) ([]string, int) {
	at := 0
	next := func(size int) []byte {
		if size < 0 || at+size > len(bind) {
			at = len(bind)
			return make([]byte, 4)
		}
		at += size
		return bind[at-size : at]
	}
	var formats []uint16
	for range binary.BigEndian.Uint16(next(2)) {
		formats = append(formats, binary.BigEndian.Uint16(next(2)))
	}
	var out []string
	for i := range int(binary.BigEndian.Uint16(next(2))) {
		size := int(int32(binary.BigEndian.Uint32(next(4))))
		if size < 0 {
			out = append(out, "NULL")
			continue
		}
		value := next(size)
		isBinary := len(formats) == 1 && formats[0] == 1 || i < len(formats) && len(formats) > 1 && formats[i] == 1
		if !isBinary {
			out = append(out, string(value))
			continue
		}
		var typ uint32
		if i < len(st.types) {
			typ = st.types[i]
		}
		out = append(out, readBinary(typ, value))
	}
	return out, at
}

func readBinary(typ uint32, v []byte) string {
	const (
		boolean, bigInt, smallInt, integer, text = 16, 20, 21, 23, 25
		float8, varchar, timestamp, timestamptz  = 701, 1043, 1114, 1184
	)
	switch {
	case typ == text || typ == varchar:
		return string(v)
	case typ == boolean && len(v) == 1:
		return strconv.FormatBool(v[0] != 0)
	case typ == smallInt && len(v) == 2:
		return strconv.Itoa(int(int16(binary.BigEndian.Uint16(v))))
	case typ == integer && len(v) == 4:
		return strconv.Itoa(int(int32(binary.BigEndian.Uint32(v))))
	case typ == bigInt && len(v) == 8:
		return strconv.FormatInt(int64(binary.BigEndian.Uint64(v)), 10)
	case typ == float8 && len(v) == 8:
		return strconv.FormatFloat(math.Float64frombits(binary.BigEndian.Uint64(v)), 'g', -1, 64)
	case (typ == timestamp || typ == timestamptz) && len(v) == 8:
		epoch := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		return epoch.Add(time.Duration(int64(binary.BigEndian.Uint64(v))) * time.Microsecond).Format(time.RFC3339Nano)
	}
	return "0x" + hex.EncodeToString(v)
}
